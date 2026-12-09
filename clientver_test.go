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

// fakeRegistry serves the dist-tags of @github/copilot and, at /identity,
// the published client identity file.
type fakeRegistry struct {
	srv       *httptest.Server
	mu        sync.Mutex
	body      string
	status    int
	idBody    string
	idStatus  int
	hits      atomic.Int32 // dist-tags
	identHits atomic.Int32
	hit       chan struct{}
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{status: 200, idStatus: 404, hit: make(chan struct{}, 16)}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		defer func() {
			select {
			case r.hit <- struct{}{}:
			default:
			}
		}()
		r.mu.Lock()
		st, b := r.status, r.body
		switch q.URL.Path {
		case "/-/package/@github/copilot/dist-tags":
			r.hits.Add(1)
		case "/identity":
			r.identHits.Add(1)
			st, b = r.idStatus, r.idBody
		default:
			st, b = 404, "not found"
		}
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

func (r *fakeRegistry) ident(ver, api, integ string) {
	r.identReply(200, fmt.Sprintf(`{"cli_version":%q,"api_version":%q,"integration_id":%q,"verified_at":"2026-12-09T03:00:00Z"}`, ver, api, integ))
}

func (r *fakeRegistry) identReply(status int, body string) {
	r.mu.Lock()
	r.idStatus, r.idBody = status, body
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
	return &Config{UserAgent: defUserAgent, IntegrationID: defIntegrationID, ClientAutoUpdate: true, NPMRegistry: reg, SharedDir: dir}
}

// identCfg follows the identity file; npm only after clientNPMAfter failures.
func identCfg(reg *fakeRegistry, dir string) *Config {
	return &Config{UserAgent: defUserAgent, APIVersion: defAPIVersion, IntegrationID: defIntegrationID, ClientAutoUpdate: true,
		NPMRegistry: reg.srv.URL, IdentityURL: reg.srv.URL + "/identity", SharedDir: dir}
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
		{"1.0.0130", "1.0.123", false}, // leading zeros: not a version npm publishes
		{"1.00.124", "1.0.123", false},
		{"01.0.124", "1.0.123", false},
		{"1.0.124", "1.0.0123", false},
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
	if _, err := os.Stat(filepath.Join(dir, clientIdentFile)); !os.IsNotExist(err) {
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
	if got := readShared(filepath.Join(dir, clientIdentFile)); got != (sharedIdent{CLIVersion: "1.0.125", Source: sharedFromNPM}) {
		t.Fatalf("stored %+v", got)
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
	file := filepath.Join(dir, clientIdentFile)
	logs := captureLogs(t)
	ctx := context.Background()

	// stored values that fail the checks are ignored at load, and so are
	// npm's (or a file without a source) while the identity file works
	for _, b := range []string{`{"cli_version":"1.0.100","source":"identity"}`, `{"cli_version":"1.0.130","source":"identity"}`,
		`{"cli_version":"2.0.1","api_version":"2026-10-01","source":"identity"}`, `{"cli_version":"1.0.130-1","api_version":"2026-10-01","source":"identity"}`,
		`{"cli_version":"1.0.130","api_version":"2026-13-01","source":"identity"}`, `{"cli_version":"1.0.130","api_version":"2099-01-01","source":"identity"}`,
		`{"cli_version":"1.0.130","source":"npm"}`, `{"cli_version":"1.0.130","api_version":"2026-10-01"}`, "junk", "1.0.130\n",
		`{"cli_version":"1.0.130","api_version":"2026-10-01","source":"identity","pad":"` + strings.Repeat("x", clientFileMax) + `"}`} {
		os.WriteFile(file, []byte(b), 0o600)
		c := newClientIdent(identCfg(reg, dir))
		if cur := c.cur.Load(); cur.version != "1.0.123" || cur.apiVer != defAPIVersion {
			t.Fatalf("loaded %+v from %.40q", *cur, b)
		}
	}

	// a sibling whose identity checks work never takes npm's version
	os.WriteFile(file, []byte(`{"cli_version":"1.0.150","source":"npm"}`), 0o600)
	s := newClientIdent(identCfg(reg, dir))
	reg.ident("1.0.124", "2026-10-01", defIntegrationID)
	s.tick(ctx)
	if cur := s.cur.Load(); cur.version != "1.0.124" || cur.source != clientSrcIdentity {
		t.Fatalf("took npm's shared version: %+v", *cur)
	}
	os.Remove(file)

	a := newClientIdent(identCfg(reg, dir))
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.124" || cur.apiVer != "2026-10-01" {
		t.Fatalf("a did not learn the identity: %+v", *cur)
	}
	idShared := func(ver, api string) sharedIdent { return sharedIdent{ver, api, sharedFromIdentity} }
	if got := readShared(file); got != idShared("1.0.124", "2026-10-01") {
		t.Fatalf("stored %+v", got)
	}

	// a restart, or the second instance, starts with both
	b := newClientIdent(identCfg(reg, dir))
	if cur := b.cur.Load(); cur.version != "1.0.124" || cur.source != clientSrcShared || !strings.HasPrefix(cur.ua, "copilot/1.0.124 (") ||
		cur.apiVer != "2026-10-01" || cur.apiSource != clientSrcShared {
		t.Fatalf("b starts with %+v", *cur)
	}

	// b learns a later one; a, which cannot reach the file, takes it up
	reg.ident("1.0.126", "2026-11-02", defIntegrationID)
	b.tick(ctx)
	reg.identReply(500, "down")
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.126" || cur.source != clientSrcShared || cur.apiVer != "2026-11-02" || cur.apiSource != clientSrcShared {
		t.Fatalf("a after b's update: %+v", *cur)
	}

	// the file rolls back: b follows and stores the file's values as they
	// are; a, which still cannot reach the file, follows the shared rollback;
	// a restart starts with them
	reg.ident("1.0.124", "2026-10-01", defIntegrationID)
	b.tick(ctx)
	if cur := b.cur.Load(); cur.version != "1.0.124" || cur.source != clientSrcIdentity || cur.apiVer != "2026-10-01" || cur.apiSource != clientSrcIdentity {
		t.Fatalf("b after the rollback: %+v", *cur)
	}
	if got := readShared(file); got != idShared("1.0.124", "2026-10-01") {
		t.Fatalf("rollback stored %+v", got)
	}
	reg.identReply(500, "down")
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.124" || cur.source != clientSrcShared || cur.apiVer != "2026-10-01" || cur.apiSource != clientSrcShared {
		t.Fatalf("a after the shared rollback: %+v", *cur)
	}
	if cur := newClientIdent(identCfg(reg, dir)).cur.Load(); cur.version != "1.0.124" || cur.apiVer != "2026-10-01" {
		t.Fatalf("restart after the rollback: %+v", *cur)
	}
	// b, which applied the file's values itself, keeps them as the file's on
	// a failed check: the shared file, unchanged, is not taken up again
	b.tick(ctx)
	if cur := b.cur.Load(); cur.version != "1.0.124" || cur.source != clientSrcIdentity || cur.apiSource != clientSrcIdentity {
		t.Fatalf("b on a failed check: %+v", *cur)
	}

	// npm only after clientNPMAfter failed checks in a row; its version never
	// replaces the identity file's in the shared file
	reg.latest("1.0.127")
	reg.hits.Store(0)
	for i := 3; i < clientNPMAfter; i++ { // a has failed twice
		a.tick(ctx)
	}
	if n := reg.hits.Load(); n != 0 {
		t.Fatalf("npm asked after %d failures", clientNPMAfter-1)
	}
	a.tick(ctx)
	if cur := a.cur.Load(); reg.hits.Load() != 1 || cur.version != "1.0.127" || cur.source != clientSrcAuto || cur.apiVer != "2026-10-01" {
		t.Fatalf("after npm fallback (%d asks): %+v", reg.hits.Load(), *cur)
	}
	if got := readShared(file); got != idShared("1.0.124", "2026-10-01") {
		t.Fatalf("npm over the identity file's values: %+v", got)
	}
	a.tick(ctx) // the same again: nothing changes back and forth
	if cur := a.cur.Load(); cur.version != "1.0.127" || cur.source != clientSrcAuto {
		t.Fatalf("second fallback tick: %+v", *cur)
	}
	// npm fails too: the unchanged shared file does not take a back to the
	// identity file's 1.0.124 (to be undone by npm the next day)
	reg.reply(502, "npm down")
	logs()
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.127" || cur.source != clientSrcAuto {
		t.Fatalf("fallback tick with npm down: %+v", *cur)
	}
	if l := logs(); strings.Contains(l, `event="client version"`) || strings.Contains(l, `event="api version"`) {
		t.Fatalf("fallback tick with npm down logged a change: %q", l)
	}
	// a sibling's rollback still changes the shared file, and is followed
	os.WriteFile(file, []byte(`{"cli_version":"1.0.125","api_version":"2026-10-01","source":"identity"}`), 0o600)
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.125" || cur.source != clientSrcShared || cur.apiVer != "2026-10-01" {
		t.Fatalf("fallback instance and a shared rollback: %+v", *cur)
	}

	// an instance in npm fallback takes npm's version from the shared file
	// (forward only); one with the identity file off does from the start
	os.WriteFile(file, []byte(`{"cli_version":"1.0.129","source":"npm"}`), 0o600)
	reg.reply(502, "npm down")
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.129" || cur.source != clientSrcShared || cur.apiVer != "2026-10-01" {
		t.Fatalf("fallback instance and npm's shared version: %+v", *cur)
	}
	os.WriteFile(file, []byte(`{"cli_version":"1.0.128","source":"npm"}`), 0o600)
	a.tick(ctx)
	if cur := a.cur.Load(); cur.version != "1.0.129" {
		t.Fatalf("npm's shared version took a back: %+v", *cur)
	}
	if cur := newClientIdent(autoCfg(reg.srv.URL, dir)).cur.Load(); cur.version != "1.0.128" || cur.source != clientSrcShared {
		t.Fatalf("identity file off: %+v", *cur)
	}

	// npm's version only moves forward over npm's, never over the identity
	// file's; invalid values never win; a garbled file is replaced
	npm := func(v string) sharedIdent { return sharedIdent{CLIVersion: v, Source: sharedFromNPM} }
	a.storeShared(npm("1.0.127"))
	a.storeShared(npm("v9.9.9"))
	a.storeShared(npm("1.0.0129"))
	if got := readShared(file); got != npm("1.0.128") {
		t.Fatalf("npm merge: %+v", got)
	}
	a.storeShared(npm("1.0.130"))
	if got := readShared(file); got != npm("1.0.130") {
		t.Fatalf("npm forward: %+v", got)
	}
	a.storeShared(idShared("1.0.124", "2026-10-01"))
	a.storeShared(npm("1.0.140"))
	if got := readShared(file); got != idShared("1.0.124", "2026-10-01") {
		t.Fatalf("npm over the identity file's values: %+v", got)
	}
	os.WriteFile(file, []byte("garbage"), 0o600)
	a.storeShared(npm("1.0.126"))
	if got := readShared(file); got != npm("1.0.126") {
		t.Fatalf("garbled file kept: %+v", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestClientVersionPinned(t *testing.T) {
	reg := newFakeRegistry(t)
	dir := t.TempDir()
	captureLogs(t)
	t.Setenv("COMET_NPM_REGISTRY", reg.srv.URL)
	t.Setenv("COMET_SHARED_DIR", dir)
	t.Setenv("COMET_INTEGRATION_ID", "")
	reg.latest("1.0.301")
	reg.ident("1.0.300", "2026-11-30", defIntegrationID)
	const pinUA, pinAPI = "copilot/1.0.50 (pinned) term/x", "2026-01-01"
	learnedUA := "copilot/1.0.300 (client/github/cli linux v24.16.0) term/unknown"

	for _, c := range []struct {
		name                 string
		ua, api, auto, ident string // env; ident "off" or the fake's file
		wantUA, uaSrc        string
		wantAPI, apiSrc      string
		auto2                bool  // checks run
		identHits, npmHits   int32 // per tick
	}{
		{"UA pinned: the API version still follows", pinUA, "", "", "", pinUA, clientSrcEnv, "2026-11-30", clientSrcIdentity, true, 1, 0},
		{"API pinned: the UA still follows", "", pinAPI, "", "", learnedUA, clientSrcIdentity, pinAPI, clientSrcEnv, true, 1, 0},
		{"both pinned", pinUA, pinAPI, "", "", pinUA, clientSrcEnv, pinAPI, clientSrcEnv, false, 0, 0},
		{"other UA shape and API pinned", "my-client/9", pinAPI, "1", "", "my-client/9", clientSrcEnv, pinAPI, clientSrcEnv, false, 0, 0},
		{"switched off", "", "", "0", "", defUserAgent, clientSrcDefault, defAPIVersion, clientSrcDefault, false, 0, 0},
		{"UA pinned, identity file off: nothing can change", pinUA, "", "", "off", pinUA, clientSrcEnv, defAPIVersion, clientSrcDefault, false, 0, 0},
		{"identity file off: npm moves the UA only", "", "", "", "off", "copilot/1.0.301 (client/github/cli linux v24.16.0) term/unknown", clientSrcAuto, defAPIVersion, clientSrcDefault, true, 0, 1},
	} {
		os.Remove(filepath.Join(dir, clientIdentFile))
		reg.hits.Store(0)
		reg.identHits.Store(0)
		t.Setenv("COMET_USER_AGENT", c.ua)
		t.Setenv("COMET_API_VERSION", c.api)
		t.Setenv("COMET_CLIENT_AUTOUPDATE", c.auto)
		ident := reg.srv.URL + "/identity"
		if c.ident == "off" {
			ident = "off"
		}
		t.Setenv("COMET_CLIENT_IDENTITY_URL", ident)
		cfg, err := loadConfig(nil)
		if err != nil {
			t.Fatal(err)
		}
		ci := newClientIdent(cfg)
		ci.tick(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ci.run(ctx, time.Millisecond, time.Millisecond) // returns at once
		cur := ci.cur.Load()
		if ci.auto != c.auto2 || cur.ua != c.wantUA || cur.source != c.uaSrc || cur.apiVer != c.wantAPI || cur.apiSource != c.apiSrc {
			t.Errorf("%s: auto=%v %+v", c.name, ci.auto, *cur)
		}
		if ih, nh := reg.identHits.Load(), reg.hits.Load(); ih != c.identHits || nh != c.npmHits {
			t.Errorf("%s: identity asked %d times, npm %d", c.name, ih, nh)
		}
		// a pinned value is never stored for the other instance
		if got := readShared(filepath.Join(dir, clientIdentFile)); got.CLIVersion == "1.0.50" || got.APIVersion == pinAPI {
			t.Errorf("%s: pinned value stored: %+v", c.name, got)
		}
	}

	// a custom integration id is another client: no auto-update at all
	t.Setenv("COMET_USER_AGENT", "")
	t.Setenv("COMET_API_VERSION", "")
	t.Setenv("COMET_CLIENT_AUTOUPDATE", "")
	t.Setenv("COMET_CLIENT_IDENTITY_URL", reg.srv.URL+"/identity")
	t.Setenv("COMET_INTEGRATION_ID", "my-integration")
	os.WriteFile(filepath.Join(dir, clientIdentFile), []byte(`{"cli_version":"1.0.200","api_version":"2026-10-10","source":"identity"}`), 0o600)
	reg.hits.Store(0)
	reg.identHits.Store(0)
	logs := captureLogs(t)
	cfg, _ := loadConfig(nil)
	ci := newClientIdent(cfg)
	ci.tick(context.Background())
	if cur := ci.cur.Load(); ci.auto || cur.ua != defUserAgent || cur.source != clientSrcDefault || cur.apiVer != defAPIVersion ||
		cur.apiSource != clientSrcDefault || reg.hits.Load()+reg.identHits.Load() != 0 || logs() != "" {
		t.Fatalf("custom integration id: auto=%v %+v, %d+%d asks", ci.auto, *cur, reg.identHits.Load(), reg.hits.Load())
	}
	t.Setenv("COMET_INTEGRATION_ID", "")
	os.Remove(filepath.Join(dir, clientIdentFile))

	os.Unsetenv("COMET_CLIENT_IDENTITY_URL")
	cfg, _ = loadConfig(nil)
	if !cfg.ClientAutoUpdate || cfg.UserAgentSet || cfg.APIVersionSet || cfg.NPMRegistry != reg.srv.URL || cfg.IdentityURL != defIdentityURL {
		t.Fatalf("defaults: %+v", cfg)
	}
	for _, v := range []string{"", " off ", "OFF"} {
		t.Setenv("COMET_CLIENT_IDENTITY_URL", v)
		if cfg, _ := loadConfig(nil); cfg.IdentityURL != "" {
			t.Fatalf("COMET_CLIENT_IDENTITY_URL=%q gives %q", v, cfg.IdentityURL)
		}
	}
	os.WriteFile(filepath.Join(dir, clientIdentFile), []byte(`{"cli_version":"1.0.200","api_version":"2026-10-10","source":"identity"}`), 0o600)
	if cur := newClientIdent(cfg).cur.Load(); cur.version != "1.0.200" || cur.apiVer != "2026-10-10" {
		t.Fatalf("default config did not take up the stored identity: %+v", *cur)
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
	t.Setenv("COMET_CLIENT_IDENTITY_URL", "off")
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

	// a custom integration id turns the auto-update off (learned values
	// reaching requests: TestIdentityHeadersAtomic)
	reg.latest("1.0.130")
	h.s.client.tick(context.Background())
	if got := chat().Get("User-Agent"); got != defUserAgent || reg.hits.Load() != 0 {
		t.Errorf("custom integration id: User-Agent = %q, npm asked %d times", got, reg.hits.Load())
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
	if st.Client["version"] != "1.0.123" || st.Client["source"] != "default" || st.Client["auto_update"] != false ||
		st.Client["user_agent"] != defUserAgent ||
		st.Client["api_version"] != "2099-02-02" || st.Client["api_source"] != "env" {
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

// An identity's API version, published or stored: a real YYYY-MM-DD not
// dated ahead (apiVerAhead's margin); older than the one in use is fine (a
// rollback).
func TestAPIVersionCheck(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	c := &clientIdent{base: "1.0.123", now: func() time.Time { return now }}
	for _, x := range []struct {
		v  string
		ok bool
	}{
		{"2026-10-01", true},
		{"2026-12-11", true}, // within the margin
		{"2026-12-12", false},
		{"2027-01-01", false},
		{"2026-09-20", true},
		{"2026-02-30", false},
		{"2026-13-01", false},
		{"2026-9-30", false},
		{"2026-09-3", false},
		{"2026/10/01", false},
		{"+026-10-01", false},
		{"2026-10-01T00:00:00Z", false},
		{" 2026-10-01", false},
		{"", false},
	} {
		if err := c.checkIdent("1.0.130", x.v); (err == nil) != x.ok {
			t.Errorf("checkIdent(1.0.130, %q) = %v", x.v, err)
		}
	}
}

func TestClientIdentityFile(t *testing.T) {
	reg := newFakeRegistry(t)
	logs := captureLogs(t)
	ctx := context.Background()
	reg.latest("1.0.140")
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	fresh := func() *clientIdent {
		c := newClientIdent(identCfg(reg, ""))
		c.now = func() time.Time { return now }
		return c
	}
	id := func(ver, api, integ string) string {
		return fmt.Sprintf(`{"cli_version":%q,"api_version":%q,"integration_id":%q,"verified_at":"2026-12-09T03:00:00Z"}`, ver, api, integ)
	}
	const integ = defIntegrationID
	for _, c := range []struct {
		name      string
		status    int
		body      string
		ver, api  string // after the tick
		src, aSrc string
		log       string // in the log
		failed    bool   // logged as a failed check
	}{
		{"both newer", 200, id("1.0.130", "2026-11-01", integ), "1.0.130", "2026-11-01", clientSrcIdentity, clientSrcIdentity, `event="api version" old=2026-09-21 new=2026-11-01 source=identity`, false},
		{"version newer only", 200, id("1.0.130", "2026-09-21", integ), "1.0.130", defAPIVersion, clientSrcIdentity, clientSrcIdentity, `event="client version" old=1.0.123 new=1.0.130 source=identity`, false},
		{"API version newer only", 200, id("1.0.123", "2026-11-01", integ), "1.0.123", "2026-11-01", clientSrcIdentity, clientSrcIdentity, "", false},
		{"below the built-in: the built-in", 200, id("1.0.100", "2026-01-01", integ), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "", false},
		{"the version below the built-in: logged as default", 200, id("1.0.100", "2026-11-01", integ), "1.0.123", "2026-11-01", clientSrcDefault, clientSrcIdentity, `event="api version" old=2026-09-21 new=2026-11-01 source=identity`, false},
		{"extra fields are ignored", 200, `{"cli_version":"1.0.130","api_version":"2026-11-01","integration_id":"copilot-developer-cli","package_sha512":"x","verified_at":"2026-12-09T03:00:00Z"}`, "1.0.130", "2026-11-01", clientSrcIdentity, clientSrcIdentity, "", false},
		{"changed integration id", 200, id("1.0.130", "2026-11-01", "copilot-next"), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, `integration_id=copilot-next cli_version=1.0.130 api_version=2026-11-01 built_in=copilot-developer-cli`, false},
		{"changed integration id, bad values", 200, id("x", "y", "copilot-next"), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, `integration_id=copilot-next cli_version=x`, false},
		{"bad date", 200, id("1.0.130", "2026-02-30", integ), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "bad api_version", true},
		{"future date", 200, id("1.0.130", "2026-12-25", integ), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "in the future", true},
		{"other major", 200, id("2.0.0", "2026-11-01", integ), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "another major", true},
		{"pre-release", 200, id("1.0.130-1", "2026-11-01", integ), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "bad cli_version", true},
		{"leading zero", 200, id("1.0.0130", "2026-11-01", integ), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "bad cli_version", true},
		{"no integration id", 200, id("1.0.130", "2026-11-01", ""), "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "no integration_id", true},
		{"bad JSON", 200, `{"cli_version":`, "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "not JSON", true},
		{"oversized", 200, `{"cli_version":"1.0.130","api_version":"2026-11-01","integration_id":"copilot-developer-cli","pad":"` + strings.Repeat("x", clientCheckMax) + `"}`, "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "too large", true},
		{"not found", 404, "", "1.0.123", defAPIVersion, clientSrcDefault, clientSrcDefault, "HTTP 404", true},
	} {
		reg.identReply(c.status, c.body)
		reg.hits.Store(0)
		ci := fresh()
		logs()
		ci.tick(ctx)
		cur := ci.cur.Load()
		if cur.version != c.ver || cur.apiVer != c.api || cur.source != c.src || cur.apiSource != c.aSrc ||
			cur.ua != "copilot/"+c.ver+" (client/github/cli linux v24.16.0) term/unknown" {
			t.Errorf("%s: %+v", c.name, *cur)
		}
		if n := reg.hits.Load(); n != 0 {
			t.Errorf("%s: npm asked after one failure", c.name)
		}
		l := logs()
		if !strings.Contains(l, c.log) {
			t.Errorf("%s: log %q lacks %q", c.name, l, c.log)
		}
		if failed := strings.Contains(l, `event="client identity check failed"`); failed != c.failed {
			t.Errorf("%s: logged as failed: %v: %q", c.name, failed, l)
		}
	}

	// the file is authoritative: an older one rolls back, also over npm's
	ci := fresh()
	reg.ident("1.0.131", "2026-11-02", integ)
	ci.tick(ctx)
	reg.ident("1.0.130", "2026-11-01", integ)
	ci.tick(ctx)
	if cur := ci.cur.Load(); cur.version != "1.0.130" || cur.apiVer != "2026-11-01" || cur.source != clientSrcIdentity {
		t.Fatalf("no rollback: %+v", *cur)
	}
	reg.ident("1.0.100", "2026-01-01", integ)
	ci.tick(ctx)
	if cur := ci.cur.Load(); cur.ua != defUserAgent || cur.source != clientSrcDefault || cur.apiVer != defAPIVersion || cur.apiSource != clientSrcDefault {
		t.Fatalf("rolled back below the built-in: %+v", *cur)
	}

	// npm only after clientNPMAfter failed checks in a row; a success in
	// between starts the count again
	reg.identReply(500, "x")
	reg.reply(502, "x")
	reg.hits.Store(0)
	ci = fresh()
	failN := func(n int) {
		for i := 0; i < n; i++ {
			ci.tick(ctx)
		}
	}
	failN(clientNPMAfter - 1)
	reg.ident("1.0.124", "2026-10-01", integ)
	ci.tick(ctx)
	reg.identReply(500, "x")
	failN(clientNPMAfter - 1)
	if n := reg.hits.Load(); n != 0 {
		t.Fatalf("npm asked %d times before %d failures in a row", n, clientNPMAfter)
	}
	logs()
	ci.tick(ctx) // both down: nothing changes, both logged
	if cur := ci.cur.Load(); cur.version != "1.0.124" || cur.apiVer != "2026-10-01" || reg.hits.Load() != 1 {
		t.Fatalf("both down: %+v, npm asked %d", *cur, reg.hits.Load())
	}
	l := logs()
	if !strings.Contains(l, fmt.Sprintf(`event="client identity check failed" error="%s/identity: HTTP 500" failures=%d fallback=npm`, reg.srv.URL, clientNPMAfter)) ||
		!strings.Contains(l, "client version check failed") {
		t.Fatalf("both down logged as %q", l)
	}
	reg.latest("1.0.140")
	ci.tick(ctx)
	if cur := ci.cur.Load(); cur.version != "1.0.140" || cur.source != clientSrcAuto || cur.apiVer != "2026-10-01" {
		t.Fatalf("npm fallback: %+v", *cur)
	}
	reg.ident("1.0.131", "2026-11-02", integ) // back: the file wins over npm
	ci.tick(ctx)
	if cur := ci.cur.Load(); cur.version != "1.0.131" || cur.source != clientSrcIdentity || ci.identFails != 0 {
		t.Fatalf("file back: %+v, %d failures", *cur, ci.identFails)
	}

	// the other-integration warning: once per process, remote values clipped
	ci = fresh()
	long := strings.Repeat("z", 500)
	reg.ident(long, "2026-11-01", "copilot-"+long)
	logs()
	ci.tick(ctx)
	ci.tick(ctx)
	l = logs()
	if strings.Count(l, "integration id needs a comet release") != 1 || strings.Contains(l, strings.Repeat("z", 100)) {
		t.Fatalf("other integration logged as %q", l)
	}

	// a stale file is followed and logged once, until a fresh one comes
	stale := func(at string) {
		reg.identReply(200, fmt.Sprintf(`{"cli_version":"1.0.130","api_version":"2026-11-01","integration_id":%q,"verified_at":%q}`, integ, at))
	}
	ci = fresh()
	logs()
	stale("2026-11-17T00:00:00Z") // 22 days
	ci.tick(ctx)
	ci.tick(ctx)
	if l := logs(); strings.Count(l, `event="client identity is stale`) != 1 || !strings.Contains(l, "verified_at=2026-11-17T00:00:00Z") ||
		ci.cur.Load().version != "1.0.130" {
		t.Fatalf("stale: %q %+v", l, *ci.cur.Load())
	}
	stale("2026-11-19T00:00:00Z") // 20 days
	ci.tick(ctx)
	stale("")
	ci.tick(ctx)
	ci.tick(ctx)
	if l := logs(); strings.Count(l, `event="client identity is stale`) != 1 || !strings.Contains(l, `verified_at=""`) {
		t.Fatalf("fresh, then no verified_at: %q", l)
	}
}

// A request takes the UA and the API version of one identity, never one of
// each, while identities change under it.
func TestIdentityHeadersAtomic(t *testing.T) {
	reg := newFakeRegistry(t)
	captureLogs(t)
	t.Setenv("COMET_USER_AGENT", "")
	t.Setenv("COMET_API_VERSION", "")
	t.Setenv("COMET_CLIENT_AUTOUPDATE", "")
	t.Setenv("COMET_SHARED_DIR", "")
	t.Setenv("COMET_INTEGRATION_ID", "")
	t.Setenv("COMET_CLIENT_IDENTITY_URL", reg.srv.URL+"/identity")
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.NPMRegistry = reg.srv.URL })

	// learned values reach Copilot requests and the model list
	reg.ident("1.0.150", "2026-11-15", defIntegrationID)
	h.s.client.tick(context.Background())
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	r := h.f.requests("/chat/completions")
	for _, hd := range []http.Header{r[len(r)-1].header, h.s.catalogHeaders(&upstreamCred{bearer: "x"})} {
		if hd.Get("User-Agent") != "copilot/1.0.150 (client/github/cli linux v24.16.0) term/unknown" || hd.Get("X-Github-Api-Version") != "2026-11-15" ||
			hd.Get("Copilot-Integration-Id") != defIntegrationID {
			t.Fatalf("headers: %v", hd)
		}
	}
	resp, err := http.Get(h.srv.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Client map[string]any `json:"client"`
	}
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Client["api_version"] != "2026-11-15" || st.Client["api_source"] != "identity" || st.Client["source"] != "identity" {
		t.Fatalf("/stats client: %v", st.Client)
	}

	// pairs: 1.0.(150+i) goes with day i of December
	c := h.s.client
	pair := func(ua string) string {
		_, v, _, _ := splitUA(ua)
		p, _ := parseVersion(v)
		if p[2] == 150 {
			return "2026-11-15"
		}
		return fmt.Sprintf("2026-12-%02d", p[2]-150)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Int32
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				hd := h.s.buildHeaders(http.Header{}, &upstreamCred{bearer: "x"}, &reqInfo{ep: epChat, requestID: "r"})
				if ua := hd.Get("User-Agent"); hd.Get("X-Github-Api-Version") != pair(ua) {
					bad.Add(1)
				}
			}
		}()
	}
	for i := 1; i <= 9; i++ {
		c.update(func(nu *clientUA) {
			c.follow(nu, fmt.Sprintf("1.0.%d", 150+i), fmt.Sprintf("2026-12-%02d", i), clientSrcIdentity)
		})
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if n := bad.Load(); n > 0 {
		t.Fatalf("%d requests mixed two identities", n)
	}
	if cur := c.cur.Load(); cur.version != "1.0.159" || cur.apiVer != "2026-12-09" {
		t.Fatalf("end: %+v", *cur)
	}
}
