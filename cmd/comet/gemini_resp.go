package main

// Copilot chat completions response -> Gemini GenerateContentResponse
// (DESIGN.md 11.8). Text deltas are copied as raw string literals.

import (
	"bytes"
	"encoding/json"
	"strconv"
)

type gemUsage struct {
	prompt, completion, total, cached, reasoning int64
	ok                                           bool
}

func parseUsage(b []byte, sp span) gemUsage {
	var u gemUsage
	if !isObject(b, sp) {
		return u
	}
	num := func(s span) int64 {
		n, _ := parseInt(bytes.TrimSpace(b[s.start:s.end]))
		return n
	}
	var m [5]member
	if !scanTop(b[sp.start:sp.end], m[:], "prompt_tokens", "completion_tokens", "total_tokens", "prompt_tokens_details", "completion_tokens_details") {
		return u
	}
	abs := func(x span) span {
		if !x.ok() {
			return x
		}
		return span{sp.start + x.start, sp.start + x.end}
	}
	u.ok = true
	if s := abs(m[0].value); s.ok() {
		u.prompt = num(s)
	}
	if s := abs(m[1].value); s.ok() {
		u.completion = num(s)
	}
	if s := abs(m[2].value); s.ok() {
		u.total = num(s)
	}
	if s := field(b, abs(m[3].value), "cached_tokens"); s.ok() {
		u.cached = num(s)
	}
	if s := field(b, abs(m[4].value), "reasoning_tokens"); s.ok() {
		u.reasoning = num(s)
	}
	if u.total == 0 {
		u.total = u.prompt + u.completion
	}
	return u
}

func appendUsageMeta(out []byte, u gemUsage) []byte {
	out = append(out, `"usageMetadata":{"promptTokenCount":`...)
	out = strconv.AppendInt(out, u.prompt, 10)
	cand := u.completion - u.reasoning
	if cand < 0 {
		cand = u.completion
	}
	out = append(out, `,"candidatesTokenCount":`...)
	out = strconv.AppendInt(out, cand, 10)
	out = append(out, `,"totalTokenCount":`...)
	out = strconv.AppendInt(out, u.total, 10)
	if u.cached > 0 {
		out = append(out, `,"cachedContentTokenCount":`...)
		out = strconv.AppendInt(out, u.cached, 10)
	}
	if u.reasoning > 0 {
		out = append(out, `,"thoughtsTokenCount":`...)
		out = strconv.AppendInt(out, u.reasoning, 10)
	}
	return append(out, '}')
}

func mapFinish(s string) string {
	switch s {
	case "":
		return ""
	case "stop", "tool_calls", "function_call":
		return "STOP"
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	}
	return "OTHER"
}

// mergeFinish keeps MAX_TOKENS / SAFETY over STOP.
func mergeFinish(cur, next string) string {
	switch {
	case next == "":
		return cur
	case cur == "", cur == "STOP", cur == "OTHER" && next != "STOP":
		return next
	}
	return cur
}

// --- part writers ---

type partWriter struct {
	out []byte
	n   int
}

func (p *partWriter) sep() {
	if p.n > 0 {
		p.out = append(p.out, ',')
	}
	p.n++
}

func (p *partWriter) text(lit []byte, thought bool, sig []byte) {
	p.sep()
	p.out = append(p.out, `{"text":`...)
	p.out = append(p.out, lit...)
	if thought {
		p.out = append(p.out, `,"thought":true`...)
	}
	if len(sig) > 0 {
		p.out = append(p.out, `,"thoughtSignature":`...)
		p.out = append(p.out, sig...)
	}
	p.out = append(p.out, '}')
}

func (p *partWriter) call(id, name string, args []byte, sig []byte) {
	p.sep()
	p.out = append(p.out, `{"functionCall":{"name":`...)
	p.out = append(p.out, quoteJSON(name)...)
	p.out = append(p.out, `,"args":`...)
	p.out = append(p.out, args...)
	p.out = append(p.out, `,"id":`...)
	p.out = append(p.out, quoteJSON(id)...)
	p.out = append(p.out, '}')
	if len(sig) > 0 {
		p.out = append(p.out, `,"thoughtSignature":`...)
		p.out = append(p.out, sig...)
	}
	p.out = append(p.out, '}')
}

// validArgs returns args if it is one complete JSON object, else {}.
func validArgs(a []byte) []byte {
	t := bytes.TrimSpace(a)
	if len(t) >= 2 && t[0] == '{' && json.Valid(t) {
		return t
	}
	return []byte("{}")
}

func (g *gemReq) clientName(up string) string {
	if o, ok := g.names[up]; ok {
		return o
	}
	return up
}

// chunk framing helpers
func appendCandidateOpen(out []byte) []byte {
	return append(out, `{"candidates":[{"content":{"role":"model","parts":[`...)
}

func appendTrailer(out []byte, finish string, u *gemUsage, model, id []byte) []byte {
	return appendTrailerQ(out, finish, u, quoteJSON(string(model)), quoteJSON(string(id)))
}

// appendTrailerQ takes model and id already quoted.
func appendTrailerQ(out []byte, finish string, u *gemUsage, qModel, qID []byte) []byte {
	return appendTrailerX(out, finish, u, qModel, qID, nil)
}

// appendTrailerX also adds extra candidate members (groundingMetadata).
func appendTrailerX(out []byte, finish string, u *gemUsage, qModel, qID, extra []byte) []byte {
	out = append(out, "]}"...)
	if finish != "" {
		out = append(out, `,"finishReason":"`...)
		out = append(out, finish...)
		out = append(out, '"')
	}
	out = append(out, `,"index":0`...)
	if len(extra) > 0 {
		out = append(out, ',')
		out = append(out, extra...)
	}
	out = append(out, "}]"...)
	if u != nil && u.ok {
		out = append(out, ',')
		out = appendUsageMeta(out, *u)
	}
	out = append(out, `,"modelVersion":`...)
	out = append(out, qModel...)
	out = append(out, `,"responseId":`...)
	out = append(out, qID...)
	return appendVersionMember(out)
}

func appendPromptFeedback(out []byte, u gemUsage, model, id []byte) []byte {
	out = append(out, `{"candidates":[],"promptFeedback":{"blockReason":"OTHER"}`...)
	if u.ok {
		out = append(out, ',')
		out = appendUsageMeta(out, u)
	}
	out = append(out, `,"modelVersion":`...)
	out = append(out, quoteJSON(string(model))...)
	out = append(out, `,"responseId":`...)
	out = append(out, quoteJSON(string(id))...)
	return appendVersionMember(out)
}

// appendVersionMember closes a GenerateContentResponse with a cometVersion
// member naming the build that produced it. Gateways in front of comet (for
// example one that relays Gemini streams as received) keep body members but not
// response headers, so this lets clients behind them see which comet answered.
// Gemini clients ignore unknown members.
func appendVersionMember(out []byte) []byte {
	out = append(out, `,"cometVersion":`...)
	out = append(out, quotedVersion...)
	return append(out, '}')
}

// gemConvertJSON converts a complete chat completion into a GenerateContentResponse.
func gemConvertJSON(dst, body []byte, g *gemReq, fbModel, fbID string) ([]byte, gemUsage, bool) {
	var m [4]member
	if !scanTop(body, m[:], "id", "model", "choices", "usage") {
		return dst, gemUsage{}, false
	}
	id, model := strValue(body, m[0].value), strValue(body, m[1].value)
	if id == "" {
		id = fbID
	}
	if model == "" {
		model = fbModel
	}
	u := parseUsage(body, m[3].value)
	var pw partWriter
	pw.out = appendCandidateOpen(dst)
	start := len(pw.out)
	var sig []byte
	finish := ""
	type tc struct {
		id, name string
		args     []byte
	}
	var texts, thoughts [][]byte
	var calls []tc
	nChoices := 0
	forEachElem(body, m[2].value, func(c span) bool {
		nChoices++
		finish = mergeFinish(finish, mapFinish(strValue(body, field(body, c, "finish_reason"))))
		msg := field(body, c, "message")
		if s := field(body, msg, "reasoning_opaque"); isString(body, s) && len(interior(body, s)) > 0 && sig == nil {
			sig = body[s.start:s.end]
		}
		if s := field(body, msg, "reasoning_text"); isString(body, s) && len(interior(body, s)) > 0 {
			thoughts = append(thoughts, body[s.start:s.end])
		}
		if s := field(body, msg, "content"); isString(body, s) && len(interior(body, s)) > 0 {
			texts = append(texts, body[s.start:s.end])
		}
		forEachElem(body, field(body, msg, "tool_calls"), func(k span) bool {
			fn := field(body, k, "function")
			name := strValue(body, field(body, fn, "name"))
			if name == "" {
				logEvent("dropped nameless tool call from upstream")
				return true
			}
			args, _ := appendUnquoted(nil, body[field(body, fn, "arguments").start:field(body, fn, "arguments").end])
			cid := strValue(body, field(body, k, "id"))
			if cid == "" {
				cid = randCallID()
			}
			calls = append(calls, tc{id: cid, name: g.clientName(name), args: validArgs(args)})
			return true
		})
		return true
	})
	if nChoices == 0 && u.ok {
		return appendPromptFeedback(dst, u, []byte(model), []byte(id)), u, true
	}
	if g.includeThoughts {
		for _, t := range thoughts {
			pw.text(t, true, nil)
		}
	}
	sigUsed := false
	if len(calls) == 0 && len(texts) > 0 {
		for i, t := range texts {
			if i == 0 && sig != nil {
				pw.text(t, false, sig)
				sigUsed = true
			} else {
				pw.text(t, false, nil)
			}
		}
	} else {
		for _, t := range texts {
			pw.text(t, false, nil)
		}
	}
	for i, k := range calls {
		var s []byte
		if i == 0 && !sigUsed {
			s, sigUsed = sig, true
		}
		pw.call(k.id, k.name, k.args, s)
	}
	if len(pw.out) == start {
		if sig != nil {
			pw.text([]byte(`""`), false, sig)
		} else {
			pw.text([]byte(`""`), false, nil)
		}
	}
	if finish == "" {
		finish = "STOP"
	}
	return appendTrailer(pw.out, finish, &u, []byte(model), []byte(id)), u, true
}

// --- streaming ---

const (
	gsStart uint8 = iota
	gsOpen
	gsFinished
	gsDone
	gsRound // ended in web_search calls: another round follows (search.go)
	gsBreak // broke after text was sent: a continuation follows (gemini_cont.go)
)

type gemCallAcc struct {
	key      uint32
	id, name string
	args     []byte
	sent     bool // already written to the client (sendReadyCalls)

	// incremental scan of args: done once the top-level object has closed
	depth         int
	inStr, esc    bool
	done, bad, ok bool
}

// scanArgs advances the scan over newly appended argument bytes. A call is
// complete once its arguments form one closed JSON object: nothing valid can
// follow the closing brace, so later deltas cannot extend it.
func (a *gemCallAcc) scanArgs(b []byte) {
	for _, c := range b {
		switch {
		case a.bad:
			return
		case a.done:
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
				a.bad = true
				if a.sent {
					logEvent("dropped tool call arguments after the call was sent", "id", a.id)
				}
			}
		case a.inStr:
			if a.esc {
				a.esc = false
			} else if c == '\\' {
				a.esc = true
			} else if c == '"' {
				a.inStr = false
			}
		case c == '"':
			a.inStr = true
		case c == '{' || c == '[':
			a.depth++
		case c == '}' || c == ']':
			a.depth--
			if a.depth == 0 {
				a.done = true
				t := bytes.TrimSpace(a.args)
				a.ok = len(t) >= 2 && t[0] == '{' && json.Valid(t)
			} else if a.depth < 0 {
				a.bad = true
			}
		case a.depth == 0 && c != ' ' && c != '\t' && c != '\n' && c != '\r':
			a.bad = true // must start with '{'
		}
	}
}

// ready: name known and arguments complete, so the call can be sent now.
func (a *gemCallAcc) ready() bool {
	return a.name != "" && a.done && a.ok && !a.bad
}

type gemStream struct {
	g        *gemReq
	array    bool
	state    uint8
	line     []byte
	out      []byte
	id       []byte
	model    []byte
	sig      []byte
	sigUsed  bool
	calls    []gemCallAcc
	argBytes int
	finish   string
	emitted  bool
	events   int
	usage    gemUsage
	fbModel  string
	fbID     string
	qModel   []byte // quoted, cached
	qID      []byte

	// collect: one GenerateContentResponse at the end instead of chunks
	// (non-streaming clients when rounds stream upstream)
	collect    bool
	cText      []byte // escaped interiors
	cThought   []byte
	cCalls     partWriter
	failStatus int

	// web search rounds
	round     *searchRound
	roundText []byte
	searchOK  bool     // a search round may still start
	prior     gemUsage // usage of finished rounds (+ search tokens)
	grounding []byte   // final candidate's groundingMetadata member

	// stream continuation (gemini_cont.go); nil: off
	cont      *streamCont
	contCause string // why the state is gsBreak: "break" or "mismatch"
	stopUp    func() // cancels the upstream response being read
	scratch   []byte
}

const maxStreamLine = 4 << 20

func newGemStream(g *gemReq, array bool, fbModel, fbID string) *gemStream {
	return &gemStream{g: g, array: array, fbModel: fbModel, fbID: fbID, out: make([]byte, 0, 16<<10)}
}

// begin/end frame one Gemini JSON object as an SSE event or array element.
func (t *gemStream) begin() {
	if t.collect {
		return
	}
	if t.array {
		if t.events == 0 {
			t.out = append(t.out, '[')
		} else {
			t.out = append(t.out, ',')
		}
	} else {
		t.out = append(t.out, "data: "...)
	}
}

func (t *gemStream) end() {
	if !t.collect {
		t.out = append(t.out, '\n', '\n')
	}
	t.events++
}

// total is the usage over all rounds.
func (t *gemStream) total() gemUsage {
	u := t.usage
	if p := t.prior; p.ok {
		u.prompt += p.prompt
		u.completion += p.completion
		u.total += p.total
		u.cached += p.cached
		u.reasoning += p.reasoning
		u.ok = true
	}
	return u
}

// takeRound returns the pending search round, nil if the stream really ended.
func (t *gemStream) takeRound() *searchRound {
	if t.state != gsRound {
		return nil
	}
	return t.round
}

// nextRound resets per-round state; extra (search tokens) counts as prompt.
func (t *gemStream) nextRound(extra int64) {
	u := t.total()
	u.prompt += extra
	u.total += extra
	u.ok = true
	t.prior, t.usage = u, gemUsage{}
	t.prior.ok = true
	t.state = gsOpen
	t.finish = ""
	t.round = nil
	t.roundText = t.roundText[:0]
	t.sig, t.sigUsed = nil, false
	t.calls = t.calls[:0]
	t.argBytes = 0
	t.line = t.line[:0]
}

func (t *gemStream) ids() ([]byte, []byte) {
	model, id := t.model, t.id
	if len(model) == 0 {
		model = []byte(t.fbModel)
	}
	if len(id) == 0 {
		id = []byte(t.fbID)
	}
	return model, id
}

func (t *gemStream) quotedIDs() ([]byte, []byte) {
	if t.qModel == nil || t.qID == nil {
		m, id := t.ids()
		t.qModel, t.qID = quoteJSON(string(m)), quoteJSON(string(id))
	}
	return t.qModel, t.qID
}

// partChunk writes one chunk holding a single text part.
func (t *gemStream) textChunk(lit []byte, thought bool) {
	if t.cont != nil && !thought && t.contText(lit) {
		return
	}
	if t.g.searchName != "" && !thought && len(t.roundText) < 1<<20 {
		t.roundText = append(t.roundText, lit[1:len(lit)-1]...)
	}
	if t.collect {
		if thought {
			t.cThought = append(t.cThought, lit[1:len(lit)-1]...)
		} else {
			t.cText = append(t.cText, lit[1:len(lit)-1]...)
		}
		t.emitted = true
		return
	}
	t.begin()
	pw := partWriter{out: appendCandidateOpen(t.out)}
	pw.text(lit, thought, nil)
	qm, qi := t.quotedIDs()
	t.out = appendTrailerQ(pw.out, "", nil, qm, qi)
	t.end()
	t.emitted = true
}

func (t *gemStream) feed(chunk []byte) []byte {
	t.out = t.out[:0]
	data := chunk
	if len(t.line) > 0 {
		t.line = append(t.line, chunk...)
		data = t.line
	}
	for !t.halted() {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimRight(data[:i], "\r")
		data = data[i+1:]
		t.handleLine(line)
	}
	if t.halted() {
		t.line = t.line[:0]
		return t.out
	}
	if len(data) > maxStreamLine {
		t.fail(502, "upstream stream line too long")
		return t.out
	}
	// keep the partial line. data is either the caller's buffer, which t.line
	// never shares, or a tail of t.line itself: then the copy moves bytes
	// down within the same array, which append does with memmove (overlap
	// safe) and without growing, as len(data) <= cap(t.line).
	t.line = append(t.line[:0], data...)
	return t.out
}

func (t *gemStream) handleLine(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[5:])
	if len(payload) == 0 {
		return
	}
	if string(payload) == "[DONE]" {
		if t.contResolve() {
			t.finishStream(true)
		}
		return
	}
	var m [5]member
	if !scanTop(payload, m[:], "id", "model", "choices", "usage", "error") {
		return
	}
	if m[4].found() && !isNullOrEmptyArray(payload, m[4].value) {
		msg := strValue(payload, field(payload, m[4].value, "message"))
		if msg == "" {
			msg = clip(payload[m[4].value.start:m[4].value.end], 300)
		}
		if t.cont != nil && serverError(payload, m[4].value) {
			t.broke(502, "upstream error: "+msg)
			return
		}
		t.fail(502, "upstream error: "+msg)
		return
	}
	if t.state == gsStart {
		t.state = gsOpen
	}
	if len(t.id) == 0 {
		if s := interior(payload, m[0].value); len(s) > 0 {
			t.id = append(t.id, s...)
			t.qID = nil
		}
	}
	if len(t.model) == 0 {
		if s := interior(payload, m[1].value); len(s) > 0 {
			t.model = append(t.model, s...)
			t.qModel = nil
		}
	}
	if u := parseUsage(payload, m[3].value); u.ok {
		t.usage = u // a continuation's is rewritten at the end (contFinish)
	}
	forEachElem(payload, m[2].value, func(c span) bool {
		t.choice(payload, c)
		return !t.halted()
	})
}

func (t *gemStream) choice(b []byte, c span) {
	// one scan per object (fields, gemini_req.go)
	var cm [3]span
	fields(b, c, cm[:], "index", "delta", "finish_reason")
	ci, _ := parseInt(bytes.TrimSpace(b[cm[0].start:cm[0].end]))
	var dm [4]span
	fields(b, cm[1], dm[:], "reasoning_opaque", "reasoning_text", "content", "tool_calls")
	if s := dm[0]; isString(b, s) && len(interior(b, s)) > 0 {
		t.sig = append(t.sig[:0], b[s.start:s.end]...)
		t.sigUsed = false
	}
	if s := dm[1]; isString(b, s) && len(interior(b, s)) > 0 && t.g.includeThoughts && (t.cont == nil || !t.cont.live) {
		t.textChunk(b[s.start:s.end], true)
	}
	if s := dm[2]; isString(b, s) && len(interior(b, s)) > 0 {
		t.textChunk(b[s.start:s.end], false)
		if t.halted() {
			return
		}
	}
	forEachElem(b, dm[3], func(k span) bool {
		var km [3]span
		fields(b, k, km[:], "index", "id", "function")
		ti, _ := parseInt(bytes.TrimSpace(b[km[0].start:km[0].end]))
		key := uint32(ci)<<16 | uint32(ti)
		var acc *gemCallAcc
		for i := range t.calls {
			if t.calls[i].key == key {
				acc = &t.calls[i]
				break
			}
		}
		if acc == nil {
			t.calls = append(t.calls, gemCallAcc{key: key})
			acc = &t.calls[len(t.calls)-1]
		}
		if id := strValue(b, km[1]); id != "" && acc.id == "" {
			acc.id = id
		}
		var fm [2]span
		fields(b, km[2], fm[:], "name", "arguments")
		if n := strValue(b, fm[0]); n != "" && acc.name == "" {
			acc.name = n
		}
		if a := fm[1]; isString(b, a) {
			before := len(acc.args)
			acc.args, _ = appendUnquoted(acc.args, b[a.start:a.end])
			t.argBytes += len(acc.args) - before
			acc.scanArgs(acc.args[before:])
		}
		return true
	})
	if t.argBytes > maxStreamLine {
		t.fail(502, "upstream tool call arguments too large")
		return
	}
	if t.cont != nil && t.cont.pending && t.anyReadyCall() && !t.contResolve() {
		return
	}
	t.sendReadyCalls()
	if f := mapFinish(strValue(b, cm[2])); f != "" {
		if !t.contResolve() {
			return
		}
		t.flushCalls()
		t.finish = mergeFinish(t.finish, f)
		t.state = gsFinished
	}
}

// sendReadyCalls writes each call as soon as its arguments are complete,
// instead of holding every call until finish_reason. Copilot sends parallel
// calls one after another, seconds apart; holding them made the client wait
// for the last one and left the stream silent meanwhile. Calls go out in
// upstream order (a call waits for the ones before it), one chunk per delta.
// Not for collected (non-streaming) output or web search, whose rounds need
// the whole set of calls.
func (t *gemStream) sendReadyCalls() {
	if t.collect || t.g.searchName != "" || t.state == gsDone {
		return
	}
	n := 0
	for n < len(t.calls) && (t.calls[n].sent || t.calls[n].ready()) {
		n++
	}
	var ready []*gemCallAcc
	for i := 0; i < n; i++ {
		if !t.calls[i].sent {
			ready = append(ready, &t.calls[i])
		}
	}
	if len(ready) == 0 {
		return
	}
	t.writeCalls(ready)
	for _, c := range ready {
		t.argBytes -= len(c.args)
		c.sent, c.args = true, nil
	}
}

// writeCalls writes one chunk holding the given calls as functionCall parts.
func (t *gemStream) writeCalls(calls []*gemCallAcc) {
	t.begin()
	pw := partWriter{out: appendCandidateOpen(t.out)}
	for _, c := range calls {
		if c.name == "" {
			logEvent("dropped nameless tool call from upstream")
			continue
		}
		var sig []byte
		if !t.sigUsed && len(t.sig) > 0 {
			sig, t.sigUsed = t.sig, true
		}
		id := c.id
		if id == "" {
			id = randCallID()
		}
		pw.call(id, t.g.clientName(c.name), validArgs(c.args), sig)
		if t.cont != nil {
			t.cont.sentCall(c.args)
		}
	}
	if pw.n == 0 {
		pw.text([]byte(`""`), false, nil)
	}
	qm, qi := t.quotedIDs()
	t.out = appendTrailerQ(pw.out, "", nil, qm, qi)
	t.end()
	t.emitted = true
}

// flushCalls emits the calls not sent yet as complete functionCall parts in one chunk.
func (t *gemStream) flushCalls() {
	k := 0
	for _, c := range t.calls {
		if !c.sent {
			t.calls[k] = c
			k++
		}
	}
	t.calls = t.calls[:k]
	if len(t.calls) == 0 {
		t.argBytes = 0
		return
	}
	if sn := t.g.searchName; sn != "" {
		var search []gemCallAcc
		k := 0
		for _, c := range t.calls {
			if c.name == sn {
				search = append(search, c)
			} else {
				t.calls[k] = c
				k++
			}
		}
		t.calls = t.calls[:k]
		if len(search) > 0 && k == 0 && t.searchOK {
			t.round = &searchRound{text: append([]byte(nil), t.roundText...), calls: search}
			if len(t.sig) > 0 {
				t.round.sig = append([]byte(nil), t.sig...)
			}
			t.argBytes = 0
			return
		}
		if len(t.calls) == 0 { // search calls past the limit are dropped
			t.argBytes = 0
			return
		}
	}
	if t.collect {
		for _, c := range t.calls {
			if c.name == "" {
				continue
			}
			var sig []byte
			if !t.sigUsed && len(t.sig) > 0 {
				sig, t.sigUsed = t.sig, true
			}
			id := c.id
			if id == "" {
				id = randCallID()
			}
			t.cCalls.call(id, t.g.clientName(c.name), validArgs(c.args), sig)
		}
		t.emitted = true
		t.calls = t.calls[:0]
		t.argBytes = 0
		return
	}
	calls := make([]*gemCallAcc, len(t.calls))
	for i := range t.calls {
		calls[i] = &t.calls[i]
	}
	t.writeCalls(calls)
	t.calls = t.calls[:0]
	t.argBytes = 0
}

// finishStream writes the closing chunk (finishReason + usage, once).
func (t *gemStream) finishStream(done bool) {
	switch t.state {
	case gsDone, gsRound, gsBreak:
		return
	case gsStart, gsOpen:
		if !done && !t.usage.ok {
			if t.cont != nil {
				t.broke(502, "upstream stream ended unexpectedly")
				return
			}
			t.fail(502, "upstream stream ended unexpectedly")
			return
		}
		if !t.contResolve() {
			return
		}
		t.flushCalls()
		if t.round != nil {
			t.state = gsRound
			return
		}
		if !t.emitted {
			model, id := t.ids()
			t.begin()
			t.out = appendPromptFeedback(t.out, t.total(), model, id)
			t.end()
			t.close()
			return
		}
		if t.finish == "" {
			t.finish = "STOP"
		}
	case gsFinished:
		if t.round != nil {
			t.state = gsRound
			return
		}
	}
	if t.cont != nil && !t.contFinish() {
		return
	}
	u := t.total()
	qm, qi := t.quotedIDs()
	if t.collect {
		pw := partWriter{out: appendCandidateOpen(t.out)}
		if len(t.cThought) > 0 {
			pw.text(quoteInterior(t.cThought), true, nil)
		}
		var sig []byte
		if !t.sigUsed && len(t.sig) > 0 {
			sig, t.sigUsed = t.sig, true
		}
		if len(t.cText) > 0 {
			pw.text(quoteInterior(t.cText), false, sig)
			sig = nil
		}
		if t.cCalls.n > 0 {
			if pw.n > 0 {
				pw.out = append(pw.out, ',')
			}
			pw.out = append(pw.out, t.cCalls.out...)
			pw.n += t.cCalls.n
		}
		if pw.n == 0 {
			pw.text([]byte(`""`), false, sig)
		}
		t.out = appendTrailerX(pw.out, t.finish, &u, qm, qi, t.grounding)
		t.close()
		return
	}
	t.begin()
	pw := partWriter{out: appendCandidateOpen(t.out)}
	var sig []byte
	if !t.sigUsed && len(t.sig) > 0 {
		sig, t.sigUsed = t.sig, true
	}
	pw.text([]byte(`""`), false, sig)
	t.out = appendTrailerX(pw.out, t.finish, &u, qm, qi, t.grounding)
	t.end()
	t.close()
}

func quoteInterior(b []byte) []byte {
	out := make([]byte, 0, len(b)+2)
	out = append(out, '"')
	out = append(out, b...)
	return append(out, '"')
}

// ended: the closing chunk or an error event is out (filterEnd). A search
// round's end (gsRound) is not: the next round follows.
func (t *gemStream) ended() bool { return t.state == gsDone }

func (t *gemStream) close() {
	if t.array {
		if t.events == 0 {
			t.out = append(t.out, '[')
		}
		t.out = append(t.out, ']')
	}
	t.state = gsDone
}

func (t *gemStream) fail(status int, msg string) {
	if t.state == gsDone {
		return
	}
	t.failStatus = status
	t.begin()
	t.out = appendGeminiError(t.out, status, msg)
	t.end()
	t.close()
}

func (t *gemStream) flush(err error) []byte {
	t.out = t.out[:0]
	if t.halted() {
		return t.out
	}
	if len(t.line) > 0 {
		line := append([]byte(nil), t.line...)
		t.line = t.line[:0]
		t.handleLine(bytes.TrimRight(line, "\r"))
	}
	switch {
	case t.state == gsDone || t.state == gsBreak:
	case err == errIdle && t.cont != nil && t.cont.refuse() == "fn_call_end":
		// silent after complete calls: the turn is whole (gemini_cont.go)
		t.broke(504, "upstream stream idle timeout")
	case err == errIdle:
		t.fail(504, "upstream stream idle timeout")
	case err != nil && t.cont != nil:
		t.broke(502, "upstream stream failed: "+netWords(err, "Copilot"))
	case err != nil:
		// the read error may name comet's own address: le.err keeps it
		t.fail(502, "upstream stream failed: "+netWords(err, "Copilot"))
	default:
		t.finishStream(false)
	}
	return t.out
}
