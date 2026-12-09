package main

// A passthrough stream (chat, Responses, messages) that upstream ends before
// its protocol's last event (EOF, a read error, the idle timeout, nothing at
// all) ends with that protocol's error event, or with an HTTP error while
// nothing has been sent; a stream that ended properly is passed on byte for
// byte (serveSuccess, endStream, endWatch). Cuts are counted and logged.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// endAPI is one entry protocol with a few events of a stream in it.
type endAPI struct {
	name, path, body string
	deltas           []string // complete events
	midData          string   // an event cut in its data line
	afterLine        string   // an event cut after a whole line
	afterSep         string   // what goes before the error event after afterLine
}

var endAPIs = []endAPI{
	{"chat", "/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`,
		[]string{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"}}]}\n\n", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"}}]}\n\n"},
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"wor",
		// a data line whole, its blank line missing: the event is ended as it is
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ld\"}}]}\n", "\n"},
	{"messages", "/v1/messages", `{"model":"claude-sonnet-4.5","stream":true,"max_tokens":5,"messages":[]}`,
		[]string{"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\n", "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hel\"}}\n\n"},
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"wor",
		// only the event: line: the error's own event: line names the event
		"event: content_block_delta\n", ""},
	{"responses", "/v1/responses", `{"model":"gpt-x","stream":true,"input":"hi"}`,
		[]string{"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n", "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m\",\"delta\":\"hel\"}\n\n"},
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m\",\"delta\":\"wor",
		"event: response.output_text.delta\n", ""},
}

var endHdr = map[string]string{"anthropic-version": "2023-06-01", "X-Request-Id": "req-end"}

var sseHeader = map[string]string{"Content-Type": "text/event-stream"}

// endMsg is what the error a stream cut for reason says.
func endMsg(reason string) string { return "upstream stream ended early (" + cutWords[reason] + ")" }

func endStatus(reason string) int {
	if reason == "idle" {
		return 504
	}
	return 502
}

// endErrEvent is the error event comet ends a cut stream with; respID is the
// response id of a Responses stream.
func endErrEvent(api, reason, respID string) string {
	q, _ := json.Marshal(endMsg(reason))
	code := strconv.Itoa(endStatus(reason))
	switch api {
	case "messages":
		return "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":" + string(q) + "}}\n\n"
	case "responses":
		return "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"" + respID + "\",\"object\":\"response\",\"status\":\"failed\",\"output\":[],\"error\":{\"code\":\"" + code + "\",\"message\":" + string(q) + "}}}\n\n"
	}
	return "data: {\"error\":{\"message\":" + string(q) + ",\"type\":\"api_error\",\"code\":\"" + code + "\"}}\n\n"
}

// endErrBody is the HTTP error body comet answers with when nothing was sent.
func endErrBody(api, reason string) string {
	q, _ := json.Marshal(endMsg(reason))
	if api == "messages" {
		return `{"type":"error","error":{"type":"api_error","message":` + string(q) + `}}`
	}
	return `{"error":{"message":` + string(q) + `,"type":"api_error","code":"` + strconv.Itoa(endStatus(reason)) + `"}}`
}

type endMode struct {
	name   string
	mod    func(*Config)
	delay  time.Duration // upstream headers after
	prefix string        // what the client gets before upstream's bytes
	held   bool          // the header waits for upstream's first bytes
}

// The harnesses of these modes shrink no images, so that newServer leaves
// the image tools' package state alone while tests run in parallel.
var endModes = []endMode{
	{"headers sent", func(c *Config) { c.Keepalive = 0; c.ImageShrink = false }, 0, "", false},
	// keepalive on: the header waits; long enough that no keepalive comes
	{"headers held", func(c *Config) { c.Keepalive = 10 * time.Second; c.ImageShrink = false }, 0, "", true},
	{"early commit", func(c *Config) { c.Keepalive = 0; c.EarlyCommit = 30 * time.Millisecond; c.ImageShrink = false }, 150 * time.Millisecond, ": ping\n\n", false},
}

func TestStreamEndCut(t *testing.T) {
	type endCase struct {
		name        string
		chunks      func(a endAPI) []string
		abort, hang bool
		reason      string
		// the last chunk is a cut data line: on chat and Responses it is
		// still in the line filter at the end and dropped (the error event
		// then parses); messages has none, the half line is out already
		cutLine bool
		sep     func(a endAPI) string
	}
	none := func(endAPI) []string { return nil }
	comments := func(endAPI) []string { return []string{": keepalive\n\n", ": keepalive\n\n"} }
	deltas := func(a endAPI) []string { return a.deltas }
	mid := func(a endAPI) []string { return append(a.deltas[:len(a.deltas):len(a.deltas)], a.midData) }
	after := func(a endAPI) []string { return append(a.deltas[:len(a.deltas):len(a.deltas)], a.afterLine) }
	cases := []endCase{
		{"closed at once", none, false, false, "no_events", false, nil},
		{"silent until the idle timeout", none, false, true, "idle", false, nil},
		{"comments only", comments, false, false, "no_events", false, nil},
		{"deltas then EOF", deltas, false, false, "eof", false, nil},
		{"deltas then reset", deltas, true, false, "reset", false, nil},
		{"deltas then the idle timeout", deltas, false, true, "idle", false, nil},
		{"cut in a data line", mid, false, false, "eof", true, nil},
		{"cut in a data line, reset", mid, true, false, "reset", true, nil},
		{"cut after a line", after, false, false, "eof", false, func(a endAPI) string { return a.afterSep }},
	}
	for _, m := range endModes {
		t.Run(m.name, func(t *testing.T) {
			// parallel per mode: these harnesses do not read the log
			t.Parallel()
			for _, a := range endAPIs {
				for _, c := range cases {
					h := newHarness(t, []string{"gho_aaa"}, func(cf *Config) {
						cf.IdleTimeout = 250 * time.Millisecond
						m.mod(cf)
					})
					chunks := c.chunks(a)
					rep := reply{status: 200, header: sseHeader, chunks: chunks, abort: c.abort, delay: m.delay}
					if len(chunks) == 0 {
						rep.chunks = []string{""} // headers, then no byte
					}
					if c.hang {
						rep.hold = make(chan struct{})
					}
					h.f.push("gho_aaa", rep)
					resp, body, _ := streamReq(t, h, a.path, a.body, endHdr)
					if got := h.s.stats.streamCuts.snapshot(); len(got) != 1 || got[a.name+" "+c.reason] != 1 {
						t.Fatalf("%s %s: stream_cuts %v, want %s %s", a.name, c.name, got, a.name, c.reason)
					}
					if m.held && len(chunks) == 0 {
						if want := endErrBody(a.name, c.reason); resp.StatusCode != endStatus(c.reason) || body != want || resp.Header.Get("Content-Type") != "application/json" {
							t.Fatalf("%s %s: %d %q %q, want %d %q", a.name, c.name, resp.StatusCode, resp.Header.Get("Content-Type"), body, endStatus(c.reason), want)
						}
						continue
					}
					written, sep := chunks, ""
					if c.cutLine {
						if a.name == "messages" {
							sep = "\n\n"
						} else {
							// whole lines (Responses: the event: line) went out
							last := chunks[len(chunks)-1]
							written = append(chunks[:len(chunks)-1:len(chunks)-1], last[:strings.LastIndexByte(last, '\n')+1])
						}
					}
					if c.sep != nil {
						sep = c.sep(a)
					}
					out := strings.Join(written, "")
					respID := "resp_req-end" // no response id went out
					if strings.Contains(out, `"resp_1"`) {
						respID = "resp_1"
					}
					want := m.prefix + out + sep + endErrEvent(a.name, c.reason, respID)
					if resp.StatusCode != 200 || body != want {
						t.Fatalf("%s %s: %d\n got %q\nwant %q", a.name, c.name, resp.StatusCode, body, want)
					}
				}
			}
		})
	}
}

// The response.failed comet adds carries the response id the stream's own
// events had, as the pinner keeps it (Copilot changes it from event to
// event); without the pinner, none is known and the request id makes one.
func TestStreamEndResponseID(t *testing.T) {
	t.Parallel()
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_A\",\"output\":[]}}\n\n"
	later := "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_B\",\"output\":[]}}\n\n"
	for _, pin := range []bool{true, false} {
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.PinItemIDs = pin; c.ImageShrink = false })
		h.f.push("gho_aaa", reply{status: 200, header: sseHeader, chunks: []string{created, later}})
		_, body, _ := streamReq(t, h, "/v1/responses", `{"model":"gpt-x","stream":true,"input":"hi"}`, endHdr)
		want := "resp_req-end"
		if pin {
			want = "resp_A"
		}
		if !strings.HasSuffix(body, endErrEvent("responses", "eof", want)) {
			t.Fatalf("pin %v: %q, want the error under %s", pin, body, want)
		}
	}
}

// A stream that ended with its protocol's last event, in any of the forms
// upstream may send it, reaches the client byte for byte: nothing is added,
// nothing counted as cut.
func TestStreamEndCompleteUntouched(t *testing.T) {
	big := strings.Repeat("x", 40<<10) // longer than a read: the line spans several
	chatDelta := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"
	chatFinish := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	chatUsage := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n"
	msgStart := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\n"
	msgDelta := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	msgStop := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	respCreated := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"
	respCreatedLast := "data: {\"response\":{\"id\":\"resp_1\",\"output\":[]},\"sequence_number\":1,\"type\":\"response.created\"}\n\n"
	snapshot := `{"id":"resp_1","output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"` + big + `"}]}]}`
	cases := []struct {
		api, name string
		chunks    []string
	}{
		{"chat", "[DONE]", []string{chatDelta, chatFinish, chatUsage + "data: [DONE]\n\n"}},
		{"chat", "finish_reason, no [DONE]", []string{chatDelta, chatFinish, chatUsage}},
		{"chat", "data:[DONE] without the space", []string{chatDelta, "data:[DONE]\n\n"}},
		{"chat", "[DONE] without its blank line", []string{chatDelta, "data: [DONE]\n"}},
		// the line filter holds the last line; it ends the stream, so it goes out
		{"chat", "[DONE] without its newline", []string{chatDelta, chatFinish, "data: [DONE]"}},
		{"chat", "upstream's error event", []string{chatDelta, "data: {\"error\":{\"message\":\"boom\"}}\n\n"}},
		{"chat", "upstream's error event, spaced", []string{chatDelta, "data: {\"error\": {\"message\": \"boom\"}}\n\n"}},
		{"chat", "upstream's error event, named", []string{chatDelta, "event: error\ndata: {\"message\":\"boom\"}\n\n"}},
		{"chat", "upstream's error event, Anthropic's shape", []string{chatDelta, "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"}},
		{"messages", "message_stop", []string{msgStart, msgDelta, msgStop}},
		{"messages", "message_stop split across reads", []string{msgStart, msgDelta + "event: message_st", "op\ndata: {\"type\":\"messa", "ge_stop\"}\n", "\n"}},
		{"messages", "data lines only", []string{"data: {\"type\":\"message_start\"}\n\n", "data: {\"type\":\"message_stop\"}\n\n"}},
		{"messages", "type last, data lines only", []string{"data: {\"type\":\"message_start\"}\n\n", "data: {\"amazon-bedrock-invocationMetrics\":{\"inputTokenCount\":3},\"type\":\"message_stop\"}\n\n"}},
		{"messages", "type mid-object, data lines only", []string{"data: {\"type\":\"message_start\"}\n\n", "data: {\"index\":0,\"type\":\"message_stop\",\"usage\":{\"type\":\"x\"}}\n\n"}},
		{"messages", "message_stop without its blank line", []string{msgStart, msgDelta, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n"}},
		{"messages", "upstream's error event", []string{msgStart, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"}},
		{"messages", "upstream's error event, data only, spaced", []string{msgStart, "data: {\"type\": \"error\", \"error\": {\"type\": \"overloaded_error\", \"message\": \"Overloaded\"}}\n\n"}},
		{"responses", "completed, a long snapshot", []string{respCreated, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":" + snapshot + "}\n\n"}},
		{"responses", "completed, type last, data lines only", []string{respCreatedLast, "data: {\"response\":" + snapshot + ",\"sequence_number\":2,\"type\":\"response.completed\"}\n\n"}},
		{"responses", "completed, type last, no final newline", []string{respCreatedLast, "data: {\"response\":{\"id\":\"resp_1\",\"output\":[]},\"sequence_number\":2,\"type\":\"response.completed\"}"}},
		{"responses", "completed, data lines only, spaced", []string{"data: {\"type\": \"response.created\", \"response\": {\"id\": \"resp_1\", \"output\": []}}\n\n", "data: {\"type\": \"response.completed\", \"response\": {\"id\": \"resp_1\", \"output\": []}}\n\n"}},
		{"responses", "incomplete", []string{respCreated, "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"}},
		{"responses", "failed", []string{respCreated, "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"}},
		{"responses", "upstream's error event", []string{respCreated, "event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"boom\",\"sequence_number\":2}\n\n"}},
		{"responses", "upstream's error event, error not first", []string{respCreated, "data: {\"code\":\"server_error\",\"error\":{\"message\":\"boom\"}}\n\n"}},
	}
	apis := map[string]endAPI{}
	for _, a := range endAPIs {
		apis[a.name] = a
	}
	for _, m := range endModes[:2] {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel() // these harnesses do not read the log
			for _, c := range cases {
				h := newHarness(t, []string{"gho_aaa"}, m.mod)
				h.f.push("gho_aaa", reply{status: 200, header: sseHeader, chunks: c.chunks})
				a := apis[c.api]
				resp, body, _ := streamReq(t, h, a.path, a.body, endHdr)
				if want := strings.Join(c.chunks, ""); resp.StatusCode != 200 || body != want {
					t.Fatalf("%s %s: %d, %d bytes, want %d; ends %q", c.api, c.name, resp.StatusCode, len(body), len(want), body[max(0, len(body)-300):])
				}
				if got := h.s.stats.streamCuts.snapshot(); len(got) != 0 {
					t.Fatalf("%s %s: counted as cut: %v", c.api, c.name, got)
				}
			}
		})
	}
}

// A held header reaches the client on its own when a keepalive would be due,
// counted from the request and no later than early commit would have sent it,
// before upstream's first event, and with no keepalive in its place.
func TestHeldHeaderTiming(t *testing.T) {
	whole := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	cases := []struct {
		name               string
		ka, ec, delay, gap time.Duration // upstream: headers after delay, its first event gap later
		min, max           time.Duration // when the header must reach the client
		body               bool          // read the body: upstream's bytes alone, no keepalive before them
	}{
		// the event at 3 s, the next keepalive would be due at 4 s
		{"alone at the keepalive", 2 * time.Second, 0, 0, 3 * time.Second, time.Second, 2600 * time.Millisecond, true},
		// upstream's headers after 1.5 s: the header goes at 2 s, not 3.5 s
		{"counted from the request", 2 * time.Second, 0, 1500 * time.Millisecond, 3 * time.Second, 1400 * time.Millisecond, 2750 * time.Millisecond, false},
		// early commit at 1 s comes before the keepalive at 3 s and the event at 2.5 s
		{"no later than early commit", 3 * time.Second, time.Second, 0, 2500 * time.Millisecond, 500 * time.Millisecond, 1750 * time.Millisecond, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel() // these harnesses do not read the log
			h := newHarness(t, []string{"gho_aaa"}, func(cf *Config) { cf.Keepalive, cf.EarlyCommit, cf.ImageShrink = c.ka, c.ec, false })
			h.f.push("gho_aaa", reply{status: 200, header: sseHeader, chunks: []string{"", whole}, delay: c.delay, gap: c.gap})
			req, _ := http.NewRequest("POST", h.srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"chat-m","stream":true,"messages":[]}`))
			req.Header.Set("Authorization", "Bearer gho_aaa")
			req.Header.Set("Content-Type", "application/json")
			start := time.Now()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if after := time.Since(start); resp.StatusCode != 200 || after < c.min || after > c.max {
				t.Fatalf("status %d, header after %v, want %v to %v", resp.StatusCode, after, c.min, c.max)
			}
			if c.body {
				if b, _ := io.ReadAll(resp.Body); string(b) != whole {
					t.Fatalf("body %q, want upstream's bytes alone", b)
				}
			}
		})
	}
}

// A client that leaves while the header is held is logged as 499, as one
// that left before upstream answered; one that leaves mid-stream as before.
// Neither stream is counted as cut, and nothing is added for them. Reads
// the log: serial.
func TestStreamEndClientGone(t *testing.T) {
	delta := endAPIs[0].deltas[0]
	for _, held := range []bool{true, false} {
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) {
			c.Keepalive = 0
			if held {
				c.Keepalive = 10 * time.Second
			}
		})
		id := "req-gone-" + strconv.FormatBool(held)
		rep := reply{status: 200, header: sseHeader, chunks: []string{""}, sent: make(chan struct{}), hold: make(chan struct{})}
		if !held {
			rep.chunks = []string{delta}
		}
		h.f.push("gho_aaa", rep)
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", h.srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"chat-m","stream":true,"messages":[]}`))
		req.Header.Set("Authorization", "Bearer gho_aaa")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Id", id)
		done := make(chan error, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				// the header came at once: read the first event, then leave
				_, err = io.ReadFull(resp.Body, make([]byte, len(delta)))
				cancel()
				resp.Body.Close()
			}
			done <- err
		}()
		if held {
			<-rep.sent
			time.Sleep(200 * time.Millisecond) // comet has upstream's header and holds its own
			cancel()
		}
		if err := <-done; held != errors.Is(err, context.Canceled) {
			t.Fatalf("held %v: client got %v", held, err)
		}
		var line string
		for end := time.Now().Add(5 * time.Second); line == "" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			for _, l := range strings.Split(h.logs.String(), "\n") {
				if strings.Contains(l, "id="+id+" ") {
					line = l
				}
			}
		}
		want := "status=200"
		if held {
			want = "status=499"
		}
		if !strings.Contains(line, want) || strings.Contains(line, "cut=") || !strings.Contains(line, "client canceled") {
			t.Fatalf("held %v: log %q, want %s, client canceled, no cut", held, line, want)
		}
		if got := h.s.stats.streamCuts.snapshot(); len(got) != 0 {
			t.Fatalf("held %v: counted as cut: %v", held, got)
		}
	}
}

// failWriter is a client that is gone: every write fails.
type failWriter struct {
	hdr          http.Header
	code, writes int
}

func (w *failWriter) Header() http.Header { return w.hdr }
func (w *failWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *failWriter) Write([]byte) (int, error) { w.writes++; return 0, errors.New("broken pipe") }

// endStream writes nothing to a client a write already failed on, nor to one
// that left (its read cancelled); one that left before the header is 499.
func TestEndStreamGoneClient(t *testing.T) {
	t.Parallel()
	s := &server{stats: newStats()}
	ri := &reqInfo{ep: epChat, requestID: "r"}

	w := &failWriter{hdr: http.Header{}}
	st := &streamState{w: w, rc: http.NewResponseController(w), end: endWatch{ep: epChat, on: true}}
	_ = st.write([]byte("data: {}\n\n"), true)
	le := logEntry{status: 200}
	s.endStream(w, st, ri, errUnfinished, "", &le)
	if w.writes != 1 || le.cut != "" || le.status != 200 || len(s.stats.streamCuts.snapshot()) != 0 {
		t.Fatalf("after a failed write: %d writes, cut %q, status %d, %v", w.writes, le.cut, le.status, s.stats.streamCuts.snapshot())
	}

	w = &failWriter{hdr: http.Header{}}
	st = &streamState{w: w, rc: http.NewResponseController(w), status: 200, end: endWatch{ep: epChat, on: true}}
	le = logEntry{status: 200}
	s.endStream(w, st, ri, context.Canceled, "", &le)
	if w.code != 0 || w.writes != 0 || le.cut != "" || le.status != 499 || len(s.stats.streamCuts.snapshot()) != 0 {
		t.Fatalf("gone while held: header %d, %d writes, cut %q, status %d", w.code, w.writes, le.cut, le.status)
	}
}

// A cut is named on the access line and counted in /stats and /metrics by
// entry protocol and reason. Reads the log: serial.
func TestStreamCutObservable(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	a := endAPIs[0]
	h.f.push("gho_aaa", reply{status: 200, header: sseHeader, chunks: a.deltas})
	streamReq(t, h, a.path, a.body, map[string]string{"X-Request-Id": "req-cut-seen"})
	var line string
	for end := time.Now().Add(5 * time.Second); line == "" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		for _, l := range strings.Split(h.logs.String(), "\n") {
			if strings.Contains(l, "id=req-cut-seen ") {
				line = l
			}
		}
	}
	if !strings.Contains(line, " status=200 ") || !strings.Contains(line, " cut=eof") {
		t.Fatalf("log %q", line)
	}
	resp, err := http.Get(h.srv.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cuts map[string]uint64 `json:"stream_cuts"`
	}
	err = json.NewDecoder(resp.Body).Decode(&doc)
	resp.Body.Close()
	if err != nil || len(doc.Cuts) != 1 || doc.Cuts["chat eof"] != 1 {
		t.Fatalf("/stats stream_cuts %v (%v)", doc.Cuts, err)
	}
	resp, err = http.Get(h.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "\ncomet_stream_cuts_total{endpoint=\"chat\",reason=\"eof\"} 1\n") {
		t.Fatalf("/metrics:\n%s", b)
	}
}
