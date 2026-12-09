package main

// Early commit for streaming requests (COMET_STREAM_EARLY_COMMIT, default 20s).
//
// While a reasoning model thinks, Copilot may hold back the response headers:
// measured 30 s for gpt-5.4-nano at high effort, with nothing on the wire.
// Proxies in front of comet (Cloudflare: about 100 s) drop a connection that
// long without a byte. So when a streaming request has waited this long for
// upstream headers, comet sends 200 and the stream's headers itself, then
// keepalives until upstream answers.
//
// Nothing of the answer has been sent yet, so retries (a fresh Copilot token,
// cleaned images) still work. If the request fails, the error can no longer be
// an HTTP status: it is sent as the protocol's own in-stream error event
// (chat: data {"error"}, messages: event: error, responses:
// response.failed, Gemini: an error object), keeping its type and code, so
// context-length errors are still recognised.

import (
	"bytes"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type commitWriter struct {
	under http.ResponseWriter
	rc    *http.ResponseController
	s     *server
	ri    *reqInfo

	mu        sync.Mutex
	timer     *time.Timer
	deadline  time.Time // first commit at
	waiting   bool      // an attempt is waiting for upstream headers
	committed bool      // headers sent by comet
	sent      time.Time // the last keepalive (or the headers) the timer wrote
	closed    bool      // dispatch returned: never write again
	errStatus int       // an error response is being buffered
	errBody   []byte
}

func (s *server) newCommitWriter(w http.ResponseWriter, ri *reqInfo, start time.Time) *commitWriter {
	return &commitWriter{under: w, rc: http.NewResponseController(w), s: s, ri: ri, deadline: start.Add(s.cfg.EarlyCommit)}
}

func (c *commitWriter) Header() http.Header { return c.under.Header() }

func (c *commitWriter) WriteHeader(code int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.committed {
		c.under.WriteHeader(code)
		return
	}
	if code >= 300 {
		c.errStatus = code
	}
}

func (c *commitWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.committed && c.errStatus > 0 {
		c.errBody = append(c.errBody, p...)
		c.mu.Unlock()
		return len(p), nil
	}
	c.mu.Unlock()
	return c.under.Write(p)
}

func (c *commitWriter) FlushError() error { return c.rc.Flush() }
func (c *commitWriter) Unwrap() http.ResponseWriter {
	return c.under
}

// wait marks an attempt as waiting for upstream headers (or done waiting).
// Only while waiting does the timer write; the handler writes only while not.
func (c *commitWriter) wait(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = on
	if on && c.timer == nil && !c.closed {
		c.timer = time.AfterFunc(max(time.Until(c.deadline), 0), c.tick)
	}
}

func (c *commitWriter) tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.waiting {
		_ = c.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if !c.committed {
			h := c.under.Header()
			if c.ri.gem != nil && !c.ri.gem.sse {
				h.Set("Content-Type", "application/json")
			} else {
				h.Set("Content-Type", "text/event-stream")
			}
			h.Set("Cache-Control", "no-cache")
			h.Set("X-Accel-Buffering", "no")
			c.under.WriteHeader(200)
			c.committed = true
			c.s.stats.earlyCommits.Add(1)
		}
		if c.ri.gem != nil && !c.ri.gem.sse {
			_, _ = c.under.Write([]byte("\n")) // whitespace before the JSON array
		} else {
			_, _ = c.under.Write(pingComment)
		}
		_ = c.rc.Flush()
		c.sent = time.Now()
	}
	period := c.s.cfg.Keepalive
	if period <= 0 || period > 20*time.Second {
		period = 20 * time.Second
	}
	c.timer.Reset(period)
}

// hasCommitted: the timer has sent the stream's headers.
func (c *commitWriter) hasCommitted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.committed
}

// sentAt is when the timer last wrote to the client, zero if it never did.
// The stream's own headers are swallowed after a commit, so relay times its
// first keepalive from this (streamState.sinceLastWrite).
func (c *commitWriter) sentAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent
}

// finish stops the timer for good and, after a commit, turns a buffered
// error response into the protocol's in-stream error.
func (c *commitWriter) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
	}
	if !c.committed || c.errStatus == 0 {
		return
	}
	ev := streamError(c.ri, c.errStatus, c.errBody, "")
	_ = c.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, _ = c.under.Write(ev)
	_ = c.rc.Flush()
}

// streamError renders an error response (status, body in the entry
// protocol's error shape) as that protocol's in-stream error event. On
// Responses the event carries respID, the response id the stream's own
// events had (SDKs' stream helpers reject a response.failed under another
// id), or resp_<request id> when there was none.
func streamError(ri *reqInfo, status int, body []byte, respID string) []byte {
	body = bytes.TrimSpace(body)
	jsonBody := json1line(body)
	msg, code, typ := errorFields(body)
	if msg == "" {
		msg = string(body)
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	if ri.gem != nil {
		if jsonBody == nil {
			jsonBody = appendGeminiError(nil, status, msg)
		}
		if ri.gem.sse {
			return append(append([]byte("data: "), jsonBody...), "\n\n"...)
		}
		return append(append([]byte("["), jsonBody...), ']')
	}
	switch ri.ep {
	case epMessages:
		if jsonBody == nil || typ == "" {
			jsonBody = []byte(`{"type":"error","error":{"type":"api_error","message":` + string(quoteJSON(msg)) + `}}`)
		}
		return append(append([]byte("event: error\ndata: "), jsonBody...), "\n\n"...)
	case epResponses:
		if code == "" {
			code = typ
		}
		if code == "" {
			code = strconv.Itoa(status)
		}
		if respID == "" {
			respID = "resp_" + ri.requestID
		}
		ev := `{"type":"response.failed","sequence_number":0,"response":{"id":` + string(quoteJSON(respID)) +
			`,"object":"response","status":"failed","output":[],"error":{"code":` + string(quoteJSON(code)) +
			`,"message":` + string(quoteJSON(msg)) + `}}}`
		return []byte("event: response.failed\ndata: " + ev + "\n\n")
	default:
		if jsonBody == nil {
			jsonBody = []byte(`{"error":{"message":` + string(quoteJSON(msg)) + `,"type":"api_error","code":` + string(quoteJSON(strconv.Itoa(status))) + `}}`)
		}
		return append(append([]byte("data: "), jsonBody...), "\n\n"...)
	}
}

// json1line returns a JSON object body on one line, nil when body is not one.
func json1line(b []byte) []byte {
	if len(b) == 0 || b[0] != '{' {
		return nil
	}
	if end, ok := skipValue(b, 0); !ok || end != len(b) {
		return nil
	}
	// newlines can only be whitespace between tokens; strings escape them
	b = bytes.ReplaceAll(b, []byte("\r"), nil)
	return bytes.ReplaceAll(b, []byte("\n"), []byte(" "))
}

// errorFields reads error.message / error.code / error.type (or the top level).
func errorFields(b []byte) (msg, code, typ string) {
	if len(b) == 0 || b[0] != '{' {
		return
	}
	obj := span{0, len(b)}
	if e := field(b, obj, "error"); isObject(b, e) {
		obj = e
	}
	msg = strValue(b, field(b, obj, "message"))
	typ = strValue(b, field(b, obj, "type"))
	c := field(b, obj, "code")
	if isString(b, c) {
		code = strValue(b, c)
	}
	return
}
