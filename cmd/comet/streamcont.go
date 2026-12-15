package main

// Stream continuation (COMET_STREAM_CONTINUE, default off).
//
// Copilot resets some long streams (HTTP/2 RST_STREAM CANCEL, seen at about
// 630 s from the request, though other streams run longer), or the
// connection under them is lost. By then the client may have ten minutes and
// tens of thousands of tokens of answer, and a resend from the start would
// repeat them. Instead comet sends the request again with the text already
// sent appended as a trailing assistant message (a prefill), and splices what
// the model writes next into the same client stream. Copilot's Gemini models
// continue from such a turn (verified live): the continuation never starts
// with whitespace, and whitespace at the end of the prefill is ignored.
//
// This file is the protocol-neutral part: what has been sent, the seam
// between it and the continuation, the token estimates and the usage
// arithmetic, and the continuation's chat completions body. The Gemini
// stream uses it (gemini_cont.go); chat and messages streams could, but
// there is no evidence yet that Copilot cuts them or that a prefill works
// there, so they do not.
//
// The seam. A prefill ending "...while" may be continued "below," and one
// ending "restle" may be continued "ss sea": from the two pieces alone it is
// unknowable whether a space belongs between them. So the prefill stops short
// at a clear boundary (seamCut): before the last whitespace, or between two
// CJK runes. What was sent after it (the overlap: usually whitespace and part
// of a word) the model must write again; it is compared without whitespace
// with the start of the continuation, and dropped (seamJoin). When they
// differ (the model rephrased), nothing of that continuation has been sent:
// it is discarded and the continuation is asked for once more with the whole
// text as the prefill, guessing the separator (seamSep). When the
// continuation starts as the answer started (restartRunes non-space runes),
// the model answered again from the top: comet gives up and the client gets
// the original error.
//
// Usage. The cut stream reported none. The client must never pay more than
// for one uninterrupted request (contUsage.adjust):
//
//	prompt     = continuation prompt - a high estimate of the prefill
//	cached     = continuation cached, at most the new prompt (the cache hit
//	             is on the original request; the prefill is new, so cached
//	             is not reduced, which would charge more)
//	candidates = a low estimate of the text sent before the continuation
//	             + continuation candidates - a high estimate of the overlap
//	             dropped
//	thoughts   = continuation thoughts (it really thought; the cut stream's
//	             were never reported, and are not added)
//	total      = continuation total, moved by the changes above
//
// The continuation's output limit is reduced by the low estimate of what was
// sent, but never below min(original, contMinOutTokens), and none is added
// when the request had none. So the whole answer can run past the client's
// maxOutputTokens by up to that floor per continuation, and by what the low
// estimate missed.

import (
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	contMax          = 2    // continuations per request (one per break)
	seamWindow       = 300  // how far back seamCut looks for a boundary, in bytes
	seamPeek         = 4    // bytes of the continuation seamSep wants to see (list, fence markers)
	seamWideBack     = 3    // CJK runes left to the overlap when the text ends in one
	restartRunes     = 24   // non-space runes that, equal to the answer's start, mean it started again
	contMinOutTokens = 1024 // the continuation's output limit is not cut below min(original, this)

	// defContModels: COMET_STREAM_CONTINUE_MODELS default, the models a
	// prefill continuation was verified on.
	defContModels = "gemini-4-carbon,gemini-4-neon,gemini-4-hydrogen"
)

// contModelOK reports whether model is in list (comma separated; "*": all).
func contModelOK(list, model string) bool {
	for _, m := range strings.Split(list, ",") {
		m = strings.TrimSpace(m)
		if m == "*" || (m != "" && m == model) {
			return true
		}
	}
	return false
}

// ---- seam ----

// seam is what one continuation must line up with.
type seam struct {
	overlap string // sent text not in the prefill: leading whitespace is the separator, the rest must be written again
	prev    rune   // the prefill's last rune (to guess a separator when there is no overlap)
	tight   bool   // in this stream, more text deltas split inside a word than between words
}

type seamVerdict uint8

const (
	seamWait     seamVerdict = iota // not enough continuation text yet
	seamOK                          // joined
	seamMismatch                    // the continuation does not start with the overlap
	seamRestart                     // the continuation starts the answer again
)

// seamWide: CJK runes and full-width punctuation, written without spaces between them.
func seamWide(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) ||
		(r > 0x3000 && r <= 0x303f) || (r >= 0xff00 && r <= 0xffef)
}

func seamWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// seamCut picks where the prefill ends: text[:cut] is sent, text[cut:] is
// the overlap. exact: all of it (without trailing whitespace). 0: nothing
// to send.
func seamCut(text string, exact bool) int {
	end := len(strings.TrimRightFunc(text, unicode.IsSpace))
	if exact || end == 0 {
		return end
	}
	if end < len(text) && !strings.Contains(text[end:], "\n") {
		// Ends in spaces: the overlap is just them. Not after a newline:
		// the next line may be indented (code, nested lists), and the
		// continuation starts without whitespace, so the last word is
		// written again to get the indent back.
		return end
	}
	i := end
	r, size := utf8.DecodeLastRuneInString(text[:i])
	if seamWide(r) {
		// no separators between CJK runes: leave a few to the overlap so
		// that there is something to line up
		for n := 0; n < seamWideBack; n++ {
			if i-size == 0 || !seamWide(r) {
				break
			}
			i -= size
			r, size = utf8.DecodeLastRuneInString(text[:i])
		}
		if j := len(strings.TrimRightFunc(text[:i], unicode.IsSpace)); i < end && j > 0 {
			return j
		}
		return end
	}
	for end-i < seamWindow {
		i -= size // start of r
		if i == 0 {
			break
		}
		prev, psize := utf8.DecodeLastRuneInString(text[:i])
		if unicode.IsSpace(prev) {
			j := len(strings.TrimRightFunc(text[:i], unicode.IsSpace))
			if j == 0 {
				break // only whitespace before: no prefill left
			}
			return j
		}
		if seamWide(prev) || seamWide(r) {
			return i
		}
		r, size = prev, psize
	}
	return end
}

func seamSkipSpace(s string, i int) int {
	for i < len(s) {
		r, n := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			break
		}
		i += n
	}
	return i
}

// seamJoin lines up the continuation's text so far, cont, with the overlap.
// final: no more text follows cont in this continuation. On seamOK what is
// sent is sep + cont[skip:].
func seamJoin(s seam, cont string, final bool) (sep string, skip int, v seamVerdict) {
	word := strings.TrimLeftFunc(s.overlap, unicode.IsSpace)
	if word == "" {
		lead := seamSkipSpace(cont, 0)
		switch {
		case lead == len(cont):
			if !final {
				return "", 0, seamWait
			}
			return "", lead, seamOK // no text at all
		case s.overlap != "":
			return "", lead, seamOK // the separator was sent already
		case lead > 0:
			return "", 0, seamOK // the continuation brought its own
		case len(cont) < seamPeek && !final:
			return "", 0, seamWait
		}
		return seamSep(s.prev, cont, s.tight), 0, seamOK
	}
	i, j, after := 0, 0, 0
	for {
		i, j = seamSkipSpace(word, i), seamSkipSpace(cont, j)
		if i == len(word) {
			tail := word[len(strings.TrimRightFunc(word, unicode.IsSpace)):]
			if tail == "" {
				return "", after, seamOK
			}
			// The overlap's trailing whitespace was sent too: whitespace
			// of the continuation that starts with it goes on past it (the
			// next line's indent); other whitespace is dropped. Its end
			// decides.
			if j == len(cont) && !final {
				return "", 0, seamWait
			}
			if strings.HasPrefix(cont[after:], tail) {
				return "", after + len(tail), seamOK
			}
			if j == after && j < len(cont) {
				// no whitespace after the matched text, the same word goes
				// on (" 1\n" against "10\n"): not a continuation
				return "", 0, seamMismatch
			}
			return "", j, seamOK
		}
		if j == len(cont) {
			switch {
			case !final:
				return "", 0, seamWait
			case after == 0:
				return "", j, seamOK // no text: nothing to join wrongly
			}
			return "", 0, seamMismatch
		}
		if !final && !utf8.FullRuneInString(cont[j:]) {
			return "", 0, seamWait
		}
		a, an := utf8.DecodeRuneInString(word[i:])
		b, bn := utf8.DecodeRuneInString(cont[j:])
		if a != b {
			return "", 0, seamMismatch
		}
		i, j = i+an, j+bn
		after = j
	}
}

// seamBlockStart: cont starts a markdown block (fence, list item, heading,
// quote, table row), which needs a newline before it.
func seamBlockStart(cont string) bool {
	for _, p := range []string{"```", "- ", "* ", "+ ", "> ", "# ", "##", "| "} {
		if strings.HasPrefix(cont, p) {
			return true
		}
	}
	i := 0
	for i < len(cont) && i < 3 && cont[i] >= '0' && cont[i] <= '9' {
		i++
	}
	return i > 0 && strings.HasPrefix(cont[i:], ". ")
}

// seamSep guesses the separator lost between a prefill ending in prev (not
// whitespace) and cont (not starting with whitespace).
func seamSep(prev rune, cont string, tight bool) string {
	next, _ := utf8.DecodeRuneInString(cont)
	switch {
	case prev == 0 || cont == "":
		return ""
	case seamBlockStart(cont):
		return "\n"
	case seamWide(prev) || seamWide(next):
		return ""
	case seamWordRune(prev) && seamWordRune(next):
		if tight {
			return ""
		}
		return " "
	case (prev == '.' || prev == ',') && unicode.IsDigit(next):
		return "" // 1.5, 1,000
	case strings.ContainsRune(".,;:!?)]}", prev) && (seamWordRune(next) || strings.ContainsRune("([{\"'`*", next)):
		return " "
	}
	return ""
}

// seamRestarted: the continuation cont starts as the sent text did (its
// first restartRunes non-space runes, or all of them when the text is
// shorter): the model answered again. Any difference is seamOK at once;
// equal so far and too short, seamWait; final decides on what there is, but
// needs at least 8 equal runes.
func seamRestarted(text, cont string, final bool) seamVerdict {
	want := nonSpaceRunes(text, restartRunes)
	if len(want) == 0 {
		return seamOK
	}
	got := nonSpaceRunes(cont, len(want))
	for i, r := range got {
		if r != want[i] {
			return seamOK
		}
	}
	switch {
	case len(got) == len(want):
		return seamRestart
	case !final:
		return seamWait
	case len(got) >= min(len(want), 8) && len(got) > 0:
		return seamRestart
	}
	return seamOK
}

// nonSpaceHead is the start of b up to its n-th non-space rune.
func nonSpaceHead(b []byte, n int) []byte {
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if !unicode.IsSpace(r) {
			if n == 0 {
				return b[:i]
			}
			n--
		}
		i += size
	}
	return b
}

func nonSpaceRunes(s string, n int) []rune {
	out := make([]rune, 0, n)
	for _, r := range s {
		if len(out) == n {
			break
		}
		if !unicode.IsSpace(r) {
			out = append(out, r)
		}
	}
	return out
}

// ---- token estimates ----

// tokensHigh estimates the tokens of s on the high side (3 ASCII bytes or
// one other rune per token): for amounts taken off the client's usage.
func tokensHigh(s string) int64 {
	var ascii, other int64
	for _, r := range s {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+2)/3 + other
}

// tokensLow estimates the tokens of s on the low side: for amounts added to
// the client's usage or taken off its output limit. Meant as a lower bound,
// so text already sent is never billed above what it cost: ASCII 6 bytes per
// token (a run of whitespace counts as one byte: indentation is cheap),
// other alphabetic scripts 5 runes, Hangul 3, CJK 2.
func tokensLow(s string) int64 {
	var units int64 // sixtieths of a token
	space := false
	for _, r := range s {
		sp := unicode.IsSpace(r)
		switch {
		case sp && space:
		case r < utf8.RuneSelf:
			units += 10
		case unicode.Is(unicode.Hangul, r):
			units += 20
		case seamWide(r):
			units += 30
		default:
			units += 12
		}
		space = sp
	}
	return units / 60
}

// ---- state of one request ----

// contUsage is a usage report in counts every protocol has.
type contUsage struct {
	prompt, cand, cached, thoughts, total int64
}

// streamCont is the continuation state of one streaming request. Only the
// goroutine relaying the stream uses it.
type streamCont struct {
	start  time.Time
	maxAge time.Duration // no continuation after this long from the request; 0: no limit
	gone   func() bool   // the client is gone
	deny   string        // why this request is never continued ("" = it may be)
	count  func(string)  // counts an event (/stats stream_continue)
	prompt func() int64  // low estimate of the request's prompt tokens; nil: none
	events []string      // what happened, for the access line

	// sent to the client, over all streams
	text     []byte // visible text (not reasoning); kept only when deny == ""
	sawText  bool   // some of it is not whitespace
	calls    int    // complete function calls
	callTok  int64  // low estimate of their arguments
	lastRune rune
	tight    int // deltas that split inside a word
	loose    int // deltas that split between words (the next starts with whitespace)

	n       int  // continuations started (one per break; the exact retry is not counted)
	retried bool // this continuation was already retried after a mismatch
	stopped bool // no more continuations
	added   bool // the current continuation sent visible text or a call

	// the current continuation
	live    bool   // reading a continuation's stream
	pending bool   // its start is not yet lined up: its text is held
	mode    string // "overlap" or "exact"
	seam    seam
	pend    []byte
	// usage terms (see the file comment); priorBytes is the text sent before
	// this continuation, contBytes this continuation's text so far: with its
	// reported candidates they give a second estimate of priorTok
	prefillTok, priorTok, dropTok int64
	priorBytes, contBytes         int64

	// the break this continuation follows: what the client gets if it fails
	errStatus int
	errMsg    string
}

func (c *streamCont) note(ev string) {
	if c.count != nil {
		c.count(ev)
	}
	if len(c.events) < 8 {
		c.events = append(c.events, ev)
	}
}

// sent records text a stream sent to the client (decoded, not reasoning).
func (c *streamCont) sent(t []byte) {
	if len(t) == 0 {
		return
	}
	if !c.sawText {
		c.sawText = strings.TrimSpace(string(t)) != ""
	}
	if c.live {
		c.contBytes += int64(len(t))
		c.added = c.added || strings.TrimSpace(string(t)) != ""
	}
	if c.deny != "" || c.stopped {
		return
	}
	first, _ := utf8.DecodeRune(t)
	if seamWordRune(c.lastRune) {
		if seamWordRune(first) {
			c.tight++
		} else if unicode.IsSpace(first) {
			c.loose++
		}
	}
	c.text = append(c.text, t...)
	c.lastRune, _ = utf8.DecodeLastRune(t)
}

// sentCall records a complete function call sent to the client.
func (c *streamCont) sentCall(args []byte) {
	c.calls++
	c.added = true
	c.callTok += tokensLow(string(args))
}

// refuse says why a break now is not continued; "" continues, "fn_call_end"
// ends the stream as complete.
func (c *streamCont) refuse() string {
	switch {
	case c.stopped:
		return "stopped"
	case c.deny != "":
		return c.deny
	case c.gone != nil && c.gone():
		return "client_gone"
	case c.calls > 0:
		return "fn_call_end"
	case !c.sawText:
		return "no_text"
	case c.n >= contMax:
		return "limit"
	case c.maxAge > 0 && time.Since(c.start) > c.maxAge:
		return "age"
	}
	return ""
}

func (c *streamCont) stop() {
	c.stopped, c.live, c.pending = true, false, false
	c.text, c.pend = nil, nil
}

// next prepares the next continuation after a break (cause "mismatch": the
// exact retry of the current one) and returns its prefill; ok false when
// there is none to make.
func (c *streamCont) next(cause string) (prefill string, ok bool) {
	exact := cause == "mismatch"
	switch {
	case c.stopped, exact && c.retried, !exact && c.n >= contMax:
		return "", false
	}
	text := string(c.text)
	cut := seamCut(text, exact)
	if cut == 0 {
		return "", false
	}
	switch {
	case exact:
		c.retried = true
	default:
		// a break while a continuation was still unjoined counts as
		// another continuation, as does any new one
		c.n, c.retried = c.n+1, false
	}
	prefill = text[:cut]
	prev, _ := utf8.DecodeLastRuneInString(prefill)
	c.seam = seam{overlap: strings.Clone(text[cut:]), prev: prev, tight: c.tight > c.loose}
	c.mode = "exact"
	if strings.TrimSpace(c.seam.overlap) != "" {
		c.mode = "overlap"
	}
	c.priorTok, c.prefillTok, c.dropTok = tokensLow(text), tokensHigh(prefill), 0
	c.priorBytes, c.contBytes = int64(len(text)), 0
	c.live, c.pending, c.pend, c.added = true, true, c.pend[:0], false
	return prefill, true
}

// take adds continuation text t to what is held and tries the seam; on
// seamOK emit is the text to send now. final: no more text follows.
func (c *streamCont) take(t []byte, final bool) (emit string, v seamVerdict) {
	c.pend = append(c.pend, t...)
	sep, skip, v := seamJoin(c.seam, string(c.pend), final)
	if v != seamOK {
		return "", v
	}
	if v = seamRestarted(string(nonSpaceHead(c.text, restartRunes)), string(c.pend), final); v != seamOK {
		return "", v
	}
	emit = sep + string(c.pend[skip:])
	c.dropTok = tokensHigh(string(c.pend[:skip]))
	c.contBytes += int64(skip) // what is sent counts in sent
	c.pending, c.pend = false, nil
	c.note("joined_" + c.mode)
	return emit, seamOK
}

// adjust turns the continuation's usage into the one the client gets (see
// the file comment).
func (c *streamCont) adjust(u contUsage) contUsage {
	prior := c.priorTok
	if c.contBytes > 0 && u.cand > 0 {
		// the continuation's own bytes per token, when it gives less
		prior = min(prior, c.priorBytes*u.cand/c.contBytes)
	}
	out := u
	out.prompt = max(u.prompt-c.prefillTok, 0)
	out.cached = min(u.cached, out.prompt)
	out.cand = prior + max(u.cand-c.dropTok, 0)
	out.total = max(u.total+(out.prompt-u.prompt)+(out.cand-u.cand), 0)
	return out
}

// ---- the continuation's chat completions body ----

// chatStructured: the chat body asks for structured output (response_format
// other than text). A prefilled continuation need not be valid JSON.
func chatStructured(body []byte) bool {
	var m [1]member
	if !scanTop(body, m[:], "response_format") || !m[0].found() {
		return false
	}
	v := m[0].value
	if !isObject(body, v) {
		return false
	}
	t := strValue(body, field(body, v, "type"))
	return t != "" && t != "text"
}

// chatPrefillTurn is the assistant message holding prefill, with a comma
// in front.
func chatPrefillTurn(prefill string) []byte {
	turn := make([]byte, 0, len(prefill)+48)
	turn = append(turn, `,{"role":"assistant","content":"`...)
	turn = appendQuoted(turn, []byte(prefill))
	return append(turn, `"}`...)
}

// chatContinueBody returns body with turn (chatPrefillTurn) after the last
// message, and its output limit (max_tokens or max_completion_tokens)
// reduced by spent but not below min(limit, contMinOutTokens): never longer
// than len(body)+len(turn). ok false: body has no messages array.
func chatContinueBody(body, turn []byte, spent int64) ([]byte, bool) {
	var m [3]member
	if !scanTop(body, m[:], "messages", "max_tokens", "max_completion_tokens") || !isArray(body, m[0].value) {
		return nil, false
	}
	msgs := m[0].value
	closeAt := msgs.end - 1
	if skipWS(body, msgs.start+1) == closeAt {
		turn = turn[1:] // no message before it
	}
	edits := []edit{{span: span{closeAt, closeAt}, rep: turn}}
	for _, k := range m[1:] {
		if n, ok := intValue(body, k.value); ok && n > 0 {
			edits = append(edits, edit{span: k.value, rep: strconv.AppendInt(nil, max(n-spent, min(n, contMinOutTokens)), 10)})
		}
	}
	return applyEdits(body, edits, nil), true
}
