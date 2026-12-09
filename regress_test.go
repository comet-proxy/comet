package main

import (
	"context"
	"encoding/json"
	"errors"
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

// stallWriter blocks its first write until release, then fails it, as a
// client that stopped reading does once the write deadline passes.
type stallWriter struct {
	hdr      http.Header
	release  chan struct{}
	first    sync.Once
	returned atomic.Bool
	late     atomic.Int32
}

func (w *stallWriter) Header() http.Header              { return w.hdr }
func (w *stallWriter) WriteHeader(int)                  {}
func (w *stallWriter) Flush()                           {}
func (w *stallWriter) SetWriteDeadline(time.Time) error { return nil }
func (w *stallWriter) Write(p []byte) (int, error) {
	if w.returned.Load() {
		w.late.Add(1)
		return len(p), nil
	}
	blocked := false
	w.first.Do(func() { blocked = true; <-w.release })
	if blocked {
		return 0, errors.New("i/o timeout")
	}
	return len(p), nil
}

type oneChunk struct {
	sent bool
	stop chan struct{}
	err  error // returned once stopped; nil means io.EOF
}

func (r *oneChunk) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "data: x\n\n"), nil
	}
	<-r.stop
	if r.err != nil {
		return 0, r.err
	}
	return 0, io.EOF
}

// The keepalive timer must never write after relay returned: the handler is
// gone by then and a write crashed the process.
func TestKeepaliveStopsWithRelay(t *testing.T) {
	s := &server{cfg: &Config{Keepalive: 50 * time.Millisecond, IdleTimeout: 10 * time.Second}}
	w := &stallWriter{hdr: http.Header{}, release: make(chan struct{})}
	st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true}
	// the timer (50 ms) fires at least twice while the first write is stuck:
	// its callback waits for st.mu, which is not observable from here
	go func() { time.Sleep(120 * time.Millisecond); close(w.release) }()
	if err := s.relay(st, &oneChunk{stop: make(chan struct{})}, true, func() {}, nil); err == nil {
		t.Fatal("expected the write error")
	}
	w.returned.Store(true)
	time.Sleep(200 * time.Millisecond) // four timer periods
	if n := w.late.Load(); n != 0 {
		t.Fatalf("%d writes after relay returned", n)
	}
}

// A non-SSE body that stalls after the headers is cut by the idle timeout.
func TestIdleTimeoutNonSSE(t *testing.T) {
	s := &server{cfg: &Config{IdleTimeout: 100 * time.Millisecond}}
	w := httptest.NewRecorder()
	st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true}
	body := &oneChunk{stop: make(chan struct{}), err: context.Canceled} // what a cancelled upstream body returns
	var once sync.Once
	cancel := func() { once.Do(func() { close(body.stop) }) }
	start := time.Now()
	err := s.relay(st, body, false, cancel, nil)
	if !errors.Is(err, errIdle) || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

// Stalled chunked uploads hold only what they received, not MaxBody each.
func TestChunkedUploadBudget(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	var conns []net.Conn
	for i := 0; i < 8; i++ {
		c, err := net.Dial("tcp", strings.TrimPrefix(h.srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		_, _ = io.WriteString(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer gho_aaa\r\nTransfer-Encoding: chunked\r\n\r\n1\r\n{\r\n")
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	time.Sleep(200 * time.Millisecond)
	if used := h.s.bud.inUse(); used > 8*(64<<10) {
		t.Fatalf("8 one-byte uploads hold %d bytes of budget", used)
	}
	if resp, body := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[]}`, nil); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

// A functionResponse id that needed rewriting still pairs with its call.
func TestPairRewrittenCallIDs(t *testing.T) {
	body := `{"contents":[
	 {"role":"user","parts":[{"text":"go"}]},
	 {"role":"model","parts":[{"functionCall":{"id":"a.1","name":"f","args":{"n":1}}},{"functionCall":{"id":"a.2","name":"g","args":{"n":2}}}]},
	 {"role":"user","parts":[{"functionResponse":{"id":"a.2","name":"g","response":{"output":"RESULT-G"}}},{"functionResponse":{"id":"a.1","name":"f","response":{"output":"RESULT-F"}}}]}]}`
	out, _, gerr := translateGemini([]byte(body), nil, gemOpts{upModel: "gpt-x"})
	if gerr != nil {
		t.Fatal(gerr.msg)
	}
	var doc struct {
		Messages []struct {
			Content   any    `json:"content"`
			ToolID    string `json:"tool_call_id"`
			ToolCalls []struct {
				ID       string                `json:"id"`
				Function struct{ Name string } `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, m := range doc.Messages {
		for _, c := range m.ToolCalls {
			ids[c.ID] = c.Function.Name
		}
	}
	for _, m := range doc.Messages {
		if m.ToolID == "" {
			continue
		}
		want := "RESULT-" + strings.ToUpper(ids[m.ToolID])
		if s, _ := m.Content.(string); !strings.Contains(s, want) {
			t.Fatalf("tool %s (%s) got %v", m.ToolID, ids[m.ToolID], m.Content)
		}
	}
}

func TestNoSecretsInErrors(t *testing.T) {
	_, _, err := fetchURL(context.Background(), "https://bucket.example.com/a%zz?X-Amz-Signature=SECRETSIG", 100, nil)
	if err == nil || strings.Contains(err.Error(), "SECRETSIG") {
		t.Fatalf("fetch error: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"token":"tid=SECRETCOPILOTTOKEN;exp=1","expires_at":"1700000000","refresh_in":1500}`)
	}))
	defer srv.Close()
	c := &githubClient{hc: srv.Client(), apiBase: srv.URL}
	if _, err := c.exchangeToken(context.Background(), "gho_x"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("exchange error: %v", err)
	}
}

func TestPublicIPEmbeddedV4(t *testing.T) {
	for _, s := range []string{"64:ff9b::a00:1", "64:ff9b:1::a00:1", "2002:7f00:1::", "::10.0.0.1", "fec0::1", "::ffff:10.0.0.1"} {
		if publicIP(net.ParseIP(s)) {
			t.Errorf("%s treated as public", s)
		}
	}
	for _, s := range []string{"2606:4700::1111", "1.1.1.1"} {
		if !publicIP(net.ParseIP(s)) {
			t.Errorf("%s treated as private", s)
		}
	}
}

func TestOpenAIModelRetrieve(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	get := func(path string, hdr map[string]string) (int, map[string]any) {
		req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	if st, m := get("/v1/models/chat-m", map[string]string{"Authorization": "Bearer gho_aaa"}); st != 200 || m["id"] != "chat-m" {
		t.Fatalf("openai: %d %v", st, m)
	}
	if st, _ := get("/v1/models/nope", map[string]string{"Authorization": "Bearer gho_aaa"}); st != 404 {
		t.Fatalf("missing model: %d", st)
	}
	if st, _ := get("/v1/models/chat-m", nil); st != 401 {
		t.Fatalf("no key: %d", st)
	}
	if st, m := get("/v1beta/models/chat-m", map[string]string{"x-goog-api-key": "gho_aaa"}); st != 200 || m["name"] != "models/chat-m" {
		t.Fatalf("gemini: %d %v", st, m)
	}
}
