package main

// A passthrough stream (chat, Responses, messages) that upstream ends before
// its protocol's last event (EOF, a read error, the idle timeout, nothing at
// all) ends with that protocol's error event, or with an HTTP error while
// nothing has been sent; a stream that ended properly is passed on byte for
// byte (serveSuccess, endStream, endWatch).

import (
	"encoding/json"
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

// endErrEvent is the error event comet ends a cut stream with.
func endErrEvent(api string, status int, msg string) string {
	q, _ := json.Marshal(msg)
	code := strconv.Itoa(status)
	switch api {
	case "messages":
		return "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":" + string(q) + "}}\n\n"
	case "responses":
		return "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_req-end\",\"object\":\"response\",\"status\":\"failed\",\"output\":[],\"error\":{\"code\":\"" + code + "\",\"message\":" + string(q) + "}}}\n\n"
	}
	return "data: {\"error\":{\"message\":" + string(q) + ",\"type\":\"api_error\",\"code\":\"" + code + "\"}}\n\n"
}

// endErrBody is the HTTP error body comet answers with when nothing was sent.
func endErrBody(api string, status int, msg string) string {
	q, _ := json.Marshal(msg)
	if api == "messages" {
		return `{"type":"error","error":{"type":"api_error","message":` + string(q) + `}}`
	}
	return `{"error":{"message":` + string(q) + `,"type":"api_error","code":"` + strconv.Itoa(status) + `"}}`
}

type endMode struct {
	name   string
	mod    func(*Config)
	delay  time.Duration // upstream headers after
	prefix string        // what the client gets before upstream's bytes
	held   bool          // the header waits for upstream's first bytes
}

var endModes = []endMode{
	{"headers sent", func(c *Config) { c.Keepalive = 0 }, 0, "", false},
	// keepalive on: the header waits; long enough that no keepalive comes
	{"headers held", func(c *Config) { c.Keepalive = 10 * time.Second }, 0, "", true},
	{"early commit", func(c *Config) { c.Keepalive = 0; c.EarlyCommit = 30 * time.Millisecond }, 150 * time.Millisecond, ": ping\n\n", false},
}

func TestStreamEndCut(t *testing.T) {
	const (
		ended = "upstream stream ended unexpectedly"
		idle  = "upstream stream idle timeout"
		reset = "upstream stream failed: unexpected EOF"
	)
	type endCase struct {
		name        string
		chunks      func(a endAPI) []string
		abort, hang bool
		status      int
		msg         string
		sep         func(a endAPI) string
	}
	none := func(endAPI) []string { return nil }
	deltas := func(a endAPI) []string { return a.deltas }
	cases := []endCase{
		{"closed at once", none, false, false, 502, ended, nil},
		{"silent until the idle timeout", none, false, true, 504, idle, nil},
		{"comments only", func(endAPI) []string { return []string{": keepalive\n\n", ": keepalive\n\n"} }, false, false, 502, ended, nil},
		{"deltas then EOF", deltas, false, false, 502, ended, nil},
		{"deltas then reset", deltas, true, false, 502, reset, nil},
		{"deltas then the idle timeout", deltas, false, true, 504, idle, nil},
		{"cut in a data line", func(a endAPI) []string { return append(a.deltas[:len(a.deltas):len(a.deltas)], a.midData) }, false, false, 502, ended,
			func(endAPI) string { return "\n\n" }},
		{"cut in a data line, reset", func(a endAPI) []string { return append(a.deltas[:len(a.deltas):len(a.deltas)], a.midData) }, true, false, 502, reset,
			func(endAPI) string { return "\n\n" }},
		{"cut after a line", func(a endAPI) []string { return append(a.deltas[:len(a.deltas):len(a.deltas)], a.afterLine) }, false, false, 502, ended,
			func(a endAPI) string { return a.afterSep }},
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
					rep := reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: chunks, abort: c.abort, delay: m.delay}
					if len(chunks) == 0 {
						rep.chunks = []string{""} // headers, then no byte
					}
					if c.hang {
						rep.hold = make(chan struct{})
					}
					h.f.push("gho_aaa", rep)
					resp, body, _ := streamReq(t, h, a.path, a.body, endHdr)
					if m.held && len(chunks) == 0 {
						if want := endErrBody(a.name, c.status, c.msg); resp.StatusCode != c.status || body != want || resp.Header.Get("Content-Type") != "application/json" {
							t.Fatalf("%s %s: %d %q %q, want %d %q", a.name, c.name, resp.StatusCode, resp.Header.Get("Content-Type"), body, c.status, want)
						}
						continue
					}
					sep := ""
					if c.sep != nil {
						sep = c.sep(a)
					}
					want := m.prefix + strings.Join(chunks, "") + sep + endErrEvent(a.name, c.status, c.msg)
					if resp.StatusCode != 200 || body != want {
						t.Fatalf("%s %s: %d\n got %q\nwant %q", a.name, c.name, resp.StatusCode, body, want)
					}
				}
			}
		})
	}
}

// A stream that ended with its protocol's last event, in any of the forms
// upstream may send it, reaches the client byte for byte: nothing is added.
func TestStreamEndCompleteUntouched(t *testing.T) {
	big := strings.Repeat("x", 40<<10) // longer than a read: the line spans several
	chatDelta := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"
	chatFinish := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	chatUsage := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n"
	msgStart := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\n"
	msgDelta := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	msgStop := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	respCreated := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"
	snapshot := `{"id":"resp_1","output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"` + big + `"}]}]}`
	cases := []struct {
		api, name string
		chunks    []string
	}{
		{"chat", "[DONE]", []string{chatDelta, chatFinish, chatUsage + "data: [DONE]\n\n"}},
		{"chat", "finish_reason, no [DONE]", []string{chatDelta, chatFinish, chatUsage}},
		{"chat", "data:[DONE] without the space", []string{chatDelta, "data:[DONE]\n\n"}},
		{"chat", "[DONE] without its blank line", []string{chatDelta, "data: [DONE]\n"}},
		{"chat", "upstream's error event", []string{chatDelta, "data: {\"error\":{\"message\":\"boom\"}}\n\n"}},
		{"messages", "message_stop", []string{msgStart, msgDelta, msgStop}},
		{"messages", "message_stop split across reads", []string{msgStart, msgDelta + "event: message_st", "op\ndata: {\"type\":\"messa", "ge_stop\"}\n", "\n"}},
		{"messages", "data lines only", []string{"data: {\"type\":\"message_start\"}\n\n", "data: {\"type\":\"message_stop\"}\n\n"}},
		{"messages", "type last, data lines only", []string{"data: {\"type\":\"message_start\"}\n\n", "data: {\"amazon-bedrock-invocationMetrics\":{\"inputTokenCount\":3},\"type\":\"message_stop\"}\n\n"}},
		{"messages", "message_stop without its blank line", []string{msgStart, msgDelta, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n"}},
		{"messages", "upstream's error event", []string{msgStart, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"}},
		{"responses", "completed, a long snapshot", []string{respCreated, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":" + snapshot + "}\n\n"}},
		{"responses", "completed, type last, data lines only", []string{"data: {\"response\":{\"id\":\"resp_1\",\"output\":[]},\"sequence_number\":1,\"type\":\"response.created\"}\n\n",
			"data: {\"response\":" + snapshot + ",\"sequence_number\":2,\"type\":\"response.completed\"}\n\n"}},
		{"responses", "incomplete", []string{respCreated, "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"}},
		{"responses", "failed", []string{respCreated, "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n"}},
		{"responses", "upstream's error event", []string{respCreated, "event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"boom\",\"sequence_number\":2}\n\n"}},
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
				h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: c.chunks})
				a := apis[c.api]
				resp, body, _ := streamReq(t, h, a.path, a.body, endHdr)
				if want := strings.Join(c.chunks, ""); resp.StatusCode != 200 || body != want {
					t.Fatalf("%s %s: %d, %d bytes, want %d; ends %q", c.api, c.name, resp.StatusCode, len(body), len(want), body[max(0, len(body)-300):])
				}
			}
		})
	}
}

// A held header goes out on its own when a keepalive would be due, counted
// from the request: the client does not wait for upstream's first event.
func TestHeldHeaderGoesOutAtKeepalive(t *testing.T) {
	const ka = 150 * time.Millisecond
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.Keepalive = ka })
	whole := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	// upstream's headers at once, its first event 1.5 s later
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{"", whole}, gap: 1500 * time.Millisecond})
	resp, body, hdrAfter := streamReq(t, h, "/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if resp.StatusCode != 200 || hdrAfter > time.Second {
		t.Fatalf("status %d, headers after %v (keepalive %v, first event after 1.5s)", resp.StatusCode, hdrAfter, ka)
	}
	if !strings.HasSuffix(body, whole) || strings.Trim(strings.TrimSuffix(body, whole), ": ping\n") != "" {
		t.Fatalf("body %q", body)
	}
}
