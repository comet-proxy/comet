package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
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
	mu        sync.Mutex
	w         http.ResponseWriter
	rc        *http.ResponseController
	boundary  bool      // last written byte ends an SSE event
	lastWrite time.Time // last write to the client, keepalives included (mu)
	ended     bool      // the client has the stream's last event: no keepalive after it (mu)
	lastData  atomic.Int64
	idle      atomic.Bool
	tail      tailWindow
	written   int64
	ping      []byte // keepalive bytes; nil = ": ping\n\n"
}

// streamFilter transforms a response stream chunk by chunk (Responses id
// pinning, Gemini transcoding). feed's result is valid until the next call;
// flush is called once when upstream ends, err nil on a clean EOF.
type streamFilter interface {
	feed(chunk []byte) []byte
	flush(err error) []byte
}

// filterEnd is a streamFilter that knows when it has written the stream's
// last event (gemStream: the closing chunk or an error); whatever upstream
// sends after it is dropped, and relay sends no keepalive after it.
type filterEnd interface {
	ended() bool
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

// writeChunk writes what the filter made of one upstream read. last: it ends
// with the stream's last event, after which no keepalive may go out; that is
// marked under the same lock as the write, so none can come between.
func (st *streamState) writeChunk(p []byte, flush, last bool) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if last {
		st.ended = true
	}
	if len(p) == 0 {
		return nil
	}
	return st.writeLocked(p, flush)
}

func (st *streamState) writeLocked(p []byte, flush bool) error {
	_ = st.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	n, err := st.w.Write(p)
	st.written += int64(n)
	if err == nil && flush {
		err = st.rc.Flush()
	}
	if n > 0 {
		st.boundary = bytes.HasSuffix(p[:n], []byte("\n\n"))
		st.tail.add(p[:n])
		// stamped once the bytes are out: a write that blocked (a slow
		// client) is not silence, and no keepalive follows it at once
		st.lastWrite = time.Now()
	}
	return err
}

// sinceLastWrite is how long the client has had nothing, as relay or
// withPings start. Before relay's first round the last bytes were the
// response headers, sent just before, unless early commit sent its own long
// before: those were swallowed, and the client last got that writer's
// keepalive (earlycommit.go).
func (st *streamState) sinceLastWrite() time.Duration {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastWrite.IsZero() {
		st.lastWrite = time.Now()
		if cw, ok := st.w.(*commitWriter); ok {
			if t := cw.sentAt(); !t.IsZero() {
				st.lastWrite = t
			}
		}
	}
	return time.Since(st.lastWrite)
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
// write and, at an event boundary, sends a keepalive (st.ping) once the
// client has had nothing for the keepalive period. That is timed from comet's
// last write, not from upstream's last read: a filter can turn minutes of
// upstream bytes into nothing (Gemini: reasoning the client did not ask for,
// a tool call's arguments until they close), and a proxy in front may drop a
// connection idle for a few minutes. Any body is cancelled once upstream has
// sent nothing for the idle timeout; keepalives do not count there.
func (s *server) relay(st *streamState, body io.Reader, sse bool, cancel context.CancelFunc, pin streamFilter) error {
	bp := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)
	buf := *bp
	st.lastData.Store(time.Now().UnixNano())
	since := st.sinceLastWrite()
	if sse || s.cfg.IdleTimeout > 0 {
		period := s.cfg.Keepalive
		if !sse || period <= 0 || (s.cfg.IdleTimeout > 0 && s.cfg.IdleTimeout < period) {
			period = s.cfg.IdleTimeout
		}
		if period > 0 {
			first := period
			if sse && s.cfg.Keepalive > 0 {
				// due a keepalive period after the client's last byte, which
				// may be well before relay began (an earlier search round,
				// early commit)
				first = min(first, max(s.cfg.Keepalive-since, 0))
			}
			// done (guarded by st.mu) ends the timer for good: Stop does not
			// wait for a callback already running, and a callback must never
			// write or re-arm after relay returned (the handler may be gone).
			done := false
			defer func() {
				st.mu.Lock()
				done = true
				st.mu.Unlock()
			}()
			// The timer is made unarmed and armed only once tp holds it:
			// first may be 0, and a callback that ran before the Store found
			// no timer to re-arm, leaving the rest of the stream with neither
			// keepalive nor idle timeout.
			var tp atomic.Pointer[time.Timer]
			tm := time.AfterFunc(time.Hour, func() {
				quiet := time.Duration(time.Now().UnixNano() - st.lastData.Load())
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
				next := period
				if sse && s.cfg.Keepalive > 0 && !st.ended {
					silent := time.Since(st.lastWrite)
					switch {
					case silent < s.cfg.Keepalive:
						// due a keepalive period after the last write, not a
						// whole period after this tick
						next = min(next, s.cfg.Keepalive-silent)
					case st.boundary:
						p := st.ping
						if p == nil {
							p = pingComment
						}
						_ = st.writeLocked(p, true)
					}
				}
				tp.Load().Reset(next)
			})
			tp.Store(tm)
			tm.Reset(first)
			defer tm.Stop()
		}
	}
	ender, _ := pin.(filterEnd)
	ended := false
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			st.lastData.Store(time.Now().UnixNano())
			chunk := buf[:n]
			if pin != nil {
				chunk = pin.feed(chunk)
			}
			last := !ended && ender != nil && ender.ended()
			if len(chunk) > 0 || last {
				if err := st.writeChunk(chunk, sse, last); err != nil {
					return err
				}
				ended = ended || last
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
					// the stream's last bytes (gemStream: the closing chunk
					// or an error), unless a web search round follows
					_ = st.writeChunk(rest, sse, ender == nil || ender.ended())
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

// idPinner fixes Copilot's Responses streams, where ids change from event
// to event: one output item arrives under one id on response.output_item.added,
// others on its deltas, another on output_item.done and yet another in the
// response.completed snapshot, and each response event carries a different
// response id. Codex then renders the text twice, and clients that merge the
// final snapshot by item id (the AI SDK, OpenCode) add every item again. The
// pinner keeps the first response id and, per output_index, the id
// output_item.added announced (made up when it had none) and writes them into
// every later event. A compaction item keeps the ciphertext output_item.done
// carried, which Copilot may rewrap in the snapshot. Only complete lines that
// mention "output_index" or "response" are inspected.
//
// A rewritten line costs no allocation once the stream is under way: each
// pinned id is kept with its JSON literal (quoteJSON of it, the bytes written
// in its place), and the edited payload and the line are built in two
// buffers the pinner reuses. The line fixLine returns is valid until its next
// call; lineFilter.feed copies it out at once.
type idPinner struct {
	lineFilter
	ids     map[int64]string
	quoted  map[int64][]byte // quoteJSON(ids[idx])
	ckpt    map[int64][]byte // compaction encrypted_content from output_item.done
	respID  string
	respLit []byte // quoteJSON(respID)
	edits   []edit
	fixed   []byte // the payload with edits applied
	line    []byte // the rewritten line
}

func newIDPinner() *idPinner {
	p := &idPinner{ids: map[int64]string{}, quoted: map[int64][]byte{}}
	p.lineFilter = lineFilter{want: pinnable, fix: p.fixLine}
	return p
}

var (
	outputIndexKey = []byte(`"output_index"`)
	responseKey    = []byte(`"response"`)
)

func pinnable(b []byte) bool {
	return bytes.Contains(b, outputIndexKey) || bytes.Contains(b, responseKey)
}

// lineFilter passes an SSE stream through by complete lines, handing to fix
// only the lines want accepts; chunks with no such line are copied whole.
type lineFilter struct {
	want    func([]byte) bool
	fix     func(line []byte) []byte
	partial []byte
	out     []byte
}

func (p *lineFilter) feed(chunk []byte) []byte {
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
	if !p.want(complete) {
		p.out = append(p.out, complete...)
	} else {
		for len(complete) > 0 {
			i := bytes.IndexByte(complete, '\n')
			line := complete[:i+1]
			complete = complete[i+1:]
			if bytes.HasPrefix(line, []byte("data:")) && p.want(line) {
				line = p.fix(line)
			}
			p.out = append(p.out, line...)
		}
	}
	p.partial = append(p.partial[:0], rest...)
	return p.out
}

func (p *lineFilter) flush(error) []byte {
	out := p.partial
	p.partial = nil
	return out
}

// spliceLine puts a rewritten JSON payload back into its SSE line, building
// it in dst (reused from its start). js is line[start:start+len(js)].
func spliceLine(dst, line, js, fixed []byte, start int) []byte {
	dst = append(dst[:0], line[:start]...)
	dst = append(dst, fixed...)
	return append(dst, line[start+len(js):]...)
}

func (p *idPinner) fixLine(line []byte) []byte {
	js := bytes.TrimSpace(line[5:])
	start := bytes.Index(line, js)
	if start < 0 {
		return line
	}
	var m [5]member
	if !scanTop(js, m[:], "type", "output_index", "item_id", "item", "response") {
		return line
	}
	p.edits = p.edits[:0]
	if resp := m[4].value; isObject(js, resp) {
		p.pinResponse(js, resp)
	}
	if idx, ok := intValue(js, m[1].value); ok {
		added := strEquals(js, m[0].value, "response.output_item.added")
		done := !added && strEquals(js, m[0].value, "response.output_item.done")
		switch {
		case added || done:
			if isObject(js, m[3].value) {
				p.pinItem(js, m[3].value, idx, done)
			}
		case m[2].found():
			if want, known := p.ids[idx]; known && isString(js, m[2].value) && !strEquals(js, m[2].value, want) {
				p.edits = append(p.edits, edit{span: m[2].value, rep: p.quoted[idx]})
			}
		}
	}
	if len(p.edits) == 0 {
		return line
	}
	p.fixed = applyEdits(js, p.edits, p.fixed)
	p.line = spliceLine(p.line, line, js, p.fixed, start)
	return p.line
}

// pinResponse keeps the first response id and pins the snapshot's output items.
func (p *idPinner) pinResponse(js []byte, resp span) {
	if id := field(js, resp, "id"); isString(js, id) {
		switch {
		case p.respID == "":
			p.respID = strValue(js, id)
			p.respLit = quoteJSON(p.respID)
		case !strEquals(js, id, p.respID):
			p.edits = append(p.edits, edit{span: id, rep: p.respLit})
		}
	}
	var i int64
	forEachElem(js, field(js, resp, "output"), func(el span) bool {
		if isObject(js, el) {
			p.pinItem(js, el, i, false)
		}
		i++
		return true
	})
}

// pinItem gives the item at output_index idx its pinned id, recording one on
// first sight, and keeps a compaction item's first completed ciphertext.
func (p *idPinner) pinItem(js []byte, item span, idx int64, done bool) {
	id := field(js, item, "id")
	want, known := p.ids[idx]
	if !known {
		if want = strValue(js, id); want == "" {
			want = "oi_" + strconv.FormatInt(idx, 10) + "_" + strings.ReplaceAll(newUUID(), "-", "")[:16]
		}
		p.ids[idx] = want
		p.quoted[idx] = quoteJSON(want)
	}
	lit := p.quoted[idx]
	switch {
	case id.ok():
		if !strEquals(js, id, want) {
			p.edits = append(p.edits, edit{span: id, rep: lit})
		}
	default:
		rep := append([]byte(`"id":`), lit...)
		if j := skipWS(js, item.start+1); j < item.end && js[j] != '}' {
			rep = append(rep, ',')
		}
		p.edits = append(p.edits, edit{span: span{item.start + 1, item.start + 1}, rep: rep})
	}
	if !strEquals(js, field(js, item, "type"), "compaction") {
		return
	}
	enc := field(js, item, "encrypted_content")
	if !isString(js, enc) {
		return
	}
	if kept, ok := p.ckpt[idx]; ok {
		if !bytes.Equal(js[enc.start:enc.end], kept) {
			p.edits = append(p.edits, edit{span: enc, rep: kept})
		}
	} else if done {
		if p.ckpt == nil {
			p.ckpt = map[int64][]byte{}
		}
		p.ckpt[idx] = bytes.Clone(js[enc.start:enc.end])
	}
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
