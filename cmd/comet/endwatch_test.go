package main

import (
	"math/rand"
	"strings"
	"testing"
)

// endCases: a stream as written to the client, whether it ended with its
// protocol's last event, and what goes before an error event added after it.
var endCases = []struct {
	ep       endpoint
	stream   string
	complete bool
	sep      string
}{
	{epChat, "", false, ""},
	{epChat, ": keepalive\n\n", false, ""},
	{epChat, "data: {\"a\":1}\n\ndata: [DONE]\n\n", true, ""},
	{epChat, "data: {\"a\":1}\r\n\r\ndata: [DONE]\r\n\r\n", true, ""},
	{epChat, "data:[DONE]\n\n", true, ""},
	{epChat, "data: [DONE]\n", true, ""}, // its blank line missing
	{epChat, "data: [DONE]", false, "\n\n"},
	{epChat, "data: {\"error\":{\"message\":\"x\"}}\n\n", true, ""},
	{epChat, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: {\"usage\":{}}\n\n", true, ""},
	{epChat, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}]}\n\n", false, ""},
	{epChat, "data: {\"choices\":[{\"delta\":{\"content\":\"\\\"finish_reason\\\":\\\"stop\\\"\"}}]}\n\n", false, ""},
	{epChat, "data: {\"a\":1}\n", false, "\n"},
	{epChat, "data: {\"a\":", false, "\n\n"},
	{epChat, "data: {\"a\":1}\n\n: ping\n\n", false, ""},
	{epChat, "data: [DONE]x\n\n", true, ""}, // as openai-python: any data starting with [DONE]
	{epChat, "event: x\ndata: " + strings.Repeat("y", 100) + "[DONE]\n\n", false, ""},
	// upstream's error in the common shapes, spaced or not; a null error is none
	{epChat, "data: {\"error\": {\"message\": \"x\"}}\n\n", true, ""},
	{epChat, "data: {\"error\" :{\"message\":\"x\"}}\n\n", true, ""},
	{epChat, "data: {\"error\": {\"message\": \"" + strings.Repeat("z", 5000) + "\"}}\n\n", true, ""},
	{epChat, "data: {\"error\":null,\"choices\":[]}\n\n", false, ""},
	{epChat, "data: {\"errors\":{}}\n\n", false, ""},
	{epChat, "event: error\ndata: {\"message\":\"x\"}\n\n", true, ""},
	{epChat, "data: {\"type\":\"error\",\"error\":{}}\n\n", true, ""},
	{epChat, "data: {\"code\":500,\"error\":{\"message\":\"x\"}}\n\n", true, ""}, // not first: the last data line, read whole

	{epMessages, "event: message_start\ndata: {\"type\":\"message_start\"}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", true, ""},
	{epMessages, "event: message_stop\ndata: {}\n\n", true, ""},
	{epMessages, "event:message_stop\ndata: {}\n\n", true, ""},
	{epMessages, "data: {\"type\":\"message_stop\"}\n\n", true, ""},
	{epMessages, "data: {\"x\":1,\"type\":\"message_stop\"}\n\n", true, ""}, // type last: the tail
	{epMessages, "event: message_stop\n", false, ""},                        // no data yet
	{epMessages, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n", true, ""},
	{epMessages, "event: message_stopped\ndata: {}\n\n", false, ""},
	{epMessages, "event: error\ndata: {\"type\":\"error\"}\n\n", true, ""},
	{epMessages, "event: content_block_delta\n", false, ""},
	{epMessages, "event: content_block_delta\ndata: {\"a\":1}\n", false, "\n"},
	{epMessages, "event: content_block_delta\ndata: {\"a\"", false, "\n\n"},
	{epMessages, "event: content_bl", false, "\n"},
	{epMessages, "event: content_block_delta\nda", false, "\n"},
	{epMessages, "event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"},\"type\":\"message_delta\"}\n\n", false, ""},
	{epMessages, "event: " + strings.Repeat("m", 50) + "message_stop\ndata: {}\n\n", false, ""},
	{epMessages, "data: {\"type\": \"message_stop\"}\n\n", true, ""},
	{epMessages, "data: {\"type\" : \"message_stop\"}\n\n", true, ""},
	{epMessages, "data: {\"type\": \"message_delta\"}\n\n", false, ""},
	// type mid-object, a nested type after it: the last data line, read whole
	{epMessages, "data: {\"index\":0,\"type\":\"message_stop\",\"usage\":{\"type\":\"x\"}}\n\n", true, ""},
	{epMessages, "data: {\"index\":0,\"type\":\"content_block_stop\",\"usage\":{\"type\":\"x\"}}\n\n", false, ""},
	{epMessages, "data: {\"index\":0,\"type\":\"message_stop\",\"usage\":{\"type\":\"x\"}}\n\ndata: {\"index\":1}\n\n", false, ""},

	{epResponses, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"text\":\"" + strings.Repeat("z", 5000) + "\"}]}}\n\n", true, ""},
	{epResponses, "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"text\":\"" + strings.Repeat("z", 5000) + "\"}]}}\n\n", true, ""},
	{epResponses, "data: {\"response\":{\"output\":[{\"type\":\"message\",\"text\":\"" + strings.Repeat("z", 5000) + "\"}]},\"type\":\"response.completed\"}\n\n", true, ""},
	{epResponses, "event: response.completed\ndata: {\"response\":{\"output\":[{\"type\":\"message\",\"text\":\"" + strings.Repeat("z", 5000), false, "\n\n"},
	{epResponses, "event: response.incomplete\ndata: {}\n\n", true, ""},
	{epResponses, "event: response.failed\ndata: {}\n\n", true, ""},
	{epResponses, "event: error\ndata: {}\n\n", true, ""},
	{epResponses, "data: {\"type\":\"error\",\"code\":\"x\"}\n\n", true, ""},
	{epResponses, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"response.completed\"}\n\n", false, ""},
	{epResponses, "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\"}\n\n", false, ""},
	{epResponses, "data: {\"type\": \"response.completed\", \"response\": {}}\n\n", true, ""},
	{epResponses, "data: {\"type\":  \"response.incomplete\", \"response\": {}}\n\n", true, ""},
	// spaced and longer than the window: only the line's start shows the end
	{epResponses, "data: {\"type\": \"response.completed\", \"response\": {\"output\": [{\"type\": \"message\", \"text\": \"" + strings.Repeat("z", 5000) + "\"}]}}\n\n", true, ""},
	{epResponses, "data: {\"type\": \"response.output_text.delta\", \"delta\": \"x\"}\n\n", false, ""},
	// a nested error that is null is no error; a top-level one ends the stream
	{epResponses, "data: {\"response\":{\"error\":null,\"id\":\"r\"},\"sequence_number\":0,\"type\":\"response.created\"}\n\n", false, ""},
	{epResponses, "data: {\"code\":\"server_error\",\"error\":{\"message\":\"x\"},\"sequence_number\":3}\n\n", true, ""},
}

func watch(ep endpoint, chunks ...[]byte) *endWatch {
	e := &endWatch{ep: ep, on: true}
	for _, c := range chunks {
		e.scan(c)
	}
	return e
}

func TestEndWatchCases(t *testing.T) {
	t.Parallel()
	for i, c := range endCases {
		b := []byte(c.stream)
		e := watch(c.ep, b)
		tail := b[max(0, len(b)-2048):]
		if got := e.complete(tail); got != c.complete {
			t.Errorf("case %d (%s %.80q): complete %v, want %v", i, c.ep, c.stream, got, c.complete)
		}
		if got := e.sep(); !c.complete && got != c.sep {
			t.Errorf("case %d (%s %.80q): sep %q, want %q", i, c.ep, c.stream, got, c.sep)
		}
	}
}

// Wherever the reads split a stream, the watch comes to the same answer.
func TestEndWatchSplits(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1))
	for i, c := range endCases {
		b := []byte(c.stream)
		tail := b[max(0, len(b)-2048):]
		for r := 0; r < rounds(300); r++ {
			var chunks [][]byte
			for rest := b; len(rest) > 0; {
				n := 1 + rng.Intn(min(len(rest), 1+rng.Intn(64)))
				if rng.Intn(8) == 0 {
					n = len(rest)
				}
				chunks = append(chunks, rest[:n])
				rest = rest[n:]
			}
			e := watch(c.ep, chunks...)
			if got := e.complete(tail); got != c.complete {
				t.Fatalf("case %d split %d: complete %v, want %v", i, len(chunks), got, c.complete)
			}
			if got := e.sep(); !c.complete && got != c.sep {
				t.Fatalf("case %d split %d: sep %q, want %q", i, len(chunks), got, c.sep)
			}
		}
	}
}

// The watch allocates nothing, whole events in a read or split across reads.
func TestEndWatchNoAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under -race")
	}
	evs := map[endpoint][]byte{
		epChat:     []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"),
		epMessages: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"),
		epResponses: []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"hello\"}\n\n" +
			// a name longer than 32 bytes: a string made of it would be on the heap
			"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{}\"}\n\n"),
	}
	for ep, ev := range evs {
		e := &endWatch{ep: ep, on: true}
		if n := testing.AllocsPerRun(1000, func() { e.scan(ev) }); n != 0 {
			t.Errorf("%s: %v allocs per event", ep, n)
		}
		if n := testing.AllocsPerRun(1000, func() { e.scan(ev[:7]); e.scan(ev[7:]) }); n != 0 {
			t.Errorf("%s split: %v allocs per event", ep, n)
		}
		if e.seen {
			t.Errorf("%s: a delta taken for the end", ep)
		}
	}
}
