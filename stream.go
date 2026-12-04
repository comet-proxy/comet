package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var forwardRespHeaders = []string{
	"Content-Type", "X-Request-Id", "X-Github-Request-Id", "Retry-After",
	"X-Ratelimit-Limit", "X-Ratelimit-Remaining", "X-Ratelimit-Reset",
	"X-Ratelimit-Limit-Requests", "X-Ratelimit-Remaining-Requests",
	"X-Ratelimit-Limit-Tokens", "X-Ratelimit-Remaining-Tokens",
	"Request-Id", "Anthropic-Ratelimit-Requests-Remaining",
}

type streamState struct {
	mu       sync.Mutex
	w        http.ResponseWriter
	rc       *http.ResponseController
	boundary bool // last written byte ends an SSE event
	lastData atomic.Int64
	lastPing int64
	idle     atomic.Bool
	tail     tailWindow
	written  int64
	ping     []byte // keepalive bytes; nil = ": ping\n\n"
}

// streamFilter transforms a response stream chunk by chunk (Responses id
// pinning, Gemini transcoding). feed's result is valid until the next call;
// flush is called once when upstream ends, err nil on a clean EOF.
type streamFilter interface {
	feed(chunk []byte) []byte
	flush(err error) []byte
}

// tailWindow keeps the last 2 KiB of the stream for usage extraction.
type tailWindow struct {
	buf [2048]byte
	n   int
}

func (t *tailWindow) add(p []byte) {
	if len(p) >= len(t.buf) {
		copy(t.buf[:], p[len(p)-len(t.buf):])
		t.n = len(t.buf)
		return
	}
	if t.n+len(p) > len(t.buf) {
		drop := t.n + len(p) - len(t.buf)
		copy(t.buf[:], t.buf[drop:t.n])
		t.n -= drop
	}
	copy(t.buf[t.n:], p)
	t.n += len(p)
}

func (t *tailWindow) bytes() []byte { return t.buf[:t.n] }

const writeTimeout = 60 * time.Second

func (st *streamState) write(p []byte, flush bool) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.writeLocked(p, flush)
}

func (st *streamState) writeLocked(p []byte, flush bool) error {
	_ = st.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	n, err := st.w.Write(p)
	st.written += int64(n)
	if n > 0 {
		st.boundary = bytes.HasSuffix(p[:n], []byte("\n\n"))
		st.tail.add(p[:n])
	}
	if err == nil && flush {
		err = st.rc.Flush()
	}
	return err
}

// copyResponseHeaders copies whitelisted upstream response headers.
func copyResponseHeaders(dst, src http.Header, sse bool) {
	for _, k := range forwardRespHeaders {
		if v := src.Values(k); len(v) > 0 {
			dst[k] = v
		}
	}
	if sse {
		dst["Cache-Control"] = []string{"no-cache"}
		dst["X-Accel-Buffering"] = []string{"no"}
	} else if cl := src.Get("Content-Length"); cl != "" {
		dst["Content-Length"] = []string{cl}
	}
}

// relay streams the upstream body to the client. For SSE it flushes every
// read and sends ": ping" comments at event boundaries while upstream is
// quiet. Any body is cancelled after the idle timeout without data.
func (s *server) relay(st *streamState, body io.Reader, sse bool, cancel context.CancelFunc, pin streamFilter) error {
	bp := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)
	buf := *bp
	st.lastData.Store(time.Now().UnixNano())
	if sse || s.cfg.IdleTimeout > 0 {
		period := s.cfg.Keepalive
		if !sse || period <= 0 || (s.cfg.IdleTimeout > 0 && s.cfg.IdleTimeout < period) {
			period = s.cfg.IdleTimeout
		}
		if period > 0 {
			// done (guarded by st.mu) ends the timer for good: Stop does not
			// wait for a callback already running, and a callback must never
			// write or re-arm after relay returned (the handler may be gone).
			done := false
			defer func() {
				st.mu.Lock()
				done = true
				st.mu.Unlock()
			}()
			var tp atomic.Pointer[time.Timer]
			tp.Store(time.AfterFunc(period, func() {
				now := time.Now().UnixNano()
				quiet := time.Duration(now - st.lastData.Load())
				st.mu.Lock()
				defer st.mu.Unlock()
				if done {
					return
				}
				if s.cfg.IdleTimeout > 0 && quiet >= s.cfg.IdleTimeout {
					st.idle.Store(true)
					cancel()
					return
				}
				if sse && s.cfg.Keepalive > 0 && quiet >= s.cfg.Keepalive && st.boundary && time.Duration(now-st.lastPing) >= s.cfg.Keepalive {
					st.lastPing = now
					p := st.ping
					if p == nil {
						p = pingComment
					}
					_ = st.writeLocked(p, true)
				}
				if t := tp.Load(); t != nil {
					t.Reset(period)
				}
			}))
			defer tp.Load().Stop()
		}
	}
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			st.lastData.Store(time.Now().UnixNano())
			chunk := buf[:n]
			if pin != nil {
				chunk = pin.feed(chunk)
			}
			if len(chunk) > 0 {
				if err := st.write(chunk, sse); err != nil {
					return err
				}
			}
		}
		if rerr != nil {
			var err error
			switch {
			case errors.Is(rerr, io.EOF):
			case st.idle.Load():
				err = errIdle
			default:
				err = rerr
			}
			if pin != nil {
				if rest := pin.flush(err); len(rest) > 0 {
					_ = st.write(rest, sse)
				}
			}
			return err
		}
	}
}

var errIdle = errors.New("upstream stream idle timeout")

var pingComment = []byte(": ping\n\n")

// tailUsage is what the end of a response says about the generation.
type tailUsage struct {
	in, out, cached, reasoning int64
	finish                     string // as the entry protocol names it
}

// readTail reads token counts and the finish reason from the end of a
// response (stream or JSON body). Copilot writes JSON keys in alphabetical
// order, so "usage", the event "type" and a top-level "status" all sit at the
// end, inside the 2 KiB window, however long the answer was.
func readTail(b []byte, ep endpoint) tailUsage {
	var u tailUsage
	u.in, u.out = usageFromTail(b)
	if v, ok := lastIntAfter(b, "cached_tokens"); ok {
		u.cached = v
	} else if v, ok := lastIntAfter(b, "cache_read_input_tokens"); ok {
		u.cached = v
	}
	u.reasoning, _ = lastIntAfter(b, "reasoning_tokens")
	switch ep {
	case epChat:
		u.finish = lastStrAfter(b, "finish_reason")
	case epMessages:
		u.finish = lastStrAfter(b, "stop_reason")
	case epResponses:
		// stream: the last event's type; JSON body: the response's status
		if t := lastStrAfter(b, "type"); len(t) > 9 && t[:9] == "response." {
			u.finish = t[9:]
		} else {
			u.finish = lastStrAfter(b, "status")
		}
	}
	return u
}

// truncatedFinish reports a finish reason that means the output limit was hit.
// Responses' "incomplete" also covers a content filter stop: its reason sits
// at the start of the object, outside the window.
func truncatedFinish(f string) bool {
	switch f {
	case "length", "max_tokens", "incomplete", "MAX_TOKENS":
		return true
	}
	return false
}

// usageFromTail extracts token counts from the end of a response.
func usageFromTail(b []byte) (in, out int64) {
	if v, ok := lastIntAfter(b, "prompt_tokens"); ok {
		in = v
	} else if v, ok := lastIntAfter(b, "input_tokens"); ok {
		in = v
	}
	if v, ok := lastIntAfter(b, "completion_tokens"); ok {
		out = v
	} else if v, ok := lastIntAfter(b, "output_tokens"); ok {
		out = v
	}
	return
}

// idPinner fixes Copilot's Responses streams, where one output item's id
// differs between events (Codex then renders the text twice). It remembers
// the id announced by response.output_item.added per output_index and
// rewrites later item_id / item.id values to it. Only complete lines that
// mention "output_index" are inspected; everything else passes untouched.
type idPinner struct {
	ids     map[int64]string
	partial []byte
	out     []byte
}

func newIDPinner() *idPinner { return &idPinner{ids: map[int64]string{}} }

var outputIndexKey = []byte(`"output_index"`)

func (p *idPinner) feed(chunk []byte) []byte {
	p.out = p.out[:0]
	data := chunk
	if len(p.partial) > 0 {
		p.partial = append(p.partial, chunk...)
		data = p.partial
	}
	last := bytes.LastIndexByte(data, '\n')
	if last < 0 {
		if len(p.partial) == 0 {
			p.partial = append(p.partial, chunk...)
		}
		return nil
	}
	complete, rest := data[:last+1], data[last+1:]
	if !bytes.Contains(complete, outputIndexKey) {
		p.out = append(p.out, complete...)
	} else {
		for len(complete) > 0 {
			i := bytes.IndexByte(complete, '\n')
			line := complete[:i+1]
			complete = complete[i+1:]
			p.out = append(p.out, p.fixLine(line)...)
		}
	}
	p.partial = append(p.partial[:0], rest...)
	return p.out
}

func (p *idPinner) flush(error) []byte {
	out := p.partial
	p.partial = nil
	return out
}

func (p *idPinner) fixLine(line []byte) []byte {
	if !bytes.HasPrefix(line, []byte("data:")) || !bytes.Contains(line, outputIndexKey) {
		return line
	}
	js := bytes.TrimSpace(line[5:])
	start := bytes.Index(line, js)
	if start < 0 {
		return line
	}
	var m [4]member
	if !scanTop(js, m[:], "type", "output_index", "item_id", "item") {
		return line
	}
	idxSp := m[1].value
	if !idxSp.ok() {
		return line
	}
	idx, ok := parseInt(js[idxSp.start:idxSp.end])
	if !ok {
		return line
	}
	typ := strValue(js, m[0].value)
	var target span
	switch {
	case typ == "response.output_item.added":
		if id := field(js, m[3].value, "id"); id.ok() {
			p.ids[idx] = strValue(js, id)
		}
		return line
	case m[2].found():
		target = m[2].value
	case m[3].found():
		target = field(js, m[3].value, "id")
	}
	want, known := p.ids[idx]
	if !known || !target.ok() || strEquals(js, target, want) {
		return line
	}
	fixed := applyEdits(js, []edit{{span: target, rep: quoteJSON(want)}}, nil)
	out := make([]byte, 0, len(line)+len(want))
	out = append(out, line[:start]...)
	out = append(out, fixed...)
	out = append(out, line[start+len(js):]...)
	return out
}

func parseInt(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var n int64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}
