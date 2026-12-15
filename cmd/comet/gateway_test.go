package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A synthetic page in the shape of the error page GitHub's frontend sends.
const unicornPage = "<!DOCTYPE html>\n<!--\n\nHello future GitHubber! I bet you're here to remove those nasty inline styles,\n-->\n<html>\n  <head>\n    <title>Unicorn! &middot; GitHub</title>\n  </head>\n  <body>No server is currently available to service your request.</body>\n</html>\n"

func gatewayReply(status int, body string) reply {
	return reply{status: status, header: map[string]string{"Content-Type": "text/html; charset=utf-8"}, body: body}
}

func TestGatewayFailureRetried(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", gatewayReply(504, unicornPage))
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(out, `"hi"`) {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 2 {
		t.Fatalf("%d upstream requests, want 2", n)
	}
	if got := h.s.stats.attempts.snapshot()["gateway_retry"]; got != 1 {
		t.Fatalf("gateway_retry %v", got)
	}
}

func TestGatewayFailureCleanError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, path, body string
		hdr              map[string]string
		status           int
		upBody           string
		want             []string
	}{
		{"chat 504", "/chat/completions", `{"model":"chat-m","messages":[]}`, nil, 504, unicornPage,
			[]string{`{"error":{"message":"GitHub Copilot gateway timeout (HTTP 504 from Copilot's frontend), retried once","type":"api_error","code":"504"}}`}},
		{"messages 504", "/v1/messages", `{"model":"claude-sonnet-4.5","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"anthropic-version": "2023-06-01"}, 504, unicornPage,
			[]string{`{"type":"error","error":{"type":"api_error","message":"GitHub Copilot gateway timeout (HTTP 504 from Copilot's frontend), retried once"}}`}},
		{"responses 502", "/v1/responses", `{"model":"gpt-x","input":"hi"}`, nil, 502, "Bad Gateway",
			[]string{`"message":"GitHub Copilot gateway error (HTTP 502 from Copilot's frontend), retried once"`, `"code":"502"`}},
		{"gemini 504", "/v1beta/models/chat-m:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, map[string]string{"x-goog-api-key": "gho_aaa"}, 504, unicornPage,
			[]string{`{"error":{"code":504,"message":"GitHub Copilot gateway timeout (HTTP 504 from Copilot's frontend), retried once","status":"DEADLINE_EXCEEDED"}}`}},
		{"gemini 503", "/v1beta/models/chat-m:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, map[string]string{"x-goog-api-key": "gho_aaa"}, 503, "Upstream service temporarily unavailable",
			[]string{`"message":"GitHub Copilot service unavailable (HTTP 503 from Copilot's frontend), retried once","status":"UNAVAILABLE"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, []string{"gho_aaa"}, nil)
			h.f.push("gho_aaa", gatewayReply(c.status, c.upBody), gatewayReply(c.status, c.upBody))
			resp, out := h.do(t, c.path, c.body, c.hdr)
			if resp.StatusCode != c.status || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") || strings.Contains(out, "<") {
				t.Fatalf("got %d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Fatalf("want %s in %s", w, out)
				}
			}
			if n := len(h.f.requests("")); n != 2 {
				t.Fatalf("%d upstream requests, want 2", n)
			}
			if !strings.Contains(h.logs.String(), strings.Fields(c.upBody)[0]) {
				t.Fatalf("access log lacks the upstream body:\n%s", h.logs.String())
			}
		})
	}
}

// After an early commit the clean text arrives as the in-stream error event.
func TestGatewayFailureAfterEarlyCommit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.EarlyCommit = 30 * time.Millisecond })
	r := gatewayReply(504, unicornPage)
	r.delay = 60 * time.Millisecond
	h.f.push("gho_aaa", r, r)
	resp, body, _ := streamReq(t, h, "/v1/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "gateway timeout (HTTP 504 from Copilot's frontend), retried once") || strings.Contains(body, "Unicorn") {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
}

// A JSON error is Copilot's own: passed on unchanged and not retried.
func TestGatewayJSONErrorUnchanged(t *testing.T) {
	t.Parallel()
	const js = `{"error":{"message":"model overloaded","code":"unavailable"}}`
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 503, body: js})
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 503 || out != js {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 1 {
		t.Fatalf("%d upstream requests, want 1", n)
	}
}

// A 4xx with a text body is neither retried nor rewritten.
func TestGateway4xxUnaffected(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", gatewayReply(404, "<html>not found</html>"))
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 404 || out != "<html>not found</html>" || len(h.f.requests("/chat/completions")) != 1 {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
}

func TestGatewayRetryLimits(t *testing.T) {
	s := &server{cfg: &Config{ReqTimeout: time.Minute}}
	chat := &reqInfo{ep: epChat}
	ctx := context.Background()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	switch {
	case !s.mayRetryGateway(ctx, chat, time.Second, 29*time.Second):
		t.Fatal("not retried in time")
	case s.mayRetryGateway(ctx, chat, time.Second, 31*time.Second):
		t.Fatal("retried past half the header time")
	case s.mayRetryGateway(ctx, chat, 21*time.Second, 21*time.Second):
		t.Fatal("a slow failure retried")
	case s.mayRetryGateway(gone, chat, 0, 0):
		t.Fatal("retried for a client that is gone")
	case s.mayRetryGateway(ctx, &reqInfo{ep: epImages}, 0, 0):
		t.Fatal("image request retried")
	}
	for _, b := range []string{` {"error":"x"} `, "\uFEFF{\"error\":\"x\"}", `[{"error":{"code":503}}]`} {
		if gatewayFailure(503, []byte(b)) {
			t.Fatalf("gatewayFailure(%q)", b)
		}
	}
	if !gatewayFailure(502, nil) || !gatewayFailure(504, []byte("{oops")) || gatewayFailure(500, []byte(unicornPage)) {
		t.Fatal("gatewayFailure")
	}
	if got := gatewayText(503, false); got != "GitHub Copilot service unavailable (HTTP 503 from Copilot's frontend)" {
		t.Fatal(got)
	}
}

func TestGatewayPause(t *testing.T) {
	ra := func(v string) http.Header { return http.Header{"Retry-After": {v}} }
	for _, c := range []struct {
		h    http.Header
		want time.Duration
	}{
		{ra("1"), time.Second},
		{ra("30"), 2 * time.Second},
		{ra("0"), 0},
		{ra(time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)), 0},
	} {
		if got := gatewayPause(c.h); got != c.want {
			t.Errorf("%v: %v, want %v", c.h, got, c.want)
		}
	}
	for range 20 {
		if got := gatewayPause(nil); got < 300*time.Millisecond || got >= 600*time.Millisecond {
			t.Fatalf("jitter %v", got)
		}
	}
}

// Upstream's Retry-After and request ids reach the client with the clean
// error, and the request id is on the access line.
func TestGatewayFailureHeaders(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	r := gatewayReply(504, unicornPage)
	r.header["Retry-After"] = "0"
	r.header["X-Github-Request-Id"] = "ABCD:1234"
	r.header["X-Request-Id"] = "req-9"
	h.f.push("gho_aaa", r, r)
	resp, out := h.do(t, "/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	if resp.StatusCode != 504 || strings.Contains(out, "<") {
		t.Fatalf("got %d %s", resp.StatusCode, out)
	}
	for k, v := range map[string]string{"Retry-After": "0", "X-Github-Request-Id": "ABCD:1234", "X-Request-Id": "req-9", "Content-Type": "application/json"} {
		if got := resp.Header.Get(k); got != v {
			t.Errorf("%s: %q, want %q", k, got, v)
		}
	}
	eventually(t, "the access line", func() bool { return strings.Contains(h.logs.String(), "gh_req=ABCD:1234") })
}

// A client that leaves during the pause before the retry: no second request.
func TestGatewayNoRetryForGoneClient(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	r := gatewayReply(503, "Upstream service temporarily unavailable")
	r.header["Retry-After"] = "2"
	h.f.push("gho_aaa", r)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+"/chat/completions", strings.NewReader(`{"model":"chat-m","messages":[]}`))
	req.Header.Set("Authorization", "Bearer gho_aaa")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("answered %d", resp.StatusCode)
	}
	eventually(t, "the 499 access line", func() bool { return strings.Contains(h.logs.String(), "status=499") })
	if n := len(h.f.requests("/chat/completions")); n != 1 {
		t.Fatalf("%d upstream requests, want 1", n)
	}
}

// The requests comet makes around a Gemini web search retry the same way.
func TestGatewayFailureSearch(t *testing.T) {
	t.Parallel()
	page := gatewayReply(504, unicornPage)
	answer := sse(`{"choices":[{"index":0,"delta":{"content":"Go 1.25"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	t.Run("follow-up fails twice", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
		h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp}, page, page)
		resp, out := gdo(t, h, searchPath(false), searchBudgetBody, nil)
		if resp.StatusCode != 504 || strings.Contains(out, "<") ||
			!strings.Contains(out, "follow-up request after web search failed: GitHub Copilot gateway timeout (HTTP 504 from Copilot's frontend), retried once") ||
			!strings.Contains(out, "DEADLINE_EXCEEDED") {
			t.Fatalf("%d %.400s", resp.StatusCode, out)
		}
		if got := h.s.stats.attempts.snapshot()["gateway_retry"]; got != 1 {
			t.Fatalf("gateway_retry %v", got)
		}
	})
	t.Run("follow-up then success", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
		h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp}, page, answer)
		resp, out := gdo(t, h, searchPath(false), searchBudgetBody, nil)
		if resp.StatusCode != 200 || !strings.Contains(out, "Go 1.25") || len(h.f.requests("")) != 4 {
			t.Fatalf("%d %d requests %.400s", resp.StatusCode, len(h.f.requests("")), out)
		}
	})
	t.Run("search request then success", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
		h.f.push("gho_aaa", searchCall("call_s1", "a"), page, reply{status: 200, body: bigSearchResp}, answer)
		resp, out := gdo(t, h, searchPath(false), searchBudgetBody, nil)
		if resp.StatusCode != 200 || !strings.Contains(out, "Go 1.25") || len(h.f.requests("")) != 4 {
			t.Fatalf("%d %d requests %.400s", resp.StatusCode, len(h.f.requests("")), out)
		}
		if got := h.s.stats.attempts.snapshot()["gateway_retry"]; got != 1 {
			t.Fatalf("gateway_retry %v", got)
		}
	})
}
