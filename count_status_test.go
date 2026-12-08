package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// The count endpoints answer a body they cannot read as the generate
// endpoints do: 413 too large, 503 + Retry-After when the body budget is
// spent, 400 otherwise, in the entry protocol's shape, logged with that status.
func TestCountReadErrors(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.MaxBody = 1000; c.BodyBudget = 100 })
	cases := []struct {
		name   string
		n      int // Content-Length
		body   func() io.Reader
		status int
		retry  string
	}{
		{"too large", 2000, func() io.Reader { return strings.NewReader(strings.Repeat("x", 2000)) }, 413, ""},
		{"budget", 500, func() io.Reader { return strings.NewReader(strings.Repeat("x", 500)) }, 503, "5"},
		{"read error", 10, func() io.Reader { return failingBody{} }, 400, ""},
	}
	handlers := []struct {
		ep    endpoint
		serve func(http.ResponseWriter, *http.Request)
		shape func(string, int) bool
	}{
		{epCount, h.s.handleCount, func(b string, _ int) bool {
			return strings.HasPrefix(b, `{"type":"error","error":{"type":`)
		}},
		{epGeminiCount, h.s.handleGeminiCount, func(b string, st int) bool {
			code, status := geminiStatus(st)
			return strings.HasPrefix(b, `{"error":{"code":`+strconv.Itoa(code)+`,`) && strings.Contains(b, `"status":"`+status+`"`)
		}},
	}
	for _, hd := range handlers {
		for _, c := range cases {
			before := len(h.logs.String())
			req := httptest.NewRequest("POST", "/count", c.body())
			req.ContentLength = int64(c.n)
			rec := httptest.NewRecorder()
			hd.serve(rec, req)
			out := rec.Body.String()
			if rec.Code != c.status || !hd.shape(out, c.status) {
				t.Fatalf("%s %s: %d %s", hd.ep, c.name, rec.Code, out)
			}
			if got := rec.Header().Get("Retry-After"); got != c.retry {
				t.Fatalf("%s %s: Retry-After %q", hd.ep, c.name, got)
			}
			line := h.logs.String()[before:]
			if !strings.Contains(line, "ep="+hd.ep.String()) || !strings.Contains(line, " status="+strconv.Itoa(c.status)+" ") {
				t.Fatalf("%s %s: log %q", hd.ep, c.name, line)
			}
			if h.s.bud.inUse() != 0 {
				t.Fatalf("%s %s: budget leaked: %d", hd.ep, c.name, h.s.bud.inUse())
			}
		}
	}
}
