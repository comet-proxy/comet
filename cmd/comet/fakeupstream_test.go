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
	sent   chan struct{} // closed once the chunks are out (before hold)
	hold   chan struct{} // after the chunks: keep the stream open until closed (or the client goes)
	tail   string        // written after hold
	abort  bool          // after hold: reset the stream instead of ending it
}

type recorded struct {
	path   string
	header http.Header
	body   []byte
	proto  int // HTTP major version the request came in on
}

// fake plays both GitHub (token exchange, user) and Copilot.
type fake struct {
	t         *testing.T
	srv       *httptest.Server
	mu        sync.Mutex
	reqs      []recorded
	script    map[string][]reply // bearer -> queued replies
	rejected  map[string]bool    // GitHub tokens the exchange rejects
	noExch    map[string]bool    // valid tokens the exchange refuses (GitHub CLI's)
	noDirect  map[string]bool    // GitHub tokens Copilot refuses as Bearer (401 on every call)
	exchanges atomic.Int32
	userCalls atomic.Int32
	modelGets atomic.Int32
	models    string
	discard   bool // read request bodies without keeping them (allocation tests)
}

const testModels = `{"data":[
 {"id":"gpt-x","supported_endpoints":["/responses","ws:/responses"]},
 {"id":"chat-m","supported_endpoints":["/chat/completions"]},
 {"id":"claude-sonnet-4.5","supported_endpoints":["/chat/completions","/v1/messages"]},
 {"id":"emb","object":"model"},
 {"id":"gemini-x","supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"max_prompt_tokens":1000}}}]}`

func newFake(t *testing.T) *fake {
	f := initFake(t)
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

// initFake makes a fake whose server the caller starts.
func initFake(t *testing.T) *fake {
	return &fake{t: t, script: map[string][]reply{}, rejected: map[string]bool{}, noExch: map[string]bool{}, noDirect: map[string]bool{}, models: testModels}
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
	var body []byte
	if f.discard {
		_, _ = io.Copy(io.Discard, r.Body)
	} else {
		body, _ = io.ReadAll(r.Body)
	}
	auth := r.Header.Get("Authorization")
	switch r.URL.Path {
	case "/copilot_internal/v2/token":
		gh := strings.TrimPrefix(auth, "token ")
		f.exchanges.Add(1)
		if f.rejected[gh] || strings.HasPrefix(gh, "github_pat_") {
			http.Error(w, "Not Found", 404)
			return
		}
		if f.noExch[gh] {
			http.Error(w, "403 Forbidden", 403)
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
	}
	if f.noDirect[strings.TrimPrefix(auth, "Bearer ")] {
		http.Error(w, "unauthorized", 401)
		return
	}
	switch r.URL.Path {
	case "/models":
		f.modelGets.Add(1)
		fmt.Fprint(w, f.models)
		return
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, recorded{path: r.URL.Path, header: r.Header.Clone(), body: body, proto: r.ProtoMajor})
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
			select { // a client that went away (an idle cut) ends the reply
			case <-time.After(rep.gap):
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, c)
		fl.Flush()
	}
	if rep.sent != nil {
		close(rep.sent)
	}
	if rep.hold != nil {
		select {
		case <-rep.hold:
		case <-r.Context().Done():
			return
		}
	}
	if rep.abort {
		panic(http.ErrAbortHandler)
	}
	if rep.tail != "" {
		io.WriteString(w, rep.tail)
	}
}

// harness wires a comet server to the fake.
type harness struct {
	f    *fake
	s    *server
	srv  *httptest.Server
	logs *logCapture
	tok  string // the GitHub token do() sends as the client's key
}

type logCapture struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logCapture) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

func newHarness(t *testing.T, tokens []string, mod func(*Config)) *harness {
	t.Helper()
	return newHarnessOn(t, newFake(t), tokens, mod)
}

// newHarnessOn is newHarness on a fake whose server is already running.
// With ImageShrink on (the default) newServer calls initImgTools, which
// clears and sets the global imgToolsCur and logs a line, and resets
// imgSharedCur. Parallel tests make harnesses at any time, so a test that
// shrinks images (it reads imgToolsCur) stays serial, and a parallel one
// whose servers need no shrinking may set ImageShrink to false.
func newHarnessOn(t *testing.T, f *fake, tokens []string, mod func(*Config)) *harness {
	t.Helper()
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.APIBase = f.srv.URL
	cfg.GitHubAPI = f.srv.URL
	cfg.Keepalive = 0
	cfg.UpstreamConns = 1 // tests reach into the one transport; upconns_test.go uses more
	if mod != nil {
		mod(cfg)
	}
	lc := &logCapture{}
	addLogSink(t, lc)

	s := newServer(cfg)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	h := &harness{f: f, s: s, srv: srv, logs: lc}
	if len(tokens) > 0 {
		h.tok = tokens[0]
	}
	return h
}

func (h *harness) do(t *testing.T, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.tok)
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

func mustJSON(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("bad json %q: %v", b, err)
	}
	return m
}
