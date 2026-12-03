package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// reply scripts one upstream response.
type reply struct {
	status int
	header map[string]string
	body   string   // used when chunks is empty
	chunks []string // SSE chunks, written with gap between them
	gap    time.Duration
	delay  time.Duration // before the headers
}

type recorded struct {
	path   string
	header http.Header
	body   []byte
}

// fake plays both GitHub (token exchange, user, device flow) and Copilot.
type fake struct {
	t           *testing.T
	srv         *httptest.Server
	mu          sync.Mutex
	reqs        []recorded
	script      map[string][]reply // bearer -> queued replies
	rejected    map[string]bool    // GitHub tokens the exchange rejects
	exchanges   atomic.Int32
	userCalls   atomic.Int32
	models      string
	devicePolls atomic.Int32
}

const testModels = `{"data":[
 {"id":"gpt-x","supported_endpoints":["/responses","ws:/responses"]},
 {"id":"chat-m","supported_endpoints":["/chat/completions"]},
 {"id":"claude-sonnet-4.5","supported_endpoints":["/chat/completions","/v1/messages"]},
 {"id":"emb","object":"model"},
 {"id":"gemini-x","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"max_prompt_tokens":1000}}}]}`

func newFake(t *testing.T) *fake {
	f := &fake{t: t, script: map[string][]reply{}, rejected: map[string]bool{}, models: testModels}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) push(bearer string, r ...reply) {
	f.mu.Lock()
	f.script[bearer] = append(f.script[bearer], r...)
	f.mu.Unlock()
}

func (f *fake) requests(path string) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, r := range f.reqs {
		if path == "" || r.path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *fake) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	auth := r.Header.Get("Authorization")
	switch r.URL.Path {
	case "/copilot_internal/v2/token":
		gh := strings.TrimPrefix(auth, "token ")
		f.exchanges.Add(1)
		if f.rejected[gh] || strings.HasPrefix(gh, "github_pat_") {
			http.Error(w, "Not Found", 404)
			return
		}
		fmt.Fprintf(w, `{"token":"cop-%s","refresh_in":1500,"expires_at":%d,"endpoints":{"api":"https://api.individual.githubcopilot.com"},"sku":"pro"}`,
			gh, time.Now().Add(30*time.Minute).Unix())
		return
	case "/copilot_internal/user":
		f.userCalls.Add(1)
		gh := strings.TrimPrefix(auth, "token ")
		if f.rejected[gh] {
			http.Error(w, "Unauthorized", 401)
			return
		}
		fmt.Fprint(w, `{"login":"octo","copilot_plan":"individual","endpoints":{"api":"https://api.individual.githubcopilot.com"},"quota_reset_date":"2099-01-01","quota_snapshots":{"premium_interactions":{"remaining":42,"percent_remaining":14,"unlimited":false}}}`)
		return
	case "/login/device/code":
		fmt.Fprint(w, `{"device_code":"dc","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":1}`)
		return
	case "/login/oauth/access_token":
		switch f.devicePolls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"error":"authorization_pending"}`)
		case 2:
			fmt.Fprint(w, `{"error":"slow_down","interval":2}`)
		default:
			fmt.Fprint(w, `{"access_token":"gho_device","token_type":"bearer"}`)
		}
		return
	case "/models":
		fmt.Fprint(w, f.models)
		return
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, recorded{path: r.URL.Path, header: r.Header.Clone(), body: body})
	bearer := strings.TrimPrefix(auth, "Bearer ")
	var rep reply
	if q := f.script[bearer]; len(q) > 0 {
		rep, f.script[bearer] = q[0], q[1:]
	}
	f.mu.Unlock()
	if rep.status == 0 {
		rep.status = 200
		if r.URL.Path == "/embeddings" || !strings.Contains(string(body), `"stream":true`) {
			rep.body = `{"id":"x","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
		} else {
			rep.header = map[string]string{"Content-Type": "text/event-stream"}
			rep.chunks = []string{"data: {\"a\":1}\n\n", "data: {\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":5}}\n\n", "data: [DONE]\n\n"}
		}
	}
	if rep.delay > 0 {
		select {
		case <-time.After(rep.delay):
		case <-r.Context().Done():
			return
		}
	}
	for k, v := range rep.header {
		w.Header().Set(k, v)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(rep.status)
	if len(rep.chunks) == 0 {
		io.WriteString(w, rep.body)
		return
	}
	fl := w.(http.Flusher)
	for i, c := range rep.chunks {
		if i > 0 && rep.gap > 0 {
			time.Sleep(rep.gap)
		}
		io.WriteString(w, c)
		fl.Flush()
	}
}

// harness wires a comet server to the fake.
type harness struct {
	f    *fake
	s    *server
	srv  *httptest.Server
	logs *logCapture
}

type logCapture struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logCapture) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

func newHarness(t *testing.T, tokens []string, mod func(*Config)) *harness {
	t.Helper()
	f := newFake(t)
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.APIBase = f.srv.URL
	cfg.GitHubAPI = f.srv.URL
	cfg.GitHubWeb = f.srv.URL
	cfg.APIKeys = []string{"sk-test"}
	cfg.Keepalive = 0
	if mod != nil {
		mod(cfg)
	}
	lc := &logCapture{}
	logHookMu.Lock()
	logHook = func(b []byte) { lc.mu.Lock(); lc.buf.Write(b); lc.mu.Unlock() }
	logHookMu.Unlock()
	t.Cleanup(func() { logHookMu.Lock(); logHook = nil; logHookMu.Unlock() })

	p := newPool()
	var lines []tokenLine
	for _, tk := range tokens {
		lines = append(lines, tokenLine{token: tk})
	}
	p.setTokens(lines)
	s := newServer(cfg, p)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &harness{f: f, s: s, srv: srv, logs: lc}
}

func (h *harness) do(t *testing.T, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// loadCatalog fetches models for every account synchronously.
func (h *harness) loadCatalog(t *testing.T) {
	t.Helper()
	for _, a := range h.s.pool.list() {
		if err := h.s.fetchModels(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
}

func mustJSON(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("bad json %q: %v", b, err)
	}
	return m
}
