package main

// Request bodies over an HTTP/2 upstream, as Copilot's is. Go's HTTP/2
// transport closes a request body only when the response stream ends, not
// once the body is sent as HTTP/1.1 does, so a body whose reference is let
// go of only on Close stays in memory and in COMET_BODY_BUDGET for as long
// as its answer streams.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// h2Opts adjusts the fake's HTTP/2 server.
type h2Opts struct {
	wrap func(net.Listener) net.Listener // wraps its TCP listener (before TLS)
	conf *http.HTTP2Config               // its HTTP/2 settings
	gen  http.HandlerFunc                // answers /chat/completions in place of the script
}

// newH2Harness wires comet to the fake served over TLS with HTTP/2.
func newH2Harness(t *testing.T, mod func(*Config), o h2Opts) *harness {
	t.Helper()
	f := initFake(t)
	handle := f.handle
	if o.gen != nil {
		handle = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/chat/completions" {
				o.gen(w, r)
				return
			}
			f.handle(w, r)
		}
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(handle))
	srv.EnableHTTP2 = true
	srv.Config.HTTP2 = o.conf
	if o.wrap != nil {
		srv.Listener = o.wrap(srv.Listener)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	f.srv = srv
	h := newHarnessOn(t, f, []string{"gho_aaa"}, mod)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	for _, tr := range upstreamTransports(h.s) {
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
		t.Cleanup(tr.CloseIdleConnections)
	}
	return h
}

const (
	h2Delta = `data: {"choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"
	h2End   = `data: {"choices":[{"index":0,"finish_reason":"stop","delta":{}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"
)

// heldReply answers with one event and keeps the stream open until hold is
// closed.
func heldReply(hold chan struct{}) reply {
	return reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{h2Delta}, hold: hold, tail: h2End}
}

// openStream posts body and returns once the first event of a 200 answer
// has arrived: the answer is streaming. The caller reads the rest.
func openStream(ctx context.Context, c *http.Client, url string, hdr map[string]string, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("status %d: %.300s", resp.StatusCode, b)
	}
	var got []byte
	buf := make([]byte, 512)
	for {
		n, err := resp.Body.Read(buf)
		got = append(got, buf[:n]...)
		if bytes.Contains(got, []byte("\n\n")) {
			return resp, nil
		}
		if err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("stream ended before its first event: %v (%q)", err, got)
		}
	}
}

func newTestClient(t *testing.T) *http.Client {
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// budgetAfter waits up to d for the budget to reach want and returns what
// is in use then.
func budgetAfter(bud *budget, want int64, d time.Duration) int64 {
	deadline := time.Now().Add(d)
	for bud.inUse() != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	return bud.inUse()
}

type h2Entry struct {
	name, path string
	hdr        map[string]string
	body       func(pad string) string
}

var (
	h2Chat = h2Entry{"chat", "/v1/chat/completions", map[string]string{"Authorization": "Bearer gho_aaa", "Content-Type": "application/json"},
		func(pad string) string {
			return `{"model":"chat-m","stream":true,"messages":[{"role":"user","content":"` + pad + `"}]}`
		}}
	h2Gemini = h2Entry{"gemini", "/v1beta/models/chat-m:streamGenerateContent?alt=sse", map[string]string{"x-goog-api-key": "gho_aaa"},
		func(pad string) string { return `{"contents":[{"role":"user","parts":[{"text":"` + pad + `"}]}]}` }}
)

// N streams open and still answering hold no body budget and little memory
// each: a body goes as soon as the transport has sent it. Before, over
// HTTP/2 each held its whole body (and, for a small one, the whole pooled
// buffer) and its reservation until its answer ended: 12 streams of 3 MiB
// held 36 MiB of budget and 3.2 to 3.6 MiB of heap each. Over HTTP/1.1 the
// budget came back, but deferred closures kept the body's bytes reachable:
// 3.1 MiB each. The heap is not measured under -race or -short.
func TestOpenStreamsHoldNoBody(t *testing.T) {
	const n = 12
	for _, c := range []struct {
		e      h2Entry
		size   int
		proto  int
		maxPer int64 // retained heap per open stream
	}{
		{h2Chat, 3 << 20, 2, 512 << 10},
		{h2Chat, 512 << 10, 2, 512 << 10},
		{h2Gemini, 3 << 20, 2, 512 << 10},
		{h2Chat, 3 << 20, 1, 512 << 10},
	} {
		t.Run(fmt.Sprintf("HTTP/%d %s %dKiB", c.proto, c.e.name, c.size>>10), func(t *testing.T) {
			var h *harness
			if c.proto == 2 {
				h = newH2Harness(t, nil, h2Opts{})
			} else {
				h = newHarness(t, []string{"gho_aaa"}, nil)
			}
			h.f.discard = true // the fake keeps no copy of the bodies
			client := newTestClient(t)
			url := h.srv.URL + c.e.path
			body := c.e.body(strings.Repeat("x", c.size))
			ctx := context.Background()

			// token, catalog and the upstream connection first
			h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{h2Delta + h2End}})
			resp, err := openStream(ctx, client, url, c.e.hdr, c.e.body("warm"))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			waitBudgetZero(t, h.s.bud)
			measure := !raceEnabled && !testing.Short()
			var before uint64
			if measure {
				before = heapInUse()
			}

			hold := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(hold) }) }
			defer release()
			for i := 0; i < n; i++ {
				h.f.push("gho_aaa", heldReply(hold))
			}
			var wg sync.WaitGroup
			opened := make(chan error, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err := openStream(ctx, client, url, c.e.hdr, body)
					opened <- err
					if err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
				}()
			}
			for i := 0; i < n; i++ {
				if err := <-opened; err != nil {
					t.Fatal(err)
				}
			}
			inUse := budgetAfter(h.s.bud, 0, 2*time.Second)
			var per int64
			if measure {
				per = (int64(heapInUse()) - int64(before)) / n
			}
			release()
			wg.Wait()

			reqs := h.f.requests("/chat/completions")
			if len(reqs) != n+1 {
				t.Fatalf("%d upstream requests, want %d", len(reqs), n+1)
			}
			for _, r := range reqs {
				if r.proto != c.proto {
					t.Fatalf("upstream request over HTTP/%d, want HTTP/%d", r.proto, c.proto)
				}
			}
			heap := fmt.Sprintf("%.2f MiB", float64(per)/(1<<20))
			if !measure {
				heap = "not measured"
			}
			t.Logf("%d streams of %d KiB open: body budget in use %d, retained per stream %s", n, c.size>>10, inUse, heap)
			if inUse != 0 {
				t.Errorf("%d streams open and answering: %d bytes of body budget in use, want 0", n, inUse)
			}
			if per > c.maxPer {
				t.Errorf("%d streams open: %d bytes retained per stream, want at most %d", n, per, c.maxPer)
			}
			waitBudgetZero(t, h.s.bud)
		})
	}
}

// goAwayListener, when armed, hands the next connection to a bare HTTP/2
// peer that takes one request, body and all, and answers GOAWAY (last
// stream 0, NO_ERROR): the transport has to send the request again on a
// new connection, with a body from GetBody.
type goAwayListener struct {
	net.Listener
	armed atomic.Bool
	certs []tls.Certificate // set before arming
	got   chan []byte       // the body the refused request carried
	open  atomic.Int32      // connections the real server has not closed
}

func (l *goAwayListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return c, err
		}
		if !l.armed.CompareAndSwap(true, false) {
			l.open.Add(1)
			return &countedConn{Conn: c, l: l}, nil
		}
		go l.refuse(c)
	}
}

type countedConn struct {
	net.Conn
	l    *goAwayListener
	once sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.l.open.Add(-1) })
	return c.Conn.Close()
}

// closeConns makes the transport drop its idle connections and waits until
// the server has seen them go, so that the next request dials.
func (l *goAwayListener) closeConns(t *testing.T, tr *http.Transport) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for l.open.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d upstream connections still open", l.open.Load())
		}
		tr.CloseIdleConnections()
		time.Sleep(5 * time.Millisecond)
	}
}

func writeH2Frame(w io.Writer, typ, flags byte, stream uint32, p []byte) error {
	var hdr [9]byte
	hdr[0], hdr[1], hdr[2] = byte(len(p)>>16), byte(len(p)>>8), byte(len(p))
	hdr[3], hdr[4] = typ, flags
	binary.BigEndian.PutUint32(hdr[5:], stream)
	_, err := w.Write(append(hdr[:], p...))
	return err
}

func (l *goAwayListener) refuse(c net.Conn) {
	defer c.Close()
	tc := tls.Server(c, &tls.Config{Certificates: l.certs, NextProtos: []string{"h2"}})
	_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
	var body []byte
	err := func() error {
		if err := tc.Handshake(); err != nil {
			return err
		}
		preface := make([]byte, len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))
		if _, err := io.ReadFull(tc, preface); err != nil {
			return err
		}
		if err := writeH2Frame(tc, 0x4, 0, 0, nil); err != nil { // SETTINGS
			return err
		}
		for {
			var hdr [9]byte
			if _, err := io.ReadFull(tc, hdr[:]); err != nil {
				return err
			}
			p := make([]byte, int(hdr[0])<<16|int(hdr[1])<<8|int(hdr[2]))
			if _, err := io.ReadFull(tc, p); err != nil {
				return err
			}
			typ, flags, stream := hdr[3], hdr[4], binary.BigEndian.Uint32(hdr[5:])&(1<<31-1)
			end := false
			switch typ {
			case 0x0: // DATA: keep it, and give the flow-control window back
				d := p
				if flags&0x8 != 0 && len(d) > 0 {
					d = d[1 : len(d)-int(d[0])]
				}
				body = append(body, d...)
				if len(p) > 0 {
					var inc [4]byte
					binary.BigEndian.PutUint32(inc[:], uint32(len(p)))
					_ = writeH2Frame(tc, 0x8, 0, 0, inc[:])
					_ = writeH2Frame(tc, 0x8, 0, stream, inc[:])
				}
				end = flags&0x1 != 0
			case 0x1: // HEADERS
				end = flags&0x1 != 0
			case 0x4: // SETTINGS
				if flags&0x1 == 0 {
					_ = writeH2Frame(tc, 0x4, 0x1, 0, nil)
				}
			}
			if end {
				break
			}
		}
		var ga [8]byte // last stream 0, NO_ERROR
		return writeH2Frame(tc, 0x7, 0, 0, ga[:])
	}()
	if err != nil {
		body = nil
	}
	l.got <- body
	_, _ = io.Copy(io.Discard, tc) // until the client hangs up
}

// Every way a body is sent again keeps it intact while it may be, and lets
// it go once the answer streams: the transport's own replay after GOAWAY
// (GetBody), the same body after a fresh token, and the edited bodies of
// the stale-reasoning and image-cleaning retries. The budget is 0 while
// the answer streams and after it.
func TestH2ResendKeepsBody(t *testing.T) {
	pad := strings.Repeat("p", 200<<10)
	chat := h2Chat.body(pad)
	stale := `{"model":"gpt-x","stream":true,"prompt_cache_key":"k","input":[{"role":"user","content":"` + pad +
		`"},{"type":"reasoning","id":"r1","encrypted_content":"AAAA","summary":[]}]}`
	img := `{"model":"chat-m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"` + pad +
		`"},{"type":"image_url","image_url":{"url":"data:image/png;base64,@@@@not-base64@@@@"}}]}]}`
	auth := map[string]string{"Authorization": "Bearer gho_aaa", "Content-Type": "application/json"}
	for _, c := range []struct {
		name, path, up, body string
		first                *reply // the first attempt's answer; nil: GOAWAY
		bearer               string // of the retry
		retried              func([]byte) bool
	}{
		{"GOAWAY replay", "/v1/chat/completions", "/chat/completions", chat, nil, "gho_aaa",
			func(b []byte) bool { return string(b) == chat }},
		{"fresh token after 401", "/v1/chat/completions", "/chat/completions", chat,
			&reply{status: 401, body: `{"error":{"message":"unauthorized"}}`}, "cop-gho_aaa",
			func(b []byte) bool { return string(b) == chat }},
		{"stale reasoning stripped", "/v1/responses", "/responses", stale,
			&reply{status: 401, body: `{"error":{"message":"encrypted content does not belong to this connection"}}`}, "gho_aaa",
			func(b []byte) bool {
				return !bytes.Contains(b, []byte("encrypted_content")) && bytes.Contains(b, []byte(pad))
			}},
		{"image cleaned", "/v1/chat/completions", "/chat/completions", img,
			&reply{status: 400, body: `{"error":{"message":"invalid image"}}`}, "gho_aaa",
			func(b []byte) bool {
				return bytes.Contains(b, []byte(imgCorruptNote)) && bytes.Contains(b, []byte(pad))
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			gl := &goAwayListener{got: make(chan []byte, 1)}
			h := newH2Harness(t, nil, h2Opts{wrap: func(l net.Listener) net.Listener { gl.Listener = l; return gl }})
			gl.certs = h.f.srv.TLS.Certificates
			client := newTestClient(t)
			ctx := context.Background()

			// token and catalog on a first connection, which then goes
			h.f.push("gho_aaa", reply{status: 200, body: `{"id":"x","choices":[{"message":{"content":"hi"}}]}`})
			if resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"warm"}]}`, nil); resp.StatusCode != 200 {
				t.Fatalf("warm-up: %d %s", resp.StatusCode, out)
			}
			gl.closeConns(t, h.s.upstream.Transport.(*http.Transport))
			waitBudgetZero(t, h.s.bud)
			warm := len(h.f.requests(c.up))

			hold := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(hold) }) }
			defer release()
			if c.first == nil {
				gl.armed.Store(true)
			} else {
				h.f.push("gho_aaa", *c.first)
			}
			h.f.push(c.bearer, heldReply(hold))
			resp, err := openStream(ctx, client, h.srv.URL+c.path, auth, c.body)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			inUse := budgetAfter(h.s.bud, 0, 2*time.Second)
			release()
			rest, _ := io.ReadAll(resp.Body)
			if !bytes.Contains(rest, []byte("[DONE]")) && !bytes.Contains(rest, []byte("response.")) {
				t.Errorf("answer did not finish: %.300q", rest)
			}

			reqs := h.f.requests(c.up)[warm:]
			var sent [][]byte
			if c.first == nil {
				select {
				case b := <-gl.got:
					sent = append(sent, b)
				case <-time.After(5 * time.Second):
					t.Fatal("no connection was refused with GOAWAY")
				}
			}
			for _, r := range reqs {
				if r.proto != 2 {
					t.Fatalf("upstream request over HTTP/%d, want HTTP/2", r.proto)
				}
				sent = append(sent, r.body)
			}
			if len(sent) != 2 {
				t.Fatalf("%d attempts reached upstream, want 2", len(sent))
			}
			if string(sent[0]) != c.body {
				t.Errorf("first attempt sent %d bytes that are not the client's %d", len(sent[0]), len(c.body))
			}
			if !c.retried(sent[1]) {
				t.Errorf("retry sent the wrong bytes (%d): %.200q", len(sent[1]), sent[1])
			}
			if inUse != 0 {
				t.Errorf("answer streaming after the retry: %d bytes of body budget in use, want 0", inUse)
			}
			waitBudgetZero(t, h.s.bud)
		})
	}
}

// The budget is back at 0 after every way a request can end over HTTP/2,
// and nothing is held while an answer streams.
func TestH2BudgetBalanced(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("q", 300<<10)
	for _, c := range []struct {
		name string
		e    h2Entry
		rep  func(hold chan struct{}) reply
		// how the client ends: read to the end, or go away mid-stream
		gone bool
	}{
		{"chat ends", h2Chat, heldReply, false},
		{"gemini ends", h2Gemini, heldReply, false},
		{"client gone mid-stream", h2Chat, heldReply, true},
		{"upstream resets mid-stream", h2Chat, func(hold chan struct{}) reply {
			r := heldReply(hold)
			r.abort = true
			return r
		}, false},
		{"gemini upstream resets mid-stream", h2Gemini, func(hold chan struct{}) reply {
			r := heldReply(hold)
			r.abort = true
			return r
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newH2Harness(t, nil, h2Opts{})
			client := newTestClient(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hold := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(hold) }) }
			defer release()
			h.f.push("gho_aaa", c.rep(hold))
			resp, err := openStream(ctx, client, h.srv.URL+c.e.path, c.e.hdr, c.e.body(pad))
			if err != nil {
				t.Fatal(err)
			}
			inUse := budgetAfter(h.s.bud, 0, 2*time.Second)
			if c.gone {
				cancel()
			} else {
				release()
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if inUse != 0 {
				t.Errorf("answer streaming: %d bytes of body budget in use, want 0", inUse)
			}
			waitBudgetZero(t, h.s.bud)
		})
	}
	t.Run("upstream error", func(t *testing.T) {
		h := newH2Harness(t, nil, h2Opts{})
		h.f.push("gho_aaa", reply{status: 500, body: `{"error":{"message":"boom"}}`})
		resp, out := h.do(t, "/v1/chat/completions", h2Chat.body(pad), nil)
		if resp.StatusCode != 500 {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
		waitBudgetZero(t, h.s.bud)
	})
}

// A 2xx can arrive while the request body is still being sent: HTTP/2 goes
// on sending after a 2xx. The handler lets go of the body at the 2xx, so
// the answered request's reader is then its only holder: it keeps the
// bytes and their charge until the transport has taken the last byte, and
// sends.done must leave it open. Here the upstream answers before it reads
// anything, and its 64 KiB windows stall the body until the test lets it
// read.
func TestH2AnswerBeforeBodySent(t *testing.T) {
	read := make(chan struct{})
	var once sync.Once
	letRead := func() { once.Do(func() { close(read) }) }
	defer letRead()
	got := make(chan []byte, 1)
	gen := func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			http.Error(w, "want HTTP/2", 505)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		io.WriteString(w, h2Delta)
		w.(http.Flusher).Flush()
		select {
		case <-read:
		case <-r.Context().Done():
			got <- nil
			return
		}
		b, _ := io.ReadAll(r.Body)
		got <- b
		io.WriteString(w, h2End)
	}
	h := newH2Harness(t, nil, h2Opts{
		conf: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10, MaxReceiveBufferPerConnection: 64 << 10},
		gen:  gen,
	})
	body := h2Chat.body(strings.Repeat("s", 700<<10)) // a pooled buffer (the 1 MiB tier)
	resp, err := openStream(context.Background(), newTestClient(t), h.srv.URL+h2Chat.path, h2Chat.hdr, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// answered, body not yet sent: the reader holds it, and it is charged
	if n := budgetAfter(h.s.bud, int64(len(body)), time.Second); n != int64(len(body)) {
		t.Errorf("answer streaming, body still being sent: %d bytes of body budget in use, want %d", n, len(body))
	}
	scribble() // a buffer back in the pool too early is overwritten now
	letRead()
	var up []byte
	select {
	case up = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream never got the body")
	}
	if !bytes.Equal(up, []byte(body)) {
		t.Errorf("upstream got %d bytes, want %d (identical: %v)", len(up), len(body), len(up) == len(body))
	}
	if rest, _ := io.ReadAll(resp.Body); !bytes.Contains(rest, []byte("[DONE]")) {
		t.Errorf("answer did not finish: %.300q", rest)
	}
	waitBudgetZero(t, h.s.bud)
}

// A reader the transport takes through GetBody and then drops without
// closing it (HTTP/2 does so when the replay finds no connection to go on,
// and when the client goes away during its backoff) gives its reference
// back when the attempt is over: it no longer holds the budget for good.
func TestAbandonedReplayReleased(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	sp := spyOn(h)
	body := h2Chat.body(strings.Repeat("r", 100<<10))
	var replayed []byte
	sp.fn = func(n int, req *http.Request) *http.Response {
		if n != 0 {
			return nil
		}
		_, _ = io.Copy(io.Discard, req.Body)
		req.Body.Close()
		if _, err := req.GetBody(); err != nil { // dropped, as the transport does
			t.Errorf("GetBody: %v", err)
			return nil
		}
		rc, err := req.GetBody()
		if err != nil {
			t.Errorf("GetBody: %v", err)
			return nil
		}
		replayed, _ = io.ReadAll(rc)
		rc.Close()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Request: req,
			Body: io.NopCloser(strings.NewReader(h2Delta + h2End))}
	}
	resp, out := h.do(t, "/v1/chat/completions", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if string(replayed) != body {
		t.Fatalf("replayed %d bytes, not the %d sent", len(replayed), len(body))
	}
	waitBudgetZero(t, h.s.bud)
}
