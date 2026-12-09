package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// flushDiscard is a ResponseWriter that drops what it is given and supports
// Flush and SetWriteDeadline, as net/http's response does, so relay's
// per-chunk deadline + Write + Flush run as they do against a client. (Without
// SetWriteDeadline, ResponseController returns a fresh wrapped
// ErrNotSupported each time: two allocations per chunk that a real server
// connection does not have. Setting the real socket deadline is not measured.)
type flushDiscard struct{ hdr http.Header }

func (w *flushDiscard) SetWriteDeadline(time.Time) error { return nil }

func (w *flushDiscard) Header() http.Header         { return w.hdr }
func (w *flushDiscard) Write(p []byte) (int, error) { return len(p), nil }
func (w *flushDiscard) WriteHeader(int)             {}
func (w *flushDiscard) Flush()                      {}

// sseEvent200 builds one SSE event of exactly 200 bytes: prefix, a content
// string padded with 'x', suffix.
func sseEvent200(b *testing.B, prefix, suffix string) []byte {
	n := 200 - len(prefix) - len(suffix)
	if n < 1 {
		b.Fatalf("event frame longer than 200 bytes")
	}
	ev := []byte(prefix + strings.Repeat("x", n) + suffix)
	if len(ev) != 200 {
		b.Fatalf("event is %d bytes", len(ev))
	}
	return ev
}

// BenchmarkRelaySSE measures the streaming relay (server.relay, the copy loop
// every SSE response goes through) per upstream chunk: an in-memory pipe
// delivers one 200-byte SSE event per Read, relay writes and flushes each to
// a discarding ResponseWriter. One relay call carries all b.N chunks, so the
// per-stream setup (copy buffer, keepalive timer, filter) is amortised and
// ns/op and allocs/op are per chunk. Sub-benchmarks: no filter (messages and
// other passthrough streams), the chat tool-call indexer (text deltas, the
// common case), and the Responses id pinner. For the pinner the stream has
// already announced the item (output_item.added, id msg_1) and every delta
// carries another item_id, as Copilot's do, so each line is parsed and its
// item_id rewritten (same length, so the output size is unchanged). Each
// stream is watched for its protocol's last event (endWatch), as serveSuccess
// watches it.
func BenchmarkRelaySSE(b *testing.B) {
	cfg, _ := loadConfig(nil) // defaults: keepalive and idle timer armed, as in production
	s := &server{cfg: cfg}
	cases := []struct {
		name   string
		ep     endpoint
		ev     []byte
		filter func() streamFilter
		prime  string // fed to the filter before the timed chunks
	}{
		{"passthrough", epMessages, sseEvent200(b,
			`event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`,
			`"}}`+"\n\n"), nil, ""},
		{"chat", epChat, sseEvent200(b,
			`data: {"id":"c1","model":"gpt-x","choices":[{"index":0,"delta":{"content":"`,
			`"}}]}`+"\n\n"), func() streamFilter { return newToolIndexer() }, ""},
		{"responses", epResponses, sseEvent200(b,
			`event: response.output_text.delta`+"\n"+`data: {"type":"response.output_text.delta","item_id":"msg_2","output_index":0,"content_index":0,"delta":"`,
			`"}`+"\n\n"), func() streamFilter { return newIDPinner() },
			`event: response.output_item.added` + "\n" +
				`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}` + "\n\n"},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			var pin streamFilter
			if c.filter != nil {
				pin = c.filter()
				pin.feed([]byte(c.prime))
			}
			w := &flushDiscard{hdr: http.Header{}}
			st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true, end: endWatch{ep: c.ep, on: true}}
			pr, pw := io.Pipe()
			go func() {
				for i := 0; i < b.N; i++ {
					if _, err := pw.Write(c.ev); err != nil {
						return
					}
				}
				pw.Close()
			}()
			b.SetBytes(int64(len(c.ev)))
			b.ReportAllocs()
			b.ResetTimer()
			if err := s.relay(st, pr, true, func() {}, pin); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if want := int64(b.N) * int64(len(c.ev)); st.written != want {
				b.Fatalf("wrote %d bytes, want %d", st.written, want)
			}
		})
	}
}
