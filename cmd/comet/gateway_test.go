package main

import (
	"context"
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
			[]string{`"message":"GitHub Copilot service unavailable (HTTP 503), retried once","status":"UNAVAILABLE"`}},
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
	case !s.mayRetryGateway(ctx, chat, 29*time.Second):
		t.Fatal("not retried in time")
	case s.mayRetryGateway(ctx, chat, 31*time.Second):
		t.Fatal("retried past half the header time")
	case s.mayRetryGateway(gone, chat, 0):
		t.Fatal("retried for a client that is gone")
	case s.mayRetryGateway(ctx, &reqInfo{ep: epImages}, 0):
		t.Fatal("image request retried")
	}
	if gatewayFailure(503, []byte(` {"error":"x"} `)) || !gatewayFailure(502, nil) || !gatewayFailure(504, []byte("{oops")) || gatewayFailure(500, []byte(unicornPage)) {
		t.Fatal("gatewayFailure")
	}
	if got := gatewayText(503, false); got != "GitHub Copilot service unavailable (HTTP 503)" {
		t.Fatal(got)
	}
}
