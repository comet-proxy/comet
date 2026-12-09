package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
		"Authorization":          "Bearer gho_aaa",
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
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"x"}]}`,
		map[string]string{"X-Request-Id": "rid-1", "X-Initiator": "agent", "OpenAI-Intent": "custom"})
	hd := h.f.requests("/chat/completions")[0].header
	if hd.Get("X-Request-Id") != "rid-1" || hd.Get("X-Interaction-Id") != "rid-1" || hd.Get("X-Initiator") != "agent" || hd.Get("Openai-Intent") != "custom" {
		t.Fatalf("client values not preserved: %v", hd)
	}
}

func TestAgentInitiator(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"x"},{"role":"assistant","tool_calls":[]},{"role":"tool","content":"r"}]}`, nil)
	if got := h.f.requests("/chat/completions")[0].header.Get("X-Initiator"); got != "agent" {
		t.Fatalf("X-Initiator = %q", got)
	}
}

func TestMessagesModelRename(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := `{"model":"claude-sonnet-4-5-20250929[1m]","max_tokens":10,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	resp, out := h.do(t, "/v1/messages", body, map[string]string{"Authorization": "", "X-Api-Key": "gho_aaa", "Anthropic-Version": "2023-06-01"})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d %s", resp.StatusCode, out)
	}
	r := h.f.requests("/v1/messages")[0]
	// renamed in place: the rest of the old name's span is spaces after the closing quote
	want := strings.Replace(body, `"claude-sonnet-4-5-20250929[1m]"`, `"claude-sonnet-4.5"`+strings.Repeat(" ", 13), 1)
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
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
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

func TestUpstream429Forwarded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 429, header: map[string]string{"Retry-After": "120"}, body: `{"error":"rl"}`})
	body := `{"model":"chat-m","messages":[{"role":"user","content":"x"}]}`
	resp, out := h.do(t, "/chat/completions", body, nil)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "120" || out != `{"error":"rl"}` {
		t.Fatalf("got %d %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 1 {
		t.Fatalf("429 was retried: %d requests", n)
	}
	// no local cooldown: the next request goes upstream again
	if resp, _ := h.do(t, "/chat/completions", body, nil); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestBadRequestNotRetried(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 400, body: `{"error":{"message":"bad"}}`})
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 400 || out != `{"error":{"message":"bad"}}` {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 1 {
		t.Fatalf("400 was retried: %d requests", n)
	}
}

func TestQuota402Forwarded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 402, body: `{"error":"quota"}`})
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 402 || out != `{"error":"quota"}` {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	if resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// An OAuth token is used as is first; when Copilot refuses it the token is
// exchanged, and an exchanged token that gets a 401 is exchanged again.
func TestOAuth401SwitchesToExchange(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 401, body: `unauthorized`})
	auths := func() string {
		var got []string
		for _, r := range h.f.requests("/chat/completions") {
			got = append(got, strings.TrimPrefix(r.header.Get("Authorization"), "Bearer "))
		}
		return strings.Join(got, ",")
	}
	for range 2 {
		if resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil); resp.StatusCode != 200 {
			t.Fatalf("status %d %s", resp.StatusCode, out)
		}
	}
	if got := auths(); got != "gho_aaa,cop-gho_aaa,cop-gho_aaa" || h.f.exchanges.Load() != 1 {
		t.Fatalf("bearers %s, exchanges %d", got, h.f.exchanges.Load())
	}
	h.f.push("cop-gho_aaa", reply{status: 401, body: `expired`})
	if resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil); resp.StatusCode != 200 || h.f.exchanges.Load() != 2 {
		t.Fatalf("status %d, exchanges %d", resp.StatusCode, h.f.exchanges.Load())
	}
}

func TestPATUsedDirectly(t *testing.T) {
	t.Parallel()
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

func TestRejectedTokenIs401(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_bad"}, nil)
	h.f.rejected["gho_bad"] = true
	// the second and third requests come within catalogRetry of the first
	for _, path := range []string{"/chat/completions", "/v1/messages", "/v1/responses"} {
		resp, out := h.do(t, path, `{"model":"chat-m","messages":[]}`, nil)
		if resp.StatusCode != 401 || !strings.Contains(out, "GitHub rejected the token") {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, out)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer gho_bad")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("/v1/models right after a rejection: %d", resp.StatusCode)
	}
	if n := len(h.f.requests("/chat/completions")); n != 0 {
		t.Fatalf("a rejected token reached Copilot: %d requests", n)
	}
}

// The GitHub CLI's gho_ token is refused by the exchange but works as Bearer:
// it is never exchanged.
func TestGitHubCLITokenUsedDirectly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_cli"}, nil)
	h.f.noExch["gho_cli"] = true
	for range 2 {
		resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d %s", resp.StatusCode, out)
		}
	}
	reqs := h.f.requests("/chat/completions")
	if len(reqs) != 2 || reqs[1].header.Get("Authorization") != "Bearer gho_cli" {
		t.Fatalf("upstream requests %d, auth %q", len(reqs), reqs[len(reqs)-1].header.Get("Authorization"))
	}
	if n, u := h.f.exchanges.Load(), h.f.userCalls.Load(); n != 0 || u != 1 {
		t.Fatalf("exchanges = %d, user calls = %d; want 0 and 1", n, u)
	}
}

func TestEachClientUsesOwnToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	for _, tk := range []string{"gho_aaa", "ghu_bbb", "gho_aaa"} {
		resp, _ := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, map[string]string{"Authorization": "Bearer " + tk})
		if resp.StatusCode != 200 {
			t.Fatalf("%s: status %d", tk, resp.StatusCode)
		}
	}
	reqs := h.f.requests("/chat/completions")
	var got []string
	for _, r := range reqs {
		got = append(got, r.header.Get("Authorization"))
	}
	if strings.Join(got, ",") != "Bearer gho_aaa,Bearer ghu_bbb,Bearer gho_aaa" {
		t.Fatalf("upstream credentials %v", got)
	}
	if n, u := h.f.exchanges.Load(), h.f.userCalls.Load(); n != 0 || u != 2 {
		t.Fatalf("exchanges = %d, user calls = %d; want 0 and 2 (one per token, then cached)", n, u)
	}
}

func TestNoGitHubToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, nil)
	for _, hdr := range []map[string]string{
		{"Authorization": ""},
		{"Authorization": "Bearer sk-not-a-github-token"},
	} {
		resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, hdr)
		if resp.StatusCode != 401 || !strings.Contains(out, "GitHub token") {
			t.Fatalf("%v: %d %s", hdr, resp.StatusCode, out)
		}
	}
	if n := len(h.f.requests("")); n != 0 {
		t.Fatalf("%d upstream requests", n)
	}
	r, _ := http.Get(h.srv.URL + "/healthz")
	if r.StatusCode != 200 {
		t.Fatalf("healthz %d", r.StatusCode)
	}
}

func TestTokenHeaders(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	for _, hdr := range []map[string]string{
		{"Authorization": "bearer gho_aaa"},
		{"Authorization": "", "Api-Key": "gho_aaa"},
		{"Authorization": "", "X-Api-Key": "gho_aaa"},
		{"Authorization": "Bearer gho_aaa", "X-Api-Key": "placeholder"}, // the GitHub token is found among several
	} {
		resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, hdr)
		if resp.StatusCode != 200 {
			t.Fatalf("%v: %d %s", hdr, resp.StatusCode, out)
		}
	}
	r, _ := http.Get(h.srv.URL + "/stats")
	if r.StatusCode != 200 {
		t.Fatalf("stats: %d", r.StatusCode)
	}
}

func TestModelsEndpoint(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	go h.s.maintain(t.Context())
	req, _ := http.NewRequest("GET", h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer gho_aaa")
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
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 401, body: `{"error":{"message":"encrypted content does not belong to this connection"}}`})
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
}

func TestResponsesCacheKeyInjected(t *testing.T) {
	t.Parallel()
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
	h.f.push("gho_aaa", reply{status: 404, body: "404 page not found"})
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
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: 1\n\n", "data: 2\n\ndata: [DONE]\n\n"}, gap: 150 * time.Millisecond})
	_, out := h.do(t, "/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if !strings.HasPrefix(out, "data: 1\n\n: ping\n\n") || !strings.HasSuffix(out, "data: 2\n\ndata: [DONE]\n\n") {
		t.Fatalf("unexpected stream %q", out)
	}
}

// A stream cut by the idle timeout ends with the protocol's error event.
func TestIdleTimeout(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.IdleTimeout = 60 * time.Millisecond })
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: 1\n\n", "data: 2\n\n"}, gap: 400 * time.Millisecond})
	start := time.Now()
	_, out := h.do(t, "/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	want := "data: 1\n\n" + `data: {"error":{"message":"upstream stream ended early (idle timeout)","type":"api_error","code":"504"}}` + "\n\n"
	if out != want || time.Since(start) > 350*time.Millisecond {
		t.Fatalf("idle stream not cut: %q after %v", out, time.Since(start))
	}
}

func TestClientCancelStopsUpstream(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: 1\n\n", "data: 2\n\n", "data: 3\n\n"}, gap: 200 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", h.srv.URL+"/chat/completions", strings.NewReader(`{"model":"chat-m","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer gho_aaa")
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
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	resp, out := h.do(t, "/v1/messages/count_tokens", `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello world, this is a test"}]}`, nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(out, `{"input_tokens":`) {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
}

func TestBodyTooLarge(t *testing.T) {
	t.Parallel()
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
	h.f.push("gho_secretAAAA", reply{status: 500, body: "boom"})
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, map[string]string{"Authorization": "Bearer github_pat_secretBBBB"})
	resp, _ := http.Get(h.srv.URL + "/stats")
	stats, _ := io.ReadAll(resp.Body)
	all := h.logs.String() + string(stats)
	for _, secret := range []string{"secretAAAA", "secretBBBB"} {
		if strings.Contains(all, secret) {
			t.Fatalf("token leaked:\n%s", all)
		}
	}
}

func TestClientAccountCache(t *testing.T) {
	var c clientAccounts
	if c.get("sk-x") != nil {
		t.Fatal("a non-GitHub key made an account")
	}
	a := c.get("gho_a")
	if c.get("gho_a") != a || c.get("gho_b") == a {
		t.Fatal("one account per token")
	}
	for i := 0; i < clientAcctMax+10; i++ {
		c.get("gho_" + itoa(i))
	}
	if n := c.count(); n > clientAcctMax {
		t.Fatalf("cache grew to %d", n)
	}
	busy := c.get("gho_busy")
	busy.a.inflight.Add(1)
	c.sweep(time.Now().Add(2 * clientIdle))
	if c.count() != 1 || c.get("gho_busy") != busy {
		t.Fatalf("sweep left %d accounts, or dropped one in use", c.count())
	}
}

func TestChatChoicesMerged(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	split := `{"choices":[{"finish_reason":"tool_calls","message":{"content":"ok","role":"assistant"}},{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`
	h.f.push("gho_aaa", reply{status: 200, body: split}, reply{status: 200, body: split})
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 200 || strings.Count(out, `"message"`) != 1 || !strings.Contains(out, `"tool_calls":[{"id":"t1"`) || resp.ContentLength != int64(len(out)) {
		t.Fatalf("not merged (%d, length %d): %s", resp.StatusCode, resp.ContentLength, out)
	}
	_, out = h.do(t, "/chat/completions", `{"model":"chat-m","messages":[],"n":2}`, nil)
	if out != split {
		t.Fatalf("n=2 answer changed: %s", out)
	}
}

// A second instance on the same shared directory starts warm: it neither
// asks GitHub for a credential nor fetches the model list. Files hold no
// plaintext token, and a credential Copilot rejects is removed.
func TestSharedCacheAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	shared := func(c *Config) { c.SharedDir = dir }
	h1 := newHarness(t, []string{"gho_shared"}, shared)
	if resp, out := h1.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil); resp.StatusCode != 200 {
		t.Fatalf("first instance: %d %s", resp.StatusCode, out)
	}
	h2 := newHarness(t, []string{"gho_shared"}, shared)
	if resp, out := h2.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil); resp.StatusCode != 200 {
		t.Fatalf("second instance: %d %s", resp.StatusCode, out)
	}
	if u, m, e := h2.f.userCalls.Load(), h2.f.modelGets.Load(), h2.f.exchanges.Load(); u+m+e != 0 {
		t.Fatalf("second instance asked upstream: user %d, models %d, exchanges %d", u, m, e)
	}
	acct := func() []os.DirEntry {
		var out []os.DirEntry
		all, _ := os.ReadDir(dir)
		for _, d := range all {
			if strings.HasSuffix(d.Name(), ".acct") {
				out = append(out, d)
			}
		}
		return out
	}
	ents := acct()
	if len(ents) != 1 {
		t.Fatalf("%d entries in the shared dir", len(ents))
	}
	b, _ := os.ReadFile(filepath.Join(dir, ents[0].Name()))
	if bytes.Contains(b, []byte("gho_shared")) || bytes.Contains(b, []byte("chat-m")) || strings.Contains(ents[0].Name(), "gho_") {
		t.Fatal("shared file is not sealed")
	}
	// another token cannot open it
	if _, ok := (&sharedCache{dir: dir}).load("gho_other"); ok {
		t.Fatal("opened with another token")
	}
	h2.s.gh.shared.remove("gho_shared")
	if len(acct()) != 0 {
		t.Fatal("not removed")
	}
}

func TestCopilotUserPassthrough(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.rejected["gho_bad"] = true
	get := func(path, auth string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, c := range []struct{ path, auth string }{
		{"/copilot_internal/user", "token gho_aaa"},
		{"/v1/copilot_internal/user", "Bearer gho_aaa"},
	} {
		if st, body := get(c.path, c.auth); st != 200 || !strings.Contains(body, `"copilot_plan":"individual"`) {
			t.Fatalf("%s %s: %d %s", c.path, c.auth, st, body)
		}
	}
	for range 2 { // the second one is answered without asking GitHub
		if st, _ := get("/copilot_internal/user", "token gho_bad"); st != 401 {
			t.Fatalf("GitHub's 401 not passed through: %d", st)
		}
	}
	if st, _ := get("/copilot_internal/user", ""); st != 401 {
		t.Fatalf("no token: %d", st)
	}
	if n := h.f.userCalls.Load(); n != 3 {
		t.Fatalf("user calls %d, want 3", n)
	}
}

// A token Copilot takes only through the exchange still gets its model list,
// and the refused credential leaves the shared cache.
func TestModels401SwitchesToExchange(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, []string{"gho_vsc"}, func(c *Config) { c.SharedDir = dir })
	h.f.noDirect["gho_vsc"] = true
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer gho_vsc")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"chat-m"`) || h.f.exchanges.Load() != 1 {
		t.Fatalf("%d, exchanges %d: %s", resp.StatusCode, h.f.exchanges.Load(), b)
	}
	e, ok := h.s.gh.shared.load("gho_vsc")
	if !ok || e.Bearer != "cop-gho_vsc" || !e.Exchanged {
		t.Fatalf("shared entry %+v", e)
	}
	// a later 401 on the exchanged credential drops the shared copy too
	ca := h.s.clients.get("gho_vsc")
	ca.a.reauth(h.s.gh)
	if _, ok := h.s.gh.shared.load("gho_vsc"); ok {
		t.Fatal("refused credential kept in the shared cache")
	}
}
