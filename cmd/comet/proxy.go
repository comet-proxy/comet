package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type failure struct {
	status int
	header http.Header
	body   []byte
	// retried: a gateway failure (gatewayFailure) that was sent once more
	retried bool
}

type logEntry struct {
	id, ep, model, upModel, acct, init string
	status, tries                      int
	stream                             bool
	ttfb, dur                          time.Duration
	in, out, upIn                      int64
	searches                           int
	inTok, outTok, cacheTok, reasonTok int64
	maxOut                             int64  // output limit the request set
	finish                             string // finish / stop reason
	cut                                string // how a passthrough stream ended before its last event (cutReason)
	ghReq                              string // X-Github-Request-Id of an upstream error response
	cont                               string // stream continuation events (streamcont.go)
	err                                string
}

// setTail records what the end of the response said.
func (le *logEntry) setTail(u tailUsage) {
	le.inTok, le.outTok, le.cacheTok, le.reasonTok, le.finish = u.in, u.out, u.cached, u.reasoning, u.finish
}

// setGemUsage records the usage of a translated (Gemini) response.
func (le *logEntry) setGemUsage(u gemUsage) {
	if u.ok {
		le.inTok, le.outTok, le.cacheTok, le.reasonTok = u.prompt, u.completion, u.cached, u.reasoning
	}
}

// handleGenerate serves the chat / responses / messages / embeddings endpoints.
func (s *server) handleGenerate(w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint) {
	start := time.Now()
	ctx := r.Context()
	le := logEntry{ep: ep.String()}
	defer func() {
		le.dur = time.Since(start)
		s.stats.observe(ep, &le)
		s.logAccess(&le)
	}()

	bb, err := s.readRequest(ctx, w, r)
	if err != nil {
		switch {
		case errors.Is(err, errTooLarge):
			le.status = 413
			s.writeError(w, ep, 413, "invalid_request_error", "request body too large")
		case errors.Is(err, errBudget):
			le.status = 503
			w.Header().Set("Retry-After", "5")
			s.writeError(w, ep, 503, "overloaded_error", "server busy, retry later")
		default:
			le.status = 400
			s.writeError(w, ep, 400, "invalid_request_error", "cannot read request body")
		}
		return
	}
	held := true
	releaseHeld := func() {
		if held {
			held = false
			bb.release()
		}
	}
	defer releaseHeld()
	le.in = int64(len(bb.b))

	ri := s.prepareGenerate(w, r, ca, ep, bb, &le)
	if ri == nil {
		return
	}
	held = false // dispatch takes over the body reference
	s.dispatch(w, r, ri, bb, &le, start)
}

// prepareGenerate reads the request in bb and makes bb what goes upstream:
// the scan, attachment conversion, the model check and the edits. It returns
// nil when it has answered the request itself. The caller holds the only
// reference on bb.
func (s *server) prepareGenerate(w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint, bb *bodyBuf, le *logEntry) *reqInfo {
	ri := &reqInfo{ep: ep, requestID: r.Header.Get("X-Request-Id"), acct: ca}
	if ep == epResponses && strings.HasSuffix(r.URL.Path, "/compact") {
		ri.compact = true
		le.ep = "responses_compact"
	}
	if ri.requestID == "" {
		ri.requestID = newUUID()
	}
	le.id = ri.requestID
	// One marker pass answers the gates: attachments (right after the scan),
	// images (scanRequest, fitImages) and unsupported parts (below).
	// scanRequest's top-level scan makes it (scanTopMarks), so the body is
	// read once; only a converted body is scanned again.
	if ep == epChat && s.cfg.StripParts {
		ri.want |= mkParts
	}
	attach := s.wantsAttachments(ep)
	if attach {
		// With mkFile, the attachment group is present only in a body that
		// may hold a block findAttachments returns, and the attachment words
		// without a quote are looked for only there; on any other body
		// conversion would change nothing (markers.go, mkFile).
		ri.want |= mkAttach | mkFile
	}
	pre := *ri // what scanRequest starts from
	sessHdr := r.Header.Get("X-Session-Id")
	err := scanRequest(bb.b, ri, sessHdr)
	// A body scanRequest rejects has no attachments to convert either:
	// convertAttachments finds blocks through scanTop, which accepts the
	// same bodies.
	if err == nil && attach && ri.markers(bb.b)&mkAttach != 0 {
		if nb := s.convertAttachments(bb.b, ep); nb != nil {
			bb.replace(nb) // sole holder of the body here
			le.upIn = int64(len(nb))
			// The new bytes are scanned afresh: what scanRequest took from
			// the old ones (spans, edits, marks) goes, what was set before
			// it stays, and the attachment groups are no longer asked for.
			*ri = pre
			ri.want &^= mkAttach | mkFile
			err = scanRequest(bb.b, ri, sessHdr)
		}
	}
	if err != nil {
		le.status = 400
		s.writeError(w, ep, 400, "invalid_request_error", err.Error())
		return nil
	}
	le.model, le.stream, le.maxOut = ri.model, ri.stream, ri.maxOut
	if ri.model == "" {
		le.status = 400
		s.writeError(w, ep, 400, "invalid_request_error", "missing model")
		return nil
	}
	ri.upModel = s.models.resolve(ri.model, ri.acct.cat.has())
	le.upModel, le.init = ri.upModel, ri.initiator

	if bit := ep.bit(); bit != 0 {
		if mask, known := ri.acct.cat.lookup(ri.upModel); known && mask != 0 && mask&bit == 0 {
			le.status = 400
			s.writeError(w, ep, 400, "invalid_request_error",
				"model \""+ri.upModel+"\" is only served via "+describeMask(mask)+" on Copilot")
			return nil
		}
	}
	if ep != epEmbeddings && !ri.compact {
		if eb := s.precheckContext(&ri.acct.cat, ep, ri.upModel, bb.b); eb != nil {
			le.status, le.err = 400, "context check: prompt over limit"
			writeJSON(w, 400, eb)
			return nil
		}
	}

	// body edits
	edits := ri.edits
	if ri.upModel != ri.model && ri.modelSpan.ok() {
		edits = append(edits, edit{span: ri.modelSpan, rep: quoteJSON(ri.upModel)})
	}
	if ep == epChat && ri.markers(bb.b)&mkParts != 0 { // asked for above when COMET_STRIP_PARTS is on
		var m [1]member
		if scanTop(bb.b, m[:], "messages") && m[0].found() {
			if rep := stripChatParts(bb.b, m[0].value); rep != nil {
				edits = append(edits, edit{span: m[0].value, rep: rep})
			}
		}
	}
	if ep == epResponses && ri.cacheKeyMissing && !ri.compact {
		if e, ok := cacheKeyEdit(bb.b, ri.sess); ok {
			edits = append(edits, e)
		}
	}
	// fitImages asks whether the body may hold an image. The marker pass has
	// the answer for the body as it was before the edits.
	img, fit := imageMark(ep), s.cfg.ImageShrink || s.cfg.ImageTrim
	mayImage := fit && ri.markers(bb.b)&img != 0
	if len(edits) > 0 {
		// Edits are written in place where they can be (inplace.go): one not
		// longer than what it replaces (the model rename of every Claude Code
		// request) is padded with spaces; one that grows the body (the
		// prompt_cache_key member) uses the headroom readBody left in front
		// of it. Where the spaces would be too many (stripChatParts dropping
		// a large part) the body is compacted in the same buffer instead;
		// only growth beyond the headroom is copied. The handler is the sole
		// holder of the body: no reader exists yet. Nothing below uses spans
		// of the old bytes: ri.modelSpan and ri.edits are done with, the
		// edits' rep are copies, and apply leaves the edits describing the
		// new body for marksInEdits.
		bb.apply(edits, true)
		ri.marked = false
		switch {
		case !fit:
		case mayImage:
			// bodyscan: gated: a request with an image marker and edits: an edit may have removed the marker
			mayImage = scanMarks(bb.b, img) != 0
		default: // no marker before: only the edits can have brought one
			// bodyscan: gated: a request with edits: reads only what they wrote (applyEdits or editInPlace above sorted them)
			mayImage = marksInEdits(bb.b, edits, img) != 0
		}
	}

	if es := s.fitImagesIf(r.Context(), ep, bb.b, mayImage); es != nil {
		// Still the sole holder, no reader yet; findImages' spans die with
		// fitImagesIf. A trimmed or shrunk image makes the body shorter:
		// compacted in place (no padding: the bytes are applyEdits'), copied
		// only when growth in front of the first cut exceeds the headroom.
		bb.apply(es, false)
		ri.marked = false
		le.upIn = int64(len(bb.b))
	}
	return ri
}

// dispatch sends the request with the client's account, retrying on the same
// account where that can help. It takes over the caller's reference on bb; le
// is logged by the caller.
func (s *server) dispatch(w http.ResponseWriter, r *http.Request, ri *reqInfo, bb *bodyBuf, le *logEntry, start time.Time) {
	ctx := r.Context()
	held := true
	releaseHeld := func() {
		if held {
			held = false
			bb.release()
		}
	}
	defer releaseHeld()
	var cw *commitWriter
	clientStream := ri.stream
	if ri.gem != nil {
		clientStream = ri.gem.action == gemStreamGenerate
	}
	if clientStream && s.cfg.EarlyCommit > 0 {
		cw = s.newCommitWriter(w, ri, start)
		w = cw
		defer cw.finish()
	}
	// an image request without a model is Copilot's to judge; on the other
	// endpoints an empty name (e.g. "[1m]" normalised) is not in the catalog
	noModel := ri.ep == epImages && ri.upModel == ""
	if _, known := ri.acct.cat.lookup(ri.upModel); !noModel && ri.acct.cat.loaded() && !known {
		le.status = 404
		s.writeModelNotFound(w, ri.ep, ri.upModel)
		return
	}

	a := ri.acct.a
	strippedStale, cleaned, reauthed, resent, gwRetried := false, false, false, false, false
	force := false           // exchange the token again on the next attempt (after a reauth)
	var waited time.Duration // by attempts sent again: a broken connection, a gateway failure
	var pause time.Duration  // before the next attempt (a gateway failure)
	upEp := ri.ep
	if ri.gem != nil {
		upEp = epChat
	}
retry:
	le.tries++
	le.acct = a.id
	a.lastUsed.Store(time.Now().UnixNano())
	if cw != nil {
		cw.wait(true) // early-commit keepalives keep running through the pause
	}
	if pause > 0 && !sleepCtx(ctx, pause) {
		if cw != nil {
			cw.wait(false)
		}
		le.status = 499
		le.err = "client canceled"
		return
	}
	pause = 0
	sentAt := time.Now()
	resp, cancel, err := s.attempt(ctx, a, ri, bb, r.Header, force, waited)
	force = false
	if cw != nil {
		cw.wait(false)
	}
	if err != nil {
		if ctx.Err() != nil {
			le.status = 499
			le.err = "client canceled"
			return
		}
		if !resent && s.mayResend(ri, err, waited+time.Since(sentAt)) {
			resent, waited = true, waited+time.Since(sentAt)
			s.noteResend(ri, err, waited)
			goto retry
		}
		s.stats.attempts.add("error")
		le.err = err.Error()
		if errors.Is(err, errCredRejected) {
			le.status = 401
			s.writeError(w, ri.ep, 401, "authentication_error", "GitHub rejected the token, or the account has no Copilot access")
			return
		}
		le.status = 502
		s.writeError(w, ri.ep, 502, "api_error", "Copilot request failed: "+clientErrText(err)) // le.err has the detail
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		s.stats.attempts.add("ok")
		if ri.gem != nil && ri.gem.searchName != "" {
			held = false // the search loop owns the body now
			s.serveGeminiSearch(w, r, resp, cancel, ri, le, start, a, bb)
			return
		}
		// a stream that may be continued keeps its body (gemini_cont.go)
		cont := s.newGemCont(r, ri, bb, start)
		var cb *bodyBuf
		if cont != nil && cont.deny == "" {
			if s.holdContBody(int64(len(bb.b))) {
				held, cb = false, bb
			} else {
				cont.deny = "budget"
			}
		}
		releaseHeld() // no more retries: free the body as soon as the transport is done with it
		if ri.gem != nil {
			s.serveGemini(w, r, resp, cancel, ri, le, start, a, cont, cb)
		} else {
			s.serveSuccess(w, resp, cancel, ri, le, start, a)
		}
		return
	}
	// failure: read a bounded error body, then decide whether a retry helps
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	cancel()
	f := &failure{status: resp.StatusCode, header: resp.Header, body: body}
	switch st := resp.StatusCode; {
	// bodyscan: bounded: an upstream error body, at most 64 KiB
	case st == 401 && ri.ep == epResponses && bytes.Contains(body, staleReasoningMarker):
		// a stale encrypted reasoning item, not a credential problem
		if s.cfg.StripStale && !strippedStale {
			strippedStale = true
			if nb := stripEncryptedReasoning(bb.b); nb != nil {
				bb, ri.marked = bb.swap(nb), false
				s.stats.attempts.add("stale_reasoning")
				goto retry
			}
		}
		le.status = 400
		s.writeError(w, ri.ep, 400, "invalid_request_error",
			"Copilot rejected an encrypted reasoning item from another connection; start a new conversation or drop reasoning items")
		return
	case st == 401:
		s.stats.attempts.add("401")
		if !reauthed && a.reauth(s.gh) {
			reauthed, force = true, true
			goto retry
		}
		a.dropCred()
	// bodyscan: bounded: an upstream error body, at most 64 KiB
	case st == 400 && bytes.Contains(body, []byte("model_not_supported")):
		s.stats.attempts.add("model_not_supported")
	case st == 400 && s.cfg.ImageClean && !cleaned:
		// a corrupt image or an ICC profile Copilot cannot handle
		cleaned = true
		if nb := s.cleanImages(bb.b, upEp); nb != nil {
			bb, ri.marked = bb.swap(nb), false
			s.stats.imageRetries.Add(1)
			s.stats.attempts.add("image_clean")
			goto retry
		}
		fallthrough
	case st >= 400 && st < 500 && st != 402 && st != 403 && st != 429:
		// the request itself is wrong
		s.stats.attempts.add("4xx")
		s.capture.add(ri, r.URL.Path, st, body, bb)
	case gatewayFailure(st, body):
		took := time.Since(sentAt)
		if p := gatewayPause(resp.Header); !gwRetried && s.mayRetryGateway(ctx, ri, took, waited+took+p) {
			gwRetried, waited, pause = true, waited+took+p, p
			s.noteGatewayRetry(ri, st, waited)
			goto retry
		}
		s.stats.attempts.add("5xx")
		f.retried = gwRetried
	case st >= 500:
		s.stats.attempts.add("5xx")
	default:
		s.stats.attempts.add(strconv.Itoa(st))
	}
	le.status = f.status
	le.ghReq = resp.Header.Get("X-Github-Request-Id")
	le.err = clip(bytes.TrimSpace(body), 300)
	s.writeUpstreamFailure(w, ri, f)
}

// writeUpstreamFailure forwards an upstream error in the entry protocol's shape.
func (s *server) writeUpstreamFailure(w http.ResponseWriter, ri *reqInfo, f *failure) {
	if gatewayFailure(f.status, f.body) {
		// GitHub's HTML error page is no error message: fixed words instead,
		// with upstream's Retry-After and request ids
		copyResponseHeaders(w.Header(), f.header, false)
		s.writeError(w, ri.ep, f.status, "api_error", gatewayText(f.status, f.retried))
		return
	}
	if b := s.contextFailure(ri.ep, f); b != nil {
		writeJSON(w, 400, b)
		return
	}
	if ri.gem != nil {
		s.writeGeminiFailure(w, f)
		return
	}
	if ri.ep == epImages {
		jsonErrorType(f)
	}
	s.writeFailure(w, f)
}

// mayResend reports whether a request whose attempt failed with err, after
// waiting this long for response headers, is worth sending once more: the
// connection it was on broke. The client has had no part of an answer, and
// the bytes are still held. Not once half the time allowed for the headers
// has passed: the second attempt gets only the rest of it. And not for images,
// which Copilot may have made, and charged for, already.
func (s *server) mayResend(ri *reqInfo, err error, waited time.Duration) bool {
	limit := s.headerLimit(ri)
	return ri.ep != epImages && (limit <= 0 || waited < limit/2) && connBroke(err)
}

// noteResend counts and logs a resend: the access line of a request that
// then succeeds says only tries=2.
func (s *server) noteResend(ri *reqInfo, err error, waited time.Duration) {
	s.stats.attempts.add("conn_broke")
	logEvent("connection broke, request resent", "model", ri.upModel, "waited_ms", strconv.FormatInt(waited.Milliseconds(), 10), "err", err.Error())
}

// gatewayFailure reports whether an upstream error is GitHub's frontend in
// front of the Copilot API failing rather than Copilot answering: a 502, 503
// or 504 whose body is not JSON (the HTML "Unicorn!" page, or a line of text
// such as "Upstream service temporarily unavailable"). A JSON error is
// Copilot's own and is passed on unchanged.
// bodyscan: bounded: an upstream error body, at most 64 KiB
func gatewayFailure(status int, body []byte) bool {
	if status != 502 && status != 503 && status != 504 {
		return false
	}
	b := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(body), []byte("\uFEFF")))
	return len(b) == 0 || (b[0] != '{' && b[0] != '[') || !json.Valid(b)
}

// gatewayText is what a client is told about a gatewayFailure; the body
// itself goes to the access log only.
func gatewayText(status int, retried bool) string {
	var s string
	switch status {
	case 504:
		s = "GitHub Copilot gateway timeout (HTTP 504 from Copilot's frontend)"
	case 502:
		s = "GitHub Copilot gateway error (HTTP 502 from Copilot's frontend)"
	default:
		s = "GitHub Copilot service unavailable (HTTP " + strconv.Itoa(status) + " from Copilot's frontend)"
	}
	if retried {
		s += ", retried once"
	}
	return s
}

// gatewayRetryFast: a gatewayFailure that took longer than this is not
// retried. A frontend that answers fast failed on the way in; one that
// answered only after a long wait most likely timed out on a request Copilot
// was working on, and another try would wait as long again.
const gatewayRetryFast = 20 * time.Second

// mayRetryGateway reports whether a request whose attempt got a
// gatewayFailure after took, with waited used of the header time in all
// (the pause before the retry included), is worth sending once more. The
// client has had no part of an answer (early commit sends only keepalives),
// and the bytes are still held. Not when the client is gone, not after a slow
// failure, not once half the time allowed for the headers has passed, and not
// for images, as in mayResend.
func (s *server) mayRetryGateway(ctx context.Context, ri *reqInfo, took, waited time.Duration) bool {
	limit := s.headerLimit(ri)
	return ctx.Err() == nil && ri.ep != epImages && took < gatewayRetryFast && (limit <= 0 || waited < limit/2)
}

// gatewayPause is how long to wait before retrying a gatewayFailure:
// upstream's Retry-After up to 2 s, else 300-600 ms.
func gatewayPause(h http.Header) time.Duration {
	const most = 2 * time.Second
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return min(time.Duration(n)*time.Second, most)
		}
		if t, err := http.ParseTime(v); err == nil {
			return min(max(time.Until(t), 0), most)
		}
	}
	return 300*time.Millisecond + rand.N(300*time.Millisecond)
}

// sleepCtx waits d; false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// gatewayError is a gatewayFailure of a request comet made itself
// (sendSide): its status, and fixed words for the client.
type gatewayError struct {
	status int
	text   string
	err    *statusError
}

func (e *gatewayError) Error() string      { return e.err.Error() }
func (e *gatewayError) Unwrap() error      { return e.err }
func (e *gatewayError) publicText() string { return e.text }

// sideStatus is the status to answer for err from sendSide: a
// gatewayFailure keeps its own, anything else is 502.
func sideStatus(err error) int {
	var ge *gatewayError
	if errors.As(err, &ge) {
		return ge.status
	}
	return 502
}

// noteGatewayRetry counts and logs a request sent again after a gatewayFailure.
func (s *server) noteGatewayRetry(ri *reqInfo, status int, waited time.Duration) {
	s.stats.attempts.add("gateway_retry")
	logEvent("Copilot gateway failure, request resent", "model", ri.upModel, "status", strconv.Itoa(status), "waited_ms", strconv.FormatInt(waited.Milliseconds(), 10))
}

// headerLimit is how long ri may wait for response headers; 0: no limit.
func (s *server) headerLimit(ri *reqInfo) time.Duration {
	if ri.stream {
		return s.cfg.HeaderTimeout
	}
	return s.cfg.ReqTimeout
}

// attempt sends the request with one account and waits for response headers.
// On success the caller owns resp.Body and must call cancel when done. The
// caller holds a reference on bb for the whole call: the transport may ask
// for the body again (GetBody) until it returns, so the caller may let go of
// it only after that (dispatch: at a 2xx). Each copy handed to the transport
// holds a reference of its own until it is sent or closed. waited is what an
// earlier attempt used up of the time allowed for the headers.
func (s *server) attempt(ctx context.Context, a *account, ri *reqInfo, bb *bodyBuf, in http.Header, force bool, waited time.Duration) (*http.Response, context.CancelFunc, error) {
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	cr, err := a.credential(ctx, s.gh, force)
	if err != nil {
		if ctx.Err() == nil {
			s.stats.tokenRefresh.add("error")
			if errors.Is(err, errCredRejected) {
				a.dropCred()
			}
		}
		return nil, nil, err
	}
	actx, cancel := context.WithCancel(ctx)
	timeout := s.headerLimit(ri)
	var timedOut atomic.Bool
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout-waited, func() { timedOut.Store(true); cancel() })
	}
	sent := &sends{bb: bb}
	var resp *http.Response
	req, err := http.NewRequestWithContext(actx, http.MethodPost, cr.apiBase+ri.upPath(), nil)
	if err == nil {
		req.Body, err = sent.next()
	}
	if err == nil {
		req.ContentLength, req.GetBody = int64(len(bb.b)), sent.next
		req.Header = s.buildHeaders(in, cr, ri)
		resp, err = s.upstream.Do(req)
	}
	if timer != nil && !timer.Stop() && err == nil && timedOut.Load() {
		// headers arrived exactly as the timer fired; treat as timeout
		resp.Body.Close()
		err = errHeaderTimeout
	}
	// No replay after this point: readers the transport dropped go now.
	sent.done(err == nil)
	if err != nil {
		cancel()
		if ctx.Err() == nil && timedOut.Load() {
			err = errHeaderTimeout
		}
		return nil, nil, err
	}
	return resp, cancel, nil
}

func (s *server) serveSuccess(w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc, ri *reqInfo, le *logEntry, start time.Time, a *account) {
	defer cancel()
	defer resp.Body.Close()
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	sse := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	var body io.Reader = resp.Body
	if !sse && ri.ep == epChat && !ri.multi {
		// read a complete answer to fold Claude's per-block choices (chatfix.go)
		b, err := io.ReadAll(io.LimitReader(resp.Body, chatMergeMax+1))
		switch {
		case err != nil || len(b) > chatMergeMax:
			body = io.MultiReader(bytes.NewReader(b), resp.Body)
		default:
			if merged, ok := mergeChoices(b); ok {
				b = merged
				resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
			}
			body = bytes.NewReader(b)
		}
	}
	copyResponseHeaders(w.Header(), resp.Header, sse)
	le.status = resp.StatusCode
	le.ttfb = time.Since(start)
	st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true}
	if sse && (ri.ep == epChat || ri.ep == epResponses || ri.ep == epMessages) {
		st.end = endWatch{ep: ri.ep, on: true}
		// The header waits for upstream's first bytes, so that a stream
		// upstream ends before sending any still gets an HTTP error, which
		// SDKs retry. The client has had nothing since its request, so it
		// waits no longer than a keepalive, nor than early commit would
		// have, both counted from the request: relay sends it alone when a
		// keepalive is due, and lastWrite is set back by the difference.
		if cw, ok := w.(*commitWriter); s.cfg.Keepalive > 0 && !(ok && cw.hasCommitted()) {
			hold := s.cfg.Keepalive
			if ok {
				hold = min(hold, s.cfg.EarlyCommit)
			}
			st.status, st.lastWrite = resp.StatusCode, start.Add(hold-s.cfg.Keepalive)
		}
	}
	if st.status == 0 {
		w.WriteHeader(resp.StatusCode)
		if sse {
			_ = st.rc.Flush()
		}
	}
	var pin streamFilter
	switch {
	case sse && ri.ep == epResponses && s.cfg.PinItemIDs:
		pin = newIDPinner()
	case sse && ri.ep == epChat && !ri.multi:
		pin = newToolIndexer()
	}
	err := s.relay(st, body, sse, cancel, pin)
	if st.end.on && !st.end.complete(st.tail.bytes()) {
		if err == nil {
			err = errUnfinished
		}
		respID := ""
		if p, ok := pin.(*idPinner); ok {
			respID = p.respID
		}
		s.endStream(w, st, ri, err, respID, le)
	}
	le.out = st.written
	s.stats.streamBytes.Add(uint64(st.written))
	le.setTail(readTail(st.tail.bytes(), ri.ep))
	if err != nil {
		le.err = err.Error()
		switch {
		case le.status == 499:
			le.err = "client canceled"
		case errors.Is(err, context.Canceled):
			le.err = "client canceled mid-stream"
		}
	}
}

// endStream ends a passthrough stream that stopped before its protocol's last
// event (err: errUnfinished, errIdle or the read error) so that the client
// sees a failure, not a short answer: an HTTP error while nothing at all has
// been sent (no early commit, header still held), otherwise the protocol's
// error event (streamError; on Responses under upstream's response id, when
// the pinner saw one). Never [DONE] or message_stop: the answer is not
// complete. Nothing is written to a client that is gone; one that left
// before the header is logged as 499, as dispatch does. A cut is counted in
// /stats (stream_cuts) and named on the access line (cut=).
func (s *server) endStream(w http.ResponseWriter, st *streamState, ri *reqInfo, err error, respID string, le *logEntry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if errors.Is(err, context.Canceled) {
		if st.status != 0 {
			le.status = 499
		}
		return
	}
	if st.broken {
		return
	}
	reason := cutReason(err, st.end.any)
	le.cut = reason
	s.stats.streamCuts.add(ri.ep.String() + " " + reason)
	status, msg := 502, "upstream stream ended early ("+cutWords[reason]+")"
	if reason == "idle" {
		status = 504
	}
	if st.status != 0 {
		st.status = 0
		h := w.Header()
		h.Del("Cache-Control")
		h.Del("X-Accel-Buffering")
		s.writeError(w, ri.ep, status, "api_error", msg)
		le.status = status
		return
	}
	ev := append([]byte(st.end.sep()), streamError(ri, status, []byte(msg), respID)...)
	_ = st.writeLocked(ev, true)
}

// cutReason names how a passthrough stream that never reached its last event
// ended: idle (the idle timeout), no_events (not one data line went out),
// reset (a read error: a reset connection or stream, a truncated body) or
// eof (upstream closed it cleanly).
func cutReason(err error, anyData bool) string {
	switch {
	case errors.Is(err, errIdle):
		return "idle"
	case !anyData:
		return "no_events"
	case errors.Is(err, errUnfinished):
		return "eof"
	}
	return "reset"
}

// cutWords is what the error the client gets says of each reason: fixed
// words, never the read error, which may name comet's own address.
var cutWords = map[string]string{"idle": "idle timeout", "no_events": "no events", "reset": "reset", "eof": "eof"}

func describeMask(m uint8) string {
	var parts []string
	if m&bitChat != 0 {
		parts = append(parts, "/v1/chat/completions")
	}
	if m&bitResponses != 0 {
		parts = append(parts, "/v1/responses")
	}
	if m&bitMessages != 0 {
		parts = append(parts, "/v1/messages")
	}
	if m&bitImageGen != 0 {
		parts = append(parts, "/v1/images/generations")
	}
	if m&bitImageEdit != 0 {
		parts = append(parts, "/v1/images/edits")
	}
	if m&bitEmbeddings != 0 {
		parts = append(parts, "/v1/embeddings")
	}
	if m&bitOther != 0 {
		parts = append(parts, "endpoints comet does not serve")
	}
	return strings.Join(parts, ", ")
}
