package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func streamReq(t *testing.T, h *harness, path, body string, hdr map[string]string) (*http.Response, string, time.Duration) {
	t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gho_aaa")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	headers := time.Since(start)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b), headers
}

func TestEarlyCommitSuccess(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.EarlyCommit = 50 * time.Millisecond; c.Keepalive = 30 * time.Millisecond })
	h.f.push("gho_aaa", reply{status: 200, delay: 200 * time.Millisecond, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: {\"a\":1}\n\n", "data: [DONE]\n\n"}})
	resp, body, hdrAfter := streamReq(t, h, "/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if resp.StatusCode != 200 || hdrAfter > 150*time.Millisecond {
		t.Fatalf("status %d, headers after %v", resp.StatusCode, hdrAfter)
	}
	if !strings.HasPrefix(body, ": ping\n\n") || !strings.Contains(body, `data: {"a":1}`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("body %q", body)
	}
	if h.s.stats.earlyCommits.Load() != 1 {
		t.Fatal("not counted")
	}
	// a fast upstream is not affected
	resp, body, _ = streamReq(t, h, "/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if strings.Contains(body, "ping") || resp.StatusCode != 200 {
		t.Fatalf("fast stream: %q", body)
	}
}

func TestEarlyCommitErrors(t *testing.T) {
	ctxErr := `{"error":{"message":"prompt token count of 200000 exceeds the limit of 128000","code":"model_max_prompt_tokens_exceeded"}}`
	cases := []struct {
		path, body string
		want       []string
	}{
		{"/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, []string{`data: {"error":`, `context_length_exceeded`}},
		{"/v1/messages", `{"model":"claude-sonnet-4.5","stream":true,"max_tokens":5,"messages":[]}`, []string{"event: error\ndata: {\"type\":\"error\"", "prompt is too long"}},
		{"/v1/responses", `{"model":"gpt-x","stream":true,"input":"hi"}`, []string{"event: response.failed\n", `"code":"context_length_exceeded"`}},
		{"/v1beta/models/chat-m:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, []string{`data: {"error":{"code":400`, "input token count"}},
		{"/v1beta/models/chat-m:streamGenerateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, []string{"\n[{\"error\":{\"code\":400", "]"}},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			t.Parallel() // a server each: the cases wait their 100 ms side by side
			h := newHarness(t, []string{"gho_aaa"}, func(cf *Config) { cf.EarlyCommit = 30 * time.Millisecond })
			h.f.push("gho_aaa", reply{status: 400, delay: 100 * time.Millisecond, body: ctxErr})
			resp, body, _ := streamReq(t, h, c.path, c.body, map[string]string{"anthropic-version": "2023-06-01", "x-goog-api-key": "gho_aaa"})
			if resp.StatusCode != 200 {
				t.Fatalf("%s: status %d", c.path, resp.StatusCode)
			}
			for _, w := range c.want {
				if !strings.Contains(body, w) {
					t.Fatalf("%s: want %q in %q", c.path, w, body)
				}
			}
		})
	}
}

// After a commit the request can still be retried: nothing was sent yet.
func TestEarlyCommitRetry(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.EarlyCommit = 30 * time.Millisecond })
	h.f.push("gho_aaa", reply{status: 401, delay: 80 * time.Millisecond, body: `{"error":{"message":"expired"}}`})
	h.f.push("cop-gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{"data: {\"ok\":1}\n\ndata: [DONE]\n\n"}})
	resp, body, _ := streamReq(t, h, "/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `{"ok":1}`) || strings.Contains(body, "error") || len(h.f.requests("/chat/completions")) != 2 {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
}
