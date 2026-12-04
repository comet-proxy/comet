package main

import (
	"bytes"
	"context"
	"errors"
	"io"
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
func (s *server) handleGenerate(w http.ResponseWriter, r *http.Request, ep endpoint) {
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

	ri := &reqInfo{ep: ep, requestID: r.Header.Get("X-Request-Id")}
	if ep == epResponses && strings.HasSuffix(r.URL.Path, "/compact") {
		ri.compact = true
		le.ep = "responses_compact"
	}
	if ri.requestID == "" {
		ri.requestID = newUUID()
	}
	le.id = ri.requestID
	if nb := s.convertAttachments(bb.b, ep); nb != nil {
		bb.replace(nb) // sole holder of the body here; spans below are taken from the new bytes
		le.upIn = int64(len(nb))
	}
	if err := scanRequest(bb.b, ri, r.Header.Get("X-Session-Id")); err != nil {
		le.status = 400
		s.writeError(w, ep, 400, "invalid_request_error", err.Error())
		return
	}
	le.model, le.stream, le.maxOut = ri.model, ri.stream, ri.maxOut
	if ri.model == "" {
		le.status = 400
		s.writeError(w, ep, 400, "invalid_request_error", "missing model")
		return
	}
	ri.upModel = s.models.resolve(ri.model, s.cat.has())
	le.upModel, le.init = ri.upModel, ri.initiator

	if bit := ep.bit(); bit != 0 {
		if mask, known := s.cat.lookup(ri.upModel); known && mask != 0 && mask&bit == 0 {
			le.status = 400
			s.writeError(w, ep, 400, "invalid_request_error",
				"model \""+ri.upModel+"\" is only served via "+describeMask(mask)+" on Copilot")
			return
		}
	}
	if ep != epEmbeddings && !ri.compact {
		if eb := s.precheckContext(ep, ri.upModel, bb.b); eb != nil {
			le.status, le.err = 400, "context check: prompt over limit"
			writeJSON(w, 400, eb)
			return
		}
	}

	// body edits
	edits := ri.edits
	if ri.upModel != ri.model && ri.modelSpan.ok() {
		edits = append(edits, edit{span: ri.modelSpan, rep: quoteJSON(ri.upModel)})
	}
	if ep == epChat && s.cfg.StripParts && mayHaveUnsupportedParts(bb.b) {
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
	if len(edits) > 0 {
		dst := getBuf(len(bb.b) + 256)
		out := applyEdits(bb.b, edits, dst)
		if cap(out) == cap(dst) {
			bb.own(out)
		} else {
			putBuf(dst)
		}
		bb.b = out
	}

	if nb := s.fitImages(r.Context(), ep, bb.b); nb != nil {
		bb.replace(nb) // still the sole holder
		le.upIn = int64(len(nb))
	}

	held = false // dispatch takes over the body reference
	s.dispatch(w, r, ri, bb, &le, start)
}

// dispatch runs the account loop: pick, attempt, cool down, fail over. It
// takes over the caller's reference on bb; le is logged by the caller.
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
	cands := s.pool.pick(ri.sess, ri.upModel, s.cfg.MaxTries)
	if len(cands) == 0 {
		le.status = 503
		s.stats.noAccount.Add(1)
		s.writeNoAccount(w, ri.ep, ri.upModel)
		return
	}

	var last *failure
	var lastErr error
	strippedStale, cleaned := false, false
	upEp := ri.ep
	if ri.gem != nil {
		upEp = epChat
	}
	for i := 0; i < len(cands); i++ {
		a := cands[i]
		reauthed := false
	retrySame:
		le.tries++
		le.acct = a.id
		a.lastUsed.Store(time.Now().UnixNano())
		if cw != nil {
			cw.wait(true)
		}
		resp, cancel, err := s.attempt(ctx, a, ri, bb, r.Header, reauthed)
		if cw != nil {
			cw.wait(false)
		}
		if err != nil {
			if ctx.Err() != nil {
				le.status = 499
				le.err = "client canceled"
				return
			}
			lastErr = err
			s.stats.attempts.add("error")
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			s.stats.attempts.add("ok")
			a.ok.Add(1)
			if ri.gem != nil && ri.gem.searchName != "" {
				held = false // the search loop owns the body now
				s.serveGeminiSearch(w, r, resp, cancel, ri, le, start, a, bb)
				return
			}
			releaseHeld() // no more retries: free the body as soon as the transport is done with it
			if ri.gem != nil {
				s.serveGemini(w, resp, cancel, ri, le, start, a)
			} else {
				s.serveSuccess(w, resp, cancel, ri, le, start, a)
			}
			return
		}
		// failure: read a bounded error body, then classify
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		f := &failure{status: resp.StatusCode, header: resp.Header, body: body}
		now := s.pool.now()
		model := ri.upModel
		switch st := resp.StatusCode; {
		case st == 401:
			if ri.ep == epResponses && bytes.Contains(body, staleReasoningMarker) {
				// a stale encrypted reasoning item, not a credential problem
				if s.cfg.StripStale && !strippedStale {
					strippedStale = true
					if nb := stripEncryptedReasoning(bb.b); nb != nil {
						bb.b = nb
						s.stats.attempts.add("stale_reasoning")
						goto retrySame
					}
				}
				le.status = 400
				s.writeError(w, ri.ep, 400, "invalid_request_error",
					"Copilot rejected an encrypted reasoning item from another connection; start a new conversation or drop reasoning items")
				return
			}
			s.stats.attempts.add("401")
			a.failed.Add(1)
			if a.kind == credOAuth && !reauthed {
				reauthed = true
				a.dropCred()
				goto retrySame
			}
			a.cool(now, 30*time.Minute, "upstream 401", "")
			a.dropCred()
		case st == 402:
			s.stats.attempts.add("402")
			a.failed.Add(1)
			a.cool(now, s.cfg.Cool402, "quota exhausted (402)", model)
			go s.fixQuotaCooldown(a, model)
		case st == 403:
			s.stats.attempts.add("403")
			a.failed.Add(1)
			a.cool(now, 30*time.Minute, "upstream 403", model)
		case st == 400 && bytes.Contains(body, []byte("model_not_supported")):
			s.stats.attempts.add("model_not_supported")
			a.cool(now, 30*time.Minute, "model not supported", model)
		case st == 429:
			s.stats.attempts.add("429")
			a.failed.Add(1)
			a.cool(now, retryAfter(resp.Header, now), "rate limited (429)", "")
		case st >= 500:
			s.stats.attempts.add("5xx")
			a.failed.Add(1)
			a.cool(now, 15*time.Second, "upstream "+strconv.Itoa(st), "")
		default:
			if st == 400 && s.cfg.ImageClean && !cleaned {
				// a corrupt image or an ICC profile Copilot cannot handle
				cleaned = true
				if nb := s.cleanImages(bb.b, upEp); nb != nil {
					bb.b = nb
					s.stats.imageRetries.Add(1)
					s.stats.attempts.add("image_clean")
					goto retrySame
				}
			}
			// the request itself is wrong: another account will not help
			s.stats.attempts.add("4xx")
			s.capture.add(ri, r.URL.Path, st, body, bb)
			le.status = st
			le.err = clip(bytes.TrimSpace(body), 300)
			s.writeUpstreamFailure(w, ri, f)
			return
		}
		last = f
	}

	if last != nil {
		le.status = last.status
		le.err = clip(bytes.TrimSpace(last.body), 300)
		s.writeUpstreamFailure(w, ri, last)
		return
	}
	le.status = 502
	msg := "no upstream account could serve the request"
	if lastErr != nil {
		le.err = lastErr.Error()
		msg += ": " + lastErr.Error()
	}
	s.writeError(w, ri.ep, 502, "api_error", msg)
}

// writeUpstreamFailure forwards an upstream error in the entry protocol's shape.
func (s *server) writeUpstreamFailure(w http.ResponseWriter, ri *reqInfo, f *failure) {
	if b := s.contextFailure(ri.ep, f); b != nil {
		writeJSON(w, 400, b)
		return
	}
	if ri.gem != nil {
		s.writeGeminiFailure(w, f)
		return
	}
	s.writeFailure(w, f)
}

// attempt sends the request with one account and waits for response headers.
// On success the caller owns resp.Body and must call cancel when done.
func (s *server) attempt(ctx context.Context, a *account, ri *reqInfo, bb *bodyBuf, in http.Header, force bool) (*http.Response, context.CancelFunc, error) {
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	cr, err := a.credential(ctx, s.gh, force)
	if err != nil {
		if ctx.Err() == nil {
			s.handleCredErr(a, err)
			s.stats.tokenRefresh.add("error")
		}
		return nil, nil, err
	}
	actx, cancel := context.WithCancel(ctx)
	timeout := s.cfg.HeaderTimeout
	if !ri.stream {
		timeout = s.cfg.ReqTimeout
	}
	var timedOut atomic.Bool
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() { timedOut.Store(true); cancel() })
	}
	rd := bb.reader()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, cr.apiBase+ri.upPath(), rd)
	if err != nil {
		rd.Close() // gives back the body reference reader() took
		if timer != nil {
			timer.Stop()
		}
		cancel()
		return nil, nil, err
	}
	req.ContentLength = int64(len(bb.b))
	req.GetBody = func() (io.ReadCloser, error) { return bb.reader(), nil }
	req.Header = s.buildHeaders(in, cr, ri)
	resp, err := s.upstream.Do(req)
	if timer != nil && !timer.Stop() && err == nil && timedOut.Load() {
		// headers arrived exactly as the timer fired; treat as timeout
		resp.Body.Close()
		err = errors.New("upstream header timeout")
	}
	if err != nil {
		cancel()
		if ctx.Err() == nil {
			if timedOut.Load() {
				err = errors.New("upstream header timeout")
			}
			a.failed.Add(1)
			a.cool(s.pool.now(), 15*time.Second, "upstream error: "+err.Error(), "")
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
	copyResponseHeaders(w.Header(), resp.Header, sse)
	w.WriteHeader(resp.StatusCode)
	le.status = resp.StatusCode
	le.ttfb = time.Since(start)
	st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true}
	if sse {
		_ = st.rc.Flush()
	}
	var pin streamFilter
	if sse && ri.ep == epResponses && s.cfg.PinItemIDs {
		pin = newIDPinner()
	}
	err := s.relay(st, resp.Body, sse, cancel, pin)
	le.out = st.written
	s.stats.streamBytes.Add(uint64(st.written))
	le.setTail(readTail(st.tail.bytes(), ri.ep))
	if err != nil {
		le.err = err.Error()
		if errors.Is(err, context.Canceled) {
			le.err = "client canceled mid-stream"
		}
	}
}

// fixQuotaCooldown asks GitHub when the quota resets and adjusts the 402 cooldown.
func (s *server) fixQuotaCooldown(a *account, model string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reset, err := a.refreshQuota(ctx, s.gh)
	if err != nil || reset.IsZero() {
		return
	}
	now := s.pool.now()
	d := reset.Sub(now)
	if d <= 0 {
		return
	}
	if d > 24*time.Hour {
		d = 24 * time.Hour
	}
	a.mu.Lock()
	if a.modelCool == nil {
		a.modelCool = map[string]int64{}
	}
	a.modelCool[model] = now.Add(d).UnixNano()
	a.mu.Unlock()
}

// retryAfter parses Retry-After (seconds or HTTP date), clamped to [5s, 1h], default 60s.
func retryAfter(h http.Header, now time.Time) time.Duration {
	d := 60 * time.Second
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			d = time.Duration(n) * time.Second
		} else if t, err := http.ParseTime(v); err == nil {
			d = t.Sub(now)
		}
	}
	return min(max(d, 5*time.Second), time.Hour)
}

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
	return strings.Join(parts, ", ")
}
