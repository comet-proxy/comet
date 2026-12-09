package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRegistry serves the dist-tags of @github/copilot.
type fakeRegistry struct {
	srv    *httptest.Server
	mu     sync.Mutex
	body   string
	status int
	hits   atomic.Int32
	hit    chan struct{}
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{status: 200, hit: make(chan struct{}, 16)}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.hits.Add(1)
		defer func() {
			select {
			case r.hit <- struct{}{}:
			default:
			}
		}()
		if q.URL.Path != "/-/package/@github/copilot/dist-tags" {
			http.NotFound(w, q)
			return
		}
		r.mu.Lock()
		st, b := r.status, r.body
		r.mu.Unlock()
		w.WriteHeader(st)
		io.WriteString(w, b)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *fakeRegistry) latest(v string) {
	r.mu.Lock()
	r.status, r.body = 200, fmt.Sprintf(`{"unstable":"1.0.122-1.unstable.r1","latest":%q,"prerelease":"1.0.124-3"}`, v)
	r.mu.Unlock()
}

func (r *fakeRegistry) reply(status int, body string) {
	r.mu.Lock()
	r.status, r.body = status, body
	r.mu.Unlock()
}

func captureLogs(t *testing.T) func() string {
	var mu sync.Mutex
	var buf strings.Builder
	logHookMu.Lock()
	logHook = func(b []byte) { mu.Lock(); buf.Write(b); mu.Unlock() }
	logHookMu.Unlock()
	t.Cleanup(func() { logHookMu.Lock(); logHook = nil; logHookMu.Unlock() })
	return func() string { mu.Lock(); defer mu.Unlock(); s := buf.String(); buf.Reset(); return s }
}

func autoCfg(reg, dir string) *Config {
	return &Config{UserAgent: defUserAgent, ClientAutoUpdate: true, NPMRegistry: reg, SharedDir: dir}
}

func TestSplitUA(t *testing.T) {
	pre, ver, suf, ok := splitUA(defUserAgent)
	if !ok || pre != "copilot/" || ver != "1.0.123" || suf != " (client/github/cli linux v24.16.0) term/unknown" {
		t.Fatalf("splitUA(default) = %q %q %q %v", pre, ver, suf, ok)
	}
	if _, v, s, ok := splitUA("copilot/1.2.3"); !ok || v != "1.2.3" || s != "" {
		t.Fatalf("bare UA: %q %q %v", v, s, ok)
	}
	for _, ua := range []string{"", "curl/8.0", "copilot/v1.2.3 x", "copilot/1.2 x", "copilot/1.2.3-beta x", "Copilot/1.2.3"} {
		if _, _, _, ok := splitUA(ua); ok {
			t.Errorf("splitUA(%q) accepted", ua)
		}
	}
}

func TestAcceptClientVersion(t *testing.T) {
	for _, c := range []struct {
		v, cur string
		ok     bool
	}{
		{"1.0.124", "1.0.123", true},
		{"1.1.0", "1.0.123", true},
		{"1.0.123", "1.0.123", false}, // not newer
		{"1.0.122", "1.0.123", false}, // older
		{"2.0.0", "1.0.123", false},   // other major
		{"0.9.0", "1.0.123", false},
		{"1.0.124-3", "1.0.123", false},
		{"1.0.122-1.unstable.r5", "1.0.123", false},
		{"v1.0.124", "1.0.123", false},
		{"1.0", "1.0.123", false},
		{"1.0.124.1", "1.0.123", false},
		{"", "1.0.123", false},
		{"latest", "1.0.123", false},
		{"1.0. 124", "1.0.123", false},
		{"1.0.124", "garbage", false},
	} {
		if got := acceptClientVersion(c.v, c.cur); got != c.ok {
			t.Errorf("acceptClientVersion(%q, %q) = %v", c.v, c.cur, got)
		}
	}
}

func TestClientVersionTick(t *testing.T) {
	reg := newFakeRegistry(t)
	dir := t.TempDir()
	logs := captureLogs(t)
	c := newClientIdent(autoCfg(reg.srv.URL+"/", dir))
	if !c.auto || c.cur.Load().source != clientSrcDefault || c.userAgent() != defUserAgent {
		t.Fatalf("start: %+v auto=%v", *c.cur.Load(), c.auto)
	}
	ctx := context.Background()
	want := func(ver, src string) {
		t.Helper()
		cur := c.cur.Load()
		if cur.version != ver || cur.source != src || cur.ua != "copilot/"+ver+" (client/github/cli linux v24.16.0) term/unknown" {
			t.Fatalf("now %+v, want %s from %s", *cur, ver, src)
		}
	}

	// refused: nothing changes, nothing is stored
	for _, v := range []string{"1.0.124-3", "1.0.122-1.unstable.r9", "2.0.0", "1.0.100", "1.0.123", "v1.0.200", "nope"} {
		reg.latest(v)
		c.tick(ctx)
		want("1.0.123", clientSrcDefault)
	}
	if _, err := os.Stat(filepath.Join(dir, clientVerFile)); !os.IsNotExist(err) {
		t.Fatalf("a refused version was stored: %v", err)
	}
	if l := logs(); strings.Contains(l, `event="client version"`) || strings.Contains(l, "failed") {
		t.Fatalf("refused versions logged: %q", l)
	}

	reg.latest("1.0.125")
	c.tick(ctx)
	want("1.0.125", clientSrcAuto)
	if l := logs(); !strings.Contains(l, `event="client version" old=1.0.123 new=1.0.125 source=auto`) {
		t.Fatalf("change not logged: %q", l)
	}
	if got := readClientVersion(filepath.Join(dir, clientVerFile)); got != "1.0.125" {
		t.Fatalf("stored %q", got)
	}

	// forward only
	reg.latest("1.0.124")
	c.tick(ctx)
	want("1.0.125", clientSrcAuto)

	// failures: logged once each, the version stays
	for _, f := range []struct {
		status int
		body   string
	}{
		{500, "oops"}, {200, "{not json"}, {200, `{"latest":""}`}, {200, `{"latest":"1.0.999","pad":"` + strings.Repeat("x", 70<<10) + `"}`},
	} {
		reg.reply(f.status, f.body)
		c.tick(ctx)
		want("1.0.125", clientSrcAuto)
		if l := logs(); strings.Count(l, `event="client version check failed"`) != 1 {
			t.Fatalf("failure %d %.20q logged as %q", f.status, f.body, l)
		}
	}
	c.registry = "http://127.0.0.1:1" // unreachable
	c.tick(ctx)
	want("1.0.125", clientSrcAuto)
	if l := logs(); !strings.Contains(l, "client version check failed") {
		t.Fatalf("connection failure not logged: %q", l)
	}
}

func TestClientVersionShared(t *testing.T) {
	reg := newFakeRegistry(t)
	dir := t.TempDir()
	file := filepath.Join(dir, clientVerFile)
	captureLogs(t)
	ctx := context.Background()

	// stored versions that fail the checks are ignored at load
	for _, v := range []string{"1.0.100", "1.0.123", "2.0.1", "1.0.130-1", "junk"} {
		os.WriteFile(file, []byte(v+"\n"), 0o600)
		if c := newClientIdent(autoCfg(reg.srv.URL, dir)); c.cur.Load().version != "1.0.123" {
			t.Fatalf("loaded %q from the shared file", v)
		}
	}
	os.Remove(file)

	a := newClientIdent(autoCfg(reg.srv.URL, dir))
	reg.latest("1.0.124")
	a.tick(ctx)
	if a.cur.Load().version != "1.0.124" {
		t.Fatal("a did not learn 1.0.124")
	}

	// a restart, or the second instance, starts with it
	b := newClientIdent(autoCfg(reg.srv.URL, dir))
	if cur := b.cur.Load(); cur.version != "1.0.124" || cur.source != clientSrcShared || !strings.HasPrefix(cur.ua, "copilot/1.0.124 (") {
		t.Fatalf("b starts with %+v", *cur)
	}

	// b learns a later one; a takes it up at its next tick even while the
	// registry it asks still says less
	reg.latest("1.0.126")
	b.tick(ctx)
	reg.latest("1.0.124")
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.126" || cur.source != clientSrcShared {
		t.Fatalf("a after b's update: %+v", *cur)
	}

	// the stored version never goes back
	a.storeShared("1.0.125")
	if got := readClientVersion(file); got != "1.0.126" {
		t.Fatalf("store moved back to %q", got)
	}
	// a garbled file is replaced
	os.WriteFile(file, []byte("garbage"), 0o600)
	a.storeShared("1.0.126")
	if got := readClientVersion(file); got != "1.0.126" {
		t.Fatalf("garbled file kept: %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestClientVersionPinned(t *testing.T) {
	reg := newFakeRegistry(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, clientVerFile), []byte("1.0.200\n"), 0o600)
	captureLogs(t)
	t.Setenv("COMET_NPM_REGISTRY", reg.srv.URL)
	t.Setenv("COMET_SHARED_DIR", dir)
	reg.latest("1.0.300")

	for _, c := range []struct {
		name, ua, auto, src string
	}{
		{"env UA", "copilot/1.0.50 (pinned) term/x", "", clientSrcEnv},
		{"env UA, other shape", "my-client/9", "1", clientSrcEnv},
		{"switched off", "", "0", clientSrcDefault},
	} {
		t.Setenv("COMET_USER_AGENT", c.ua)
		t.Setenv("COMET_CLIENT_AUTOUPDATE", c.auto)
		cfg, err := loadConfig(nil)
		if err != nil {
			t.Fatal(err)
		}
		ci := newClientIdent(cfg)
		ci.tick(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ci.run(ctx, time.Millisecond, time.Millisecond) // returns at once
		wantUA := c.ua
		if wantUA == "" {
			wantUA = defUserAgent
		}
		if ci.auto || ci.userAgent() != wantUA || ci.cur.Load().source != c.src {
			t.Errorf("%s: auto=%v %+v", c.name, ci.auto, *ci.cur.Load())
		}
	}
	if n := reg.hits.Load(); n != 0 {
		t.Fatalf("pinned identities asked the registry %d times", n)
	}

	t.Setenv("COMET_USER_AGENT", "")
	t.Setenv("COMET_CLIENT_AUTOUPDATE", "")
	cfg, _ := loadConfig(nil)
	if !cfg.ClientAutoUpdate || cfg.UserAgentSet || cfg.NPMRegistry != reg.srv.URL {
		t.Fatalf("defaults: %+v", cfg)
	}
	if ci := newClientIdent(cfg); ci.cur.Load().version != "1.0.200" {
		t.Fatalf("default config did not take up the stored version: %+v", *ci.cur.Load())
	}
}

func TestClientVersionRun(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.latest("1.0.124")
	captureLogs(t)
	c := newClientIdent(autoCfg(reg.srv.URL, ""))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.run(ctx, time.Millisecond, time.Millisecond); close(done) }()
	for i := 0; i < 3; i++ {
		select {
		case <-reg.hit:
		case <-time.After(10 * time.Second):
			t.Fatal("no periodic check")
		}
	}
	cancel()
	<-done
	if c.cur.Load().version != "1.0.124" {
		t.Fatalf("run did not apply: %+v", *c.cur.Load())
	}
}

func TestIdentityHeaders(t *testing.T) {
	reg := newFakeRegistry(t)
	t.Setenv("COMET_USER_AGENT", "")
	t.Setenv("COMET_CLIENT_AUTOUPDATE", "")
	t.Setenv("COMET_SHARED_DIR", "")
	t.Setenv("COMET_EDITOR_VERSION", "vscode/9.9.9")
	t.Setenv("COMET_EDITOR_PLUGIN_VERSION", "copilot-chat/9.9.9")
	t.Setenv("COMET_GITHUB_USER_AGENT", "GitHubCopilotChat/9.9.9")
	t.Setenv("COMET_GITHUB_API_VERSION", "2099-01-01")
	t.Setenv("COMET_INTEGRATION_ID", "some-integration")
	t.Setenv("COMET_API_VERSION", "2099-02-02")
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.NPMRegistry = reg.srv.URL })

	// GitHub side: record what reaches the fake's copilot_internal endpoints
	var mu sync.Mutex
	var gh []http.Header
	rec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gh = append(gh, r.Header.Clone())
		mu.Unlock()
		h.f.handle(w, r)
	}))
	defer rec.Close()
	h.s.gh.apiBase = rec.URL

	chat := func() http.Header {
		t.Helper()
		resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"hi"}]}`, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, out)
		}
		r := h.f.requests("/chat/completions")
		return r[len(r)-1].header
	}
	hd := chat()
	for k, v := range map[string]string{"User-Agent": defUserAgent, "Copilot-Integration-Id": "some-integration", "X-Github-Api-Version": "2099-02-02"} {
		if got := hd.Get(k); got != v {
			t.Errorf("copilot %s = %q, want %q", k, got, v)
		}
	}

	// a learned version reaches the next request
	reg.latest("1.0.130")
	h.s.client.tick(context.Background())
	if got := chat().Get("User-Agent"); got != "copilot/1.0.130 (client/github/cli linux v24.16.0) term/unknown" {
		t.Errorf("after update, User-Agent = %q", got)
	}

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/copilot_internal/user", nil)
	req.Header.Set("Authorization", "token gho_aaa")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := h.s.gh.exchangeToken(context.Background(), "gho_aaa"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	seen := gh
	mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("GitHub saw %d requests", len(seen))
	}
	for _, hd := range seen {
		for k, v := range map[string]string{"Editor-Version": "vscode/9.9.9", "Editor-Plugin-Version": "copilot-chat/9.9.9",
			"User-Agent": "GitHubCopilotChat/9.9.9", "X-Github-Api-Version": "2099-01-01"} {
			if got := hd.Get(k); got != v {
				t.Errorf("github %s = %q, want %q", k, got, v)
			}
		}
	}

	// /stats shows the identity in use
	resp, err = http.Get(h.srv.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Client map[string]any `json:"client"`
	}
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Client["version"] != "1.0.130" || st.Client["source"] != "auto" || st.Client["auto_update"] != true ||
		!strings.HasPrefix(fmt.Sprint(st.Client["user_agent"]), "copilot/1.0.130 ") {
		t.Fatalf("/stats client: %v", st.Client)
	}
}

func TestGitHubHeadersDefaults(t *testing.T) {
	h := http.Header{}
	setGitHubHeaders(h, "gho_x", nil)
	if h.Get("Editor-Version") != ghEditorVersion || h.Get("Editor-Plugin-Version") != ghPluginVersion ||
		h.Get("User-Agent") != ghUserAgent || h.Get("X-Github-Api-Version") != ghAPIVersion {
		t.Fatalf("defaults: %v", h)
	}
	t.Setenv("COMET_EDITOR_VERSION", "")
	t.Setenv("COMET_EDITOR_PLUGIN_VERSION", "")
	t.Setenv("COMET_GITHUB_USER_AGENT", "")
	t.Setenv("COMET_GITHUB_API_VERSION", "")
	t.Setenv("COMET_API_VERSION", "")
	cfg, _ := loadConfig(nil)
	if cfg.EditorVersion != ghEditorVersion || cfg.EditorPluginVersion != ghPluginVersion || cfg.GitHubUserAgent != ghUserAgent || cfg.GitHubAPIVersion != ghAPIVersion {
		t.Fatalf("config defaults: %+v", cfg)
	}
	if cfg.APIVersion != "2026-09-21" { // CLI 1.0.123's
		t.Fatalf("Copilot API version default %q", cfg.APIVersion)
	}
}
