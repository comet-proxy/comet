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
	status    int       // response status whose header waits for the first write; 0 once sent (mu)
	broken    bool      // a write to the client failed (mu)
	lastData  atomic.Int64
	idle      atomic.Bool
	tail      tailWindow
	written   int64
	ping      []byte   // keepalive bytes; nil = ": ping\n\n"
	end       endWatch // passthrough SSE: watches for the protocol's last event (relay's goroutine)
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
	if st.status != 0 {
		st.w.WriteHeader(st.status)
		st.status = 0
	}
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
	if err != nil {
		st.broken = true
	}
	return err
}

// headerLocked sends the held response header on its own: a keepalive is due
// and upstream has sent nothing yet.
func (st *streamState) headerLocked() {
	st.w.WriteHeader(st.status)
	st.status = 0
	_ = st.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if st.rc.Flush() != nil {
		st.broken = true
	}
	st.lastWrite = time.Now()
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
//
// A response header held back (st.status) goes out with the first write, or
// on its own when a keepalive would be due. With st.end on, relay follows
// what it writes for the protocol's last event; what to do when that never
// came is the caller's (serveSuccess, endStream).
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
					case st.status != 0:
						// the header waited for upstream's first bytes as long
						// as it may: it goes now, in place of the keepalive
						st.headerLocked()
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
				if st.end.on {
					st.end.scan(chunk)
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
					// the stream's last bytes (gemStream: the closing chunk
					// or an error), unless a web search round follows
					if st.writeChunk(rest, sse, ender == nil || ender.ended()) == nil && st.end.on {
						st.end.scan(rest)
					}
				}
			}
			return err
		}
	}
}

var errIdle = errors.New("upstream stream idle timeout")

// errUnfinished: upstream ended a passthrough stream cleanly, but before the
// protocol's last event.
var errUnfinished = errors.New("upstream stream ended unexpectedly")

var pingComment = []byte(": ping\n\n")

// streamEnds lists, per entry protocol, the event types that end a stream:
// as the name on an event: line, and as the "type" a data: value starts
// with. Upstream's own error event ends one too: the client has its failure
// already. Chat has no types: its end is data: [DONE] (openai-python too
// takes any data starting with [DONE] as the end), or upstream's
// data: {"error":...}.
var streamEnds = [...][]string{
	epChat:      nil,
	epResponses: {"response.completed", "response.failed", "response.incomplete", "error"},
	epMessages:  {"message_stop", "error"},
}

// endWatch follows a passthrough SSE stream (chat, Responses, messages) as
// it is written to the client, for the event that ends it in its protocol.
// It reads only the first bytes of each complete line (event: names, the
// start of data: values), never a chunk's JSON, and of a line that spans
// reads it keeps only those bytes: no allocation, a few comparisons per
// line. An event counts once its blank line is out; after that the watch
// stops reading.
type endWatch struct {
	ep   endpoint
	on   bool
	seen bool // the stream's last event went out whole
	term bool // the event being written is the last one
	data bool // the event being written has a data line
	n    int  // bytes of the line being written, capped at len(head)+1
	head [40]byte
}

func (e *endWatch) scan(p []byte) {
	for len(p) > 0 && !e.seen {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			e.keep(p)
			return
		}
		if e.n == 0 {
			e.line(p[:i])
		} else {
			e.keep(p[:i])
			e.line(e.head[:min(e.n, len(e.head))])
		}
		e.n = 0
		p = p[i+1:]
		if len(p) > 0 && p[0] == '\n' { // the blank line ending the event: no search for it
			e.line(p[:0])
			p = p[1:]
		}
	}
}

// keep holds the start of a line the next read ends.
func (e *endWatch) keep(p []byte) {
	if e.n < len(e.head) {
		copy(e.head[e.n:], p)
	}
	e.n = min(e.n+len(p), len(e.head)+1)
}

// line reads one complete line, l its first bytes when it is long. A long
// line is never an exact match: its head is longer than every name.
func (e *endWatch) line(l []byte) {
	if len(l) > 0 && l[len(l)-1] == '\r' {
		l = l[:len(l)-1]
	}
	if len(l) == 0 { // a blank line dispatches the event
		e.seen = e.term
		e.term, e.data = false, false
		return
	}
	if v, ok := sseField(l, "data"); ok {
		e.data = true
		e.term = e.term || e.endData(v)
	} else if v, ok := sseField(l, "event"); ok {
		e.term = e.term || e.endName(v)
	}
}

// endData: a data: value that starts the stream's last event.
func (e *endWatch) endData(v []byte) bool {
	if e.ep == epChat {
		return hasPrefix(v, "[DONE]") || hasPrefix(v, `{"error"`)
	}
	const typ = `{"type":"`
	if !hasPrefix(v, typ) {
		return false
	}
	v = v[len(typ):]
	for _, name := range streamEnds[e.ep] {
		// the closing quote first: it rules out nearly every other type
		if len(v) > len(name) && v[len(name)] == '"' && string(v[:len(name)]) == name {
			return true
		}
	}
	return false
}

// endName: a type that ends the stream.
func (e *endWatch) endName(t []byte) bool {
	for _, name := range streamEnds[e.ep] {
		if string(t) == name {
			return true
		}
	}
	return false
}

func hasPrefix(b []byte, s string) bool { return len(b) >= len(s) && string(b[:len(s)]) == s }

// sseField returns the value of the line "name: value" (the space optional).
func sseField(l []byte, name string) ([]byte, bool) {
	if len(l) <= len(name) || l[len(name)] != ':' || string(l[:len(name)]) != name {
		return nil, false
	}
	v := l[len(name)+1:]
	if len(v) > 0 && v[0] == ' ' {
		v = v[1:]
	}
	return v, true
}

// complete reports whether the stream ended with its protocol's last event.
// Besides what scan saw, two ends count: that event whole but for its blank
// line; and, read once from the tail window as readTail does, a last event
// whose "type" comes at the end of its data (Copilot writes JSON keys in
// alphabetical order, data: lines may come without event: lines) or, on
// chat, a finish_reason that is not null.
func (e *endWatch) complete(tail []byte) bool {
	if e.seen || (e.term && e.data && e.n == 0) {
		return true
	}
	if e.ep == epChat {
		return lastStrAfter(tail, "finish_reason") != ""
	}
	return e.endName([]byte(lastStrAfter(tail, "type")))
}

// sep is what must come before an event comet adds after the stream was cut,
// so that the client reads it as an event of its own: nothing at an event
// boundary; after whole data lines, the blank line that ends their event;
// after a cut data line, the end of that event (broken, but the error event
// after it parses); after field lines only (event:, id:), at most the end of
// the line, so the error's own event: line names the event.
func (e *endWatch) sep() string {
	if e.n == 0 { // the last line is whole (or blank: a boundary)
		if e.data {
			return "\n"
		}
		return ""
	}
	if _, ok := sseField(e.head[:min(e.n, len(e.head))], "data"); ok || e.data {
		return "\n\n"
	}
	return "\n"
}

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
