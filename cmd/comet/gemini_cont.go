package main

// Stream continuation on the Gemini endpoint (streamcont.go has the design).
//
// gemStream does the per-line work: it records the text it sends, holds a
// continuation's text until the seam lines up, drops a continuation's
// reasoning, and rewrites its usage. A continuation's chunks carry the first
// stream's responseId and modelVersion already: gemStream keeps the first
// ones it saw. Reasoning signatures (reasoning_opaque) are kept: the last one
// goes on the closing chunk as before.
//
// A break while the stream is open (a read error such as Copilot's
// RST_STREAM or a lost connection, a clean end without the last chunk, or a
// server-side error event) after visible text went out puts gemStream in
// gsBreak instead of writing the error; serveGemini then asks for a
// continuation (continueGemini) and relays it through the same gemStream.
// When none comes, the client gets the error it would have got. A break
// after complete function calls went out ends the stream as complete
// (finishReason STOP, usage estimated low when upstream sent none): the turn
// is whole, and continuing would need the calls' results. A call not yet
// complete is dropped.
//
// Not continued: search rounds (search.go), non-streaming clients, models
// outside COMET_STREAM_CONTINUE_MODELS, structured output, bodies over
// COMET_STREAM_CONTINUE_MAX_BODY (the body is held for the whole stream),
// streams older than COMET_STREAM_CONTINUE_MAX_AGE, a client that is gone,
// and more than contMax breaks. Each continuation request goes through
// sendSide: a fresh token on 401, one resend when its connection broke, one
// retry after a short pause on a gateway failure (gatewayFailure).

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// newGemCont makes the continuation state of a Gemini request; nil when it
// can never be continued. deny set: it is not, but breaks are counted.
func (s *server) newGemCont(r *http.Request, ri *reqInfo, bb *bodyBuf, start time.Time) *streamCont {
	g := ri.gem
	if !s.cfg.StreamContinue || g == nil || g.action != gemStreamGenerate || g.searchName != "" {
		return nil
	}
	ctx := r.Context()
	c := &streamCont{
		start:  start,
		maxAge: s.cfg.StreamContinueMaxAge,
		gone:   func() bool { return ctx.Err() != nil },
		count:  func(ev string) { s.stats.streamConts.add(epGemini.String() + " " + ev) },
	}
	switch {
	case !contModelOK(s.cfg.StreamContinueModels, ri.upModel) && !contModelOK(s.cfg.StreamContinueModels, ri.model):
		c.deny = "model"
	case int64(len(bb.b)) > s.cfg.StreamContinueMaxBody:
		c.deny = "too_large"
	case chatStructured(bb.b):
		c.deny = "structured"
	}
	return c
}

// halted: gemStream reads no more lines of this upstream response.
func (t *gemStream) halted() bool {
	return t.state == gsDone || t.state == gsRound || t.state == gsBreak
}

// contText takes a text delta (lit, a JSON string literal) when
// continuation is on. true: it is held, nothing to write now.
func (t *gemStream) contText(lit []byte) bool {
	c := t.cont
	txt, ok := appendUnquoted(t.scratch[:0], lit)
	if !ok {
		// cannot be tracked: this stream is not continued
		if c.deny == "" {
			c.deny = "bad_text"
		}
		return false
	}
	t.scratch = txt
	if c.live && c.pending {
		emit, v := c.take(txt, false)
		t.contVerdict(emit, v)
		return true
	}
	c.sent(txt)
	return false
}

// contResolve decides a continuation's seam on what it has, before
// anything else of it is sent (a function call, the finish). false: the
// stream halted (the continuation is discarded, or given up).
func (t *gemStream) contResolve() bool {
	c := t.cont
	if c == nil || !c.live || !c.pending {
		return true
	}
	emit, v := c.take(nil, true)
	t.contVerdict(emit, v)
	return !t.halted()
}

func (t *gemStream) contVerdict(emit string, v seamVerdict) {
	switch v {
	case seamOK:
		if emit != "" {
			lit := append(make([]byte, 0, len(emit)+2), '"')
			lit = appendQuoted(lit, []byte(emit))
			t.textChunk(append(lit, '"'), false)
		}
	case seamMismatch:
		// nothing of this continuation went out: ask again with all the
		// text as the prefill
		t.cont.note("mismatch")
		t.contReset("mismatch")
		if t.stopUp != nil {
			t.stopUp()
		}
	case seamRestart:
		t.contGiveUp("restart")
		if t.stopUp != nil {
			t.stopUp()
		}
	}
}

// anyReadyCall: a call not sent yet is complete.
func (t *gemStream) anyReadyCall() bool {
	for i := range t.calls {
		if !t.calls[i].sent && t.calls[i].ready() {
			return true
		}
	}
	return false
}

// broke handles the upstream stream breaking (status and msg: the error the
// client gets when it is not continued).
func (t *gemStream) broke(status int, msg string) {
	c := t.cont
	if t.state != gsOpen && t.state != gsStart {
		t.fail(status, msg)
		return
	}
	reason := c.refuse()
	if reason == "" {
		if !c.pending {
			c.errStatus, c.errMsg = status, msg
		}
		t.contReset("break")
		if t.stopUp != nil {
			t.stopUp() // an error event: the response may still be open
		}
		return
	}
	if c.pending {
		// the continuation never joined: the client gets the first error
		status, msg = c.errStatus, c.errMsg
	}
	switch reason {
	case "stopped":
	case "fn_call_end":
		c.note(reason)
		u := t.usage
		switch {
		case !u.ok:
			u = t.contEstimate()
		case c.live:
			u = t.contUsage(u)
		}
		c.stop()
		t.calls, t.argBytes = t.calls[:0], 0
		t.usage, t.finish = u, "STOP"
		t.finishStream(true)
		return
	default:
		c.note(reason)
	}
	c.stop()
	t.fail(status, msg)
}

// contReset drops what this upstream response left half done (calls not
// complete, its finish, its usage) and waits for a continuation.
func (t *gemStream) contReset(cause string) {
	t.calls, t.argBytes = t.calls[:0], 0
	t.finish = ""
	t.usage = gemUsage{}
	t.cont.pend = t.cont.pend[:0]
	t.contCause = cause
	t.state = gsBreak
}

// contBegin starts reading a continuation's stream; cancel ends it.
func (t *gemStream) contBegin(cancel func()) {
	t.state = gsOpen
	t.stopUp = cancel
	t.line = t.line[:0]
}

// contGiveUp ends the stream with the error of the break the continuation
// followed.
func (t *gemStream) contGiveUp(reason string) {
	c := t.cont
	c.note(reason)
	c.stop()
	if t.state == gsBreak {
		t.state = gsOpen
	}
	t.fail(c.errStatus, c.errMsg)
}

// contFinish runs as a stream ends cleanly: a continuation's usage is
// rewritten now, with its seam settled; a continuation that added nothing
// (no visible text, no call) is not an end: the client gets the break's
// error. false: the stream has ended so.
func (t *gemStream) contFinish() bool {
	c := t.cont
	if !c.live || c.stopped {
		return true
	}
	if !c.added {
		t.contGiveUp("empty")
		return false
	}
	if t.usage.ok {
		t.usage = t.contUsage(t.usage)
	}
	return true
}

// contUsage rewrites a continuation's usage (streamCont.adjust).
func (t *gemStream) contUsage(u gemUsage) gemUsage {
	cand := u.completion - u.reasoning
	if cand < 0 {
		cand = u.completion
	}
	a := t.cont.adjust(contUsage{prompt: u.prompt, cand: cand, cached: u.cached, thoughts: u.reasoning, total: u.total})
	u.prompt, u.cached, u.total = a.prompt, a.cached, a.total
	u.completion += a.cand - cand
	return u
}

// contEstimate is the usage of a stream that ends after its function calls
// without a report from upstream: low estimates of the prompt and of what
// was sent.
func (t *gemStream) contEstimate() gemUsage {
	c := t.cont
	var u gemUsage
	if c.prompt != nil {
		u.prompt = c.prompt()
	}
	u.completion = tokensLow(string(c.text)) + c.callTok
	u.total, u.ok = u.prompt+u.completion, true
	return u
}

// serverError: an in-stream error object (sp) that is upstream's own
// failure, not a verdict on the request.
func serverError(b []byte, sp span) bool {
	code := field(b, sp, "code")
	if n, ok := intValue(b, code); ok {
		return n >= 500
	}
	for _, v := range []string{strValue(b, code), strValue(b, field(b, sp, "type"))} {
		switch v {
		case "server_error", "internal_server_error", "internal_error", "service_unavailable", "api_error":
			return true
		}
	}
	return false
}

// holdContBody takes n bytes of COMET_STREAM_CONTINUE_BUDGET for a body
// held for continuation; false: over it (the stream is not continued).
func (s *server) holdContBody(n int64) bool {
	if s.contHeld.Add(n) > s.cfg.StreamContinueBudget {
		s.contHeld.Add(-n)
		return false
	}
	return true
}

// contRetryWait is the pause before another continuation after one could
// not be sent. A variable so tests need not wait.
var contRetryWait = time.Second

// continueGemini asks for continuations while f is in gsBreak and relays
// them through f; err is the break's read error, the result the last
// stream's. bb is the request's translated body.
func (s *server) continueGemini(r *http.Request, st *streamState, f *gemStream, ri *reqInfo, le *logEntry, a *account, bb *bodyBuf, err error) error {
	ctx := r.Context()
	c := f.cont
	giveUp := func(reason string) error {
		f.out = f.out[:0]
		f.contGiveUp(reason)
		_ = st.writeChunk(f.out, true, true)
		return errors.New(c.errMsg)
	}
	clientBroken := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.broken
	}
	for f.state == gsBreak {
		switch {
		case ctx.Err() != nil || clientBroken():
			return giveUp("client_gone")
		case s.draining.Load():
			return giveUp("draining") // no new upstream request while shutting down
		}
		cause := f.contCause
		prefill, ok := c.next(cause)
		if !ok {
			return giveUp("limit")
		}
		turn := chatPrefillTurn(prefill)
		ri.initiator = "agent" // comet's own request, as a search round's
		var resp *http.Response
		var cancel context.CancelFunc
		var ferr error
		sent := false
		sentAt := time.Now()
		fetch := func() {
			// reserved before the copy is made (nextRoundBody)
			n := int64(len(bb.b) + len(turn))
			if s.bud != nil {
				if ferr = s.bud.acquire(ctx, n, searchBudgetWait); ferr != nil {
					return
				}
			}
			body, ok := chatContinueBody(bb.b, turn, c.priorTok)
			if !ok {
				if s.bud != nil {
					s.bud.release(n)
				}
				ferr = errNoMessages
				return
			}
			nbb := &bodyBuf{b: body, bud: s.bud, cost: n}
			nbb.refs.Store(1)
			le.tries++
			sent = true
			resp, cancel, ferr = s.sendSide(ctx, a, ri, nbb, r.Header, true)
		}
		s.withPings(st, fetch)
		if ferr == nil && !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			resp.Body.Close()
			cancel()
			ferr = errors.New("continuation answer is not a stream")
		}
		if sent {
			c.count("sent")
		}
		kv := []string{"model", ri.upModel, "n", strconv.Itoa(c.n), "cause", cause, "mode", c.mode,
			"after_ms", strconv.FormatInt(time.Since(c.start).Milliseconds(), 10),
			"prefill_bytes", strconv.Itoa(len(prefill)), "overlap_bytes", strconv.Itoa(len(c.seam.overlap)),
			"wait_ms", strconv.FormatInt(time.Since(sentAt).Milliseconds(), 10)}
		if ferr != nil {
			kv = append(kv, "err", ferr.Error())
		}
		logEvent("stream continuation", kv...)
		if ferr != nil {
			switch {
			case ctx.Err() != nil:
				return giveUp("client_gone")
			case errors.Is(ferr, errNoMessages):
				return giveUp("no_messages")
			case c.n < contMax:
				f.contCause = "break" // a new continuation, after a pause
				s.withPings(st, func() {
					select {
					case <-time.After(contRetryWait):
					case <-ctx.Done():
					}
				})
				continue
			}
			return giveUp("upstream_fail")
		}
		f.contBegin(cancel)
		st.idle.Store(false) // set by an earlier relay's timer
		err = s.relay(st, resp.Body, true, cancel, f)
		resp.Body.Close()
		cancel()
	}
	if c.stopped && f.state == gsDone && errors.Is(err, context.Canceled) && ctx.Err() == nil {
		err = errors.New(c.errMsg) // gave up on a restart: the cancel was comet's
	}
	return err
}

var errNoMessages = errors.New("request body has no messages array")
