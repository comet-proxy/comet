package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestChatStreamPassthroughAndHeaders(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := `{"model":"chat-m","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	resp, out := h.do(t, "/v1/chat/completions", body, map[string]string{"X-Foo": "bar", "Cookie": "c=1"})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	want := "data: {\"a\":1}\n\ndata: {\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"
	if out != want {
		t.Fatalf("stream not passed through verbatim:\n%q\nwant\n%q", out, want)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	reqs := h.f.requests("/chat/completions")
	if len(reqs) != 1 {
		t.Fatalf("got %d upstream requests", len(reqs))
	}
	r := reqs[0]
	if string(r.body) != body {
		t.Fatalf("body modified without edits: %s", r.body)
	}
	hd := r.header
	checks := map[string]string{
		"Authorization":          "Bearer cop-gho_aaa",
		"Copilot-Integration-Id": "copilot-developer-cli",
		"Openai-Intent":          "conversation-agent",
		"X-Initiator":            "user",
		"Accept-Encoding":        "identity",
	}
	for k, v := range checks {
		if got := hd.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	id := hd.Get("X-Request-Id")
	if id == "" || hd.Get("X-Interaction-Id") != id || hd.Get("X-Agent-Task-Id") != id {
		t.Errorf("request ids not aligned: %q %q %q", id, hd.Get("X-Interaction-Id"), hd.Get("X-Agent-Task-Id"))
	}
	for _, k := range []string{"X-Foo", "Cookie"} {
		if hd.Get(k) != "" {
			t.Errorf("client header %s leaked upstream", k)
		}
	}
	if !strings.Contains(h.logs.String(), "in_tok=11") {
		t.Errorf("usage not logged: %s", h.logs.String())
	}
}

func TestClientHeadersWin(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"x"}]}`,
		map[string]string{"X-Request-Id": "rid-1", "X-Initiator": "agent", "OpenAI-Intent": "custom"})
	hd := h.f.requests("/chat/completions")[0].header
	if hd.Get("X-Request-Id") != "rid-1" || hd.Get("X-Interaction-Id") != "rid-1" || hd.Get("X-Initiator") != "agent" || hd.Get("Openai-Intent") != "custom" {
		t.Fatalf("client values not preserved: %v", hd)
	}
}

func TestAgentInitiator(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"x"},{"role":"assistant","tool_calls":[]},{"role":"tool","content":"r"}]}`, nil)
	if got := h.f.requests("/chat/completions")[0].header.Get("X-Initiator"); got != "agent" {
		t.Fatalf("X-Initiator = %q", got)
	}
}

func TestMessagesModelRename(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.loadCatalog(t)
	body := `{"model":"claude-sonnet-4-5-20250929[1m]","max_tokens":10,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	resp, out := h.do(t, "/v1/messages", body, map[string]string{"Authorization": "", "X-Api-Key": "sk-test", "Anthropic-Version": "2023-06-01"})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d %s", resp.StatusCode, out)
	}
	r := h.f.requests("/v1/messages")[0]
	want := strings.Replace(body, "claude-sonnet-4-5-20250929[1m]", "claude-sonnet-4.5", 1)
	if string(r.body) != want {
		t.Fatalf("upstream body\n%s\nwant\n%s", r.body, want)
	}
	if r.header.Get("Anthropic-Version") != "2023-06-01" {
		t.Fatal("anthropic-version not forwarded")
	}
	if r.header.Get("X-Api-Key") != "" {
		t.Fatal("client key forwarded")
	}
}

func TestProtocolMismatch(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.loadCatalog(t)
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"gpt-x","messages":[]}`, nil)
	if resp.StatusCode != 400 || !strings.Contains(out, "/v1/responses") {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	if len(h.f.requests("")) != 0 {
		t.Fatal("request reached upstream")
	}
	resp, out = h.do(t, "/v1/messages", `{"model":"gpt-x","messages":[]}`, nil)
	if resp.StatusCode != 400 || !strings.Contains(out, `"type":"error"`) {
		t.Fatalf("anthropic error shape: %d %s", resp.StatusCode, out)
	}
}

func firstPick(h *harness, sess, model string) *account {
	return h.s.pool.pick(hashStr(sess), model, 1)[0]
}

func TestFailover429AndStickiness(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa", "gho_bbb"}, nil)
	first := firstPick(h, "s1", "chat-m")
	h.f.push("cop-"+first.gh, reply{status: 429, header: map[string]string{"Retry-After": "120"}, body: `{"error":"rl"}`})
	body := `{"model":"chat-m","messages":[{"role":"user","content":"x"}]}`
	resp, _ := h.do(t, "/chat/completions", body, map[string]string{"X-Session-Id": "s1"})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	reqs := h.f.requests("/chat/completions")
	if len(reqs) != 2 || reqs[0].header.Get("Authorization") == reqs[1].header.Get("Authorization") {
		t.Fatalf("expected failover to the other account, got %d requests", len(reqs))
	}
	if first.available(time.Now(), "") {
		t.Fatal("429 account not cooled")
	}
	if d := first.coolRemaining(time.Now(), ""); d < 100*time.Second || d > 121*time.Second {
		t.Fatalf("cooldown %v does not follow Retry-After", d)
	}
	// same session now lands on the other account directly
	h.do(t, "/chat/completions", body, map[string]string{"X-Session-Id": "s1"})
	reqs = h.f.requests("/chat/completions")
	if len(reqs) != 3 || reqs[2].header.Get("Authorization") != reqs[1].header.Get("Authorization") {
		t.Fatal("session did not move to the remaining account")
	}
	// after the cooldown ends it returns home
	first.coolUntil.Store(0)
	if firstPick(h, "s1", "chat-m") != first {
		t.Fatal("session did not return to its original account")
	}
}

func TestBadRequestNotRetried(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa", "gho_bbb"}, nil)
	for _, tk := range []string{"cop-gho_aaa", "cop-gho_bbb"} {
		h.f.push(tk, reply{status: 400, body: `{"error":{"message":"bad"}}`})
	}
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 400 || out != `{"error":{"message":"bad"}}` {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	if n := len(h.f.requests("")); n != 1 {
		t.Fatalf("400 was retried: %d requests", n)
	}
}

func TestQuota402IsModelScoped(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("cop-gho_aaa", reply{status: 402, body: `{"error":"quota"}`})
	resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 402 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	a := h.s.pool.list()[0]
	if !a.available(time.Now(), "") || a.available(time.Now(), "chat-m") {
		t.Fatal("402 should cool only the model")
	}
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 503 with Retry-After, got %d %s", resp.StatusCode, out)
	}
	resp, _ = h.do(t, "/chat/completions", `{"model":"claude-sonnet-4.5","messages":[]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("other model should still work: %d", resp.StatusCode)
	}
}

func TestOAuth401Reexchanges(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("cop-gho_aaa", reply{status: 401, body: `unauthorized`})
	resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if n := h.f.exchanges.Load(); n != 2 {
		t.Fatalf("exchanges = %d, want 2", n)
	}
}

func TestPATUsedDirectly(t *testing.T) {
	h := newHarness(t, []string{"github_pat_xyz"}, nil)
	resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if h.f.exchanges.Load() != 0 || h.f.userCalls.Load() != 1 {
		t.Fatalf("exchanges=%d user=%d", h.f.exchanges.Load(), h.f.userCalls.Load())
	}
	if got := h.f.requests("/chat/completions")[0].header.Get("Authorization"); got != "Bearer github_pat_xyz" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestRejectedCredentialCools(t *testing.T) {
	h := newHarness(t, []string{"gho_bad", "gho_good"}, nil)
	h.f.rejected["gho_bad"] = true
	for i := 0; i < 3; i++ {
		resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, map[string]string{"X-Session-Id": string(rune('a' + i))})
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	for _, a := range h.s.pool.list() {
		if a.gh == "gho_bad" && a.available(time.Now(), "") {
			t.Fatal("rejected account not cooled")
		}
	}
}

func TestNoAccounts(t *testing.T) {
	h := newHarness(t, nil, nil)
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 503 || !strings.Contains(out, "no Copilot accounts configured") {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	r, _ := http.Get(h.srv.URL + "/healthz")
	if r.StatusCode != 503 {
		t.Fatalf("healthz %d", r.StatusCode)
	}
}

func TestAuth(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	resp, _ := h.do(t, "/chat/completions", `{}`, map[string]string{"Authorization": "Bearer nope"})
	if resp.StatusCode != 401 {
		t.Fatalf("wrong key: %d", resp.StatusCode)
	}
	resp, _ = h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, map[string]string{"Authorization": "", "Api-Key": "sk-test"})
	if resp.StatusCode != 200 {
		t.Fatalf("api-key header: %d", resp.StatusCode)
	}
	r, _ := http.Get(h.srv.URL + "/stats")
	if r.StatusCode != 401 {
		t.Fatalf("stats without key: %d", r.StatusCode)
	}
	r, _ = http.Get(h.srv.URL + "/healthz")
	if r.StatusCode != 200 {
		t.Fatalf("healthz %d", r.StatusCode)
	}
}

func TestModelsEndpoint(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	go h.s.maintain(t.Context())
	req, _ := http.NewRequest("GET", h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	m := mustJSON(t, b)
	if data, _ := m["data"].([]any); len(data) != 5 {
		t.Fatalf("models: %s", b)
	}
}

func TestStaleReasoningRetried(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa", "gho_bbb"}, nil)
	h.loadCatalog(t)
	first := firstPick(h, "s", "gpt-x")
	h.f.push("cop-"+first.gh, reply{status: 401, body: `{"error":{"message":"encrypted content does not belong to this connection"}}`})
	body := `{"model":"gpt-x","prompt_cache_key":"k","input":[{"role":"user","content":"hi"},{"type":"reasoning","id":"r1","encrypted_content":"AAAA","summary":[]}]}`
	resp, out := h.do(t, "/v1/responses", body, map[string]string{"X-Session-Id": "s"})
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	reqs := h.f.requests("/responses")
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	if reqs[0].header.Get("Authorization") != reqs[1].header.Get("Authorization") {
		t.Fatal("stale-reasoning retry should stay on the same account")
	}
	if bytes.Contains(reqs[1].body, []byte("encrypted_content")) {
		t.Fatalf("encrypted_content not stripped: %s", reqs[1].body)
	}
	if !first.available(time.Now(), "") {
		t.Fatal("stale reasoning must not cool the account")
	}
}

func TestResponsesCacheKeyInjected(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.do(t, "/responses", `{"model":"gpt-x","input":"hi"}`, nil)
	b := h.f.requests("/responses")[0].body
	m := mustJSON(t, b)
	if k, _ := m["prompt_cache_key"].(string); !strings.HasPrefix(k, "comet-") {
		t.Fatalf("prompt_cache_key not injected: %s", b)
	}
}

func TestResponsesCompactForwarded(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := `{"model":"gpt-x","input":[{"role":"user","content":"hi"}]}`
	h.f.push("cop-gho_aaa", reply{status: 404, body: "404 page not found"})
	resp, out := h.do(t, "/v1/responses/compact", body, nil)
	if resp.StatusCode != 404 || !strings.Contains(out, "404 page not found") {
		t.Fatalf("upstream 404 must pass through: %d %s", resp.StatusCode, out)
	}
	reqs := h.f.requests("/responses/compact")
	if len(reqs) != 1 || string(reqs[0].body) != body {
		t.Fatalf("compact must be forwarded unchanged (no prompt_cache_key): %v", reqs)
	}
	if !strings.Contains(h.logs.String(), "ep=responses_compact") {
		t.Fatal("log ep")
	}
	if len(h.f.requests("/responses")) != 0 {
		t.Fatal("must not hit /responses")
	}
}

func TestKeepalivePing(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.Keepalive = 40 * time.Millisecond })
	h.f.push("cop-gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: 1\n\n", "data: 2\n\n"}, gap: 150 * time.Millisecond})
	_, out := h.do(t, "/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if !strings.HasPrefix(out, "data: 1\n\n: ping\n\n") || !strings.HasSuffix(out, "data: 2\n\n") {
		t.Fatalf("unexpected stream %q", out)
	}
}

func TestIdleTimeout(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.IdleTimeout = 60 * time.Millisecond })
	h.f.push("cop-gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: 1\n\n", "data: 2\n\n"}, gap: 400 * time.Millisecond})
	start := time.Now()
	_, out := h.do(t, "/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if out != "data: 1\n\n" || time.Since(start) > 350*time.Millisecond {
		t.Fatalf("idle stream not cut: %q after %v", out, time.Since(start))
	}
}

func TestClientCancelStopsUpstream(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("cop-gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: 1\n\n", "data: 2\n\n", "data: 3\n\n"}, gap: 200 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", h.srv.URL+"/chat/completions", strings.NewReader(`{"model":"chat-m","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	resp.Body.Read(buf)
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.s.stats.inflight.Load() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("request still in flight after client cancel")
}

func TestCountTokens(t *testing.T) {
	h := newHarness(t, nil, nil)
	resp, out := h.do(t, "/v1/messages/count_tokens", `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello world, this is a test"}]}`, nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(out, `{"input_tokens":`) {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
}

func TestBodyTooLarge(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.MaxBody = 100; c.BodyBudget = 1000 })
	resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"`+strings.Repeat("x", 200)+`"}]}`, nil)
	if resp.StatusCode != 413 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if h.s.bud.inUse() != 0 {
		t.Fatalf("budget leaked: %d", h.s.bud.inUse())
	}
}

func TestBudgetReleased(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	for i := 0; i < 5; i++ {
		h.do(t, "/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	}
	deadline := time.Now().Add(time.Second)
	for h.s.bud.inUse() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := h.s.bud.inUse(); n != 0 {
		t.Fatalf("budget leaked: %d", n)
	}
}

func TestNoTokenLeakInLogsOrStats(t *testing.T) {
	h := newHarness(t, []string{"gho_secretAAAA", "github_pat_secretBBBB"}, nil)
	h.f.rejected["github_pat_secretBBBB"] = true
	h.f.push("cop-gho_secretAAAA", reply{status: 500, body: "boom"})
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	req, _ := http.NewRequest("GET", h.srv.URL+"/stats", nil)
	req.Header.Set("Authorization", "Bearer sk-test")
	resp, _ := http.DefaultClient.Do(req)
	stats, _ := io.ReadAll(resp.Body)
	all := h.logs.String() + string(stats)
	for _, secret := range []string{"secretAAAA", "secretBBBB"} {
		if strings.Contains(all, secret) {
			t.Fatalf("token leaked:\n%s", all)
		}
	}
}

func TestHotReloadKeepsState(t *testing.T) {
	p := newPool()
	p.setTokens([]tokenLine{{token: "gho_a"}, {token: "gho_b"}})
	a := p.list()[0]
	a.cool(time.Now(), time.Hour, "x", "")
	added, removed := p.setTokens([]tokenLine{{token: "gho_a"}, {token: "gho_c"}, {token: "bogus"}})
	if added != 1 || removed != 1 || len(p.list()) != 2 {
		t.Fatalf("added=%d removed=%d n=%d", added, removed, len(p.list()))
	}
	if p.list()[0] != a || a.available(time.Now(), "") {
		t.Fatal("state not preserved")
	}
}

func TestDeviceLogin(t *testing.T) {
	f := newFake(t)
	c := &githubClient{hc: f.srv.Client(), apiBase: f.srv.URL, webBase: f.srv.URL, now: time.Now}
	var out bytes.Buffer
	tok, err := deviceLogin(context.Background(), c, &out, func(time.Duration) {})
	if err != nil || tok != "gho_device" {
		t.Fatalf("tok=%q err=%v", tok, err)
	}
	if !strings.Contains(out.String(), "ABCD-1234") {
		t.Fatalf("user code not printed: %s", out.String())
	}
	path := t.TempDir() + "/sub/tokens"
	if err := appendToken(path, tok, "me"); err != nil {
		t.Fatal(err)
	}
	if err := appendToken(path, tok, "me"); err != nil {
		t.Fatal(err)
	}
	if lines := parseTokensFile(t, path); len(lines) != 1 || lines[0].label != "me" {
		t.Fatalf("tokens file: %+v", lines)
	}
}
