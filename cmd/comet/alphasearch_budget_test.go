package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The body of POST /v1/alpha/search is read under the body budget like every
// other request body (DESIGN.md 6.2), with the endpoint's own 1 MiB limit.

// alphaBody is a /v1/alpha/search request of exactly n bytes.
func alphaBody(n int) string {
	const head, tail = `{"id":"sess1","commands":{"search_query":[{"q":"latest go"}]},"input":"`, `"}`
	return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
}

// sampler is a request body that records the most budget in use at any of
// its reads; with fail set it ends in that error instead of io.EOF.
type sampler struct {
	r    io.Reader
	bud  *budget
	max  int64
	fail error
}

func (s *sampler) Read(p []byte) (int, error) {
	s.max = max(s.max, s.bud.inUse())
	n, err := s.r.Read(p)
	if err == io.EOF && s.fail != nil {
		err = s.fail
	}
	return n, err
}

// alphaServe sends body through the handler, with the given Content-Length;
// -1 sends it without one, as a chunked upload arrives.
func alphaServe(h *harness, body io.Reader, length int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", body)
	req.ContentLength = length
	req.Header.Set("Authorization", "Bearer "+h.tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.s.ServeHTTP(rec, req)
	return rec
}

func lengthOf(body string, known bool) int64 {
	if known {
		return int64(len(body))
	}
	return -1
}

// checkAlphaError checks status and message, in the shape this endpoint has
// always answered errors with.
func checkAlphaError(t *testing.T, rec *httptest.ResponseRecorder, status int, msg string) {
	t.Helper()
	var m map[string]map[string]any
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &m) != nil || len(m) != 1 || len(m["error"]) != 2 ||
		m["error"]["message"] != msg || m["error"]["type"] != "invalid_request_error" {
		t.Fatalf("got %d %s, want %d with message %q", rec.Code, rec.Body.String(), status, msg)
	}
}

// The body is charged while it is read, with or without a length, and goes
// back before the search: while the search runs only the search's own
// request is held, and afterwards nothing.
func TestAlphaSearchBodyCharged(t *testing.T) {
	t.Parallel()
	for _, known := range []bool{true, false} {
		t.Run(map[bool]string{true: "length", false: "chunked"}[known], func(t *testing.T) {
			h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
			sp := spyOn(h)
			start := h.s.bud.inUse()
			h.f.push("gho_aaa", reply{status: 200, body: searchResp})
			body := alphaBody(200 << 10)
			src := &sampler{r: strings.NewReader(body), bud: h.s.bud}
			rec := alphaServe(h, src, lengthOf(body, known))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"output":"Go 1.27 is the latest release."`) {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if got := src.max - start; got < int64(len(body)) {
				t.Errorf("budget in use %d while the %d-byte body was read", got, len(body))
			}
			seen := sp.attempts()
			if len(seen) != 1 {
				t.Fatalf("%d upstream requests, want 1", len(seen))
			}
			if s := seen[0]; s.inUse-start < s.length || s.inUse-start >= s.length+int64(len(body)) {
				t.Errorf("budget in use %d while the %d-byte search request was sent: the client's body should be back by then",
					s.inUse-start, s.length)
			}
			waitBudget(t, h.s.bud, start)
		})
	}
}

// Without budget for the body the request is refused before any search,
// as every other request is: 503 with Retry-After: 5, at once when the body
// can never fit, after the usual wait when others hold the budget.
func TestAlphaSearchBodyRefused(t *testing.T) {
	for _, c := range []struct {
		name        string
		known, busy bool
	}{
		{"too small, length", true, false},
		{"too small, chunked", false, false},
		{"busy, length", true, true},
		{"busy, chunked", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			shortSearchWait(t, 50*time.Millisecond)
			max := int64(4 << 10) // below the body, and below the 16 KiB a chunked body starts with
			if c.busy {
				max = 1 << 20
			}
			h := newHarness(t, []string{"gho_aaa"}, func(cfg *Config) { cfg.WebSearch = true; cfg.BodyBudget = max })
			var occupied atomic.Int64
			if c.busy {
				fillBudget(t, h.s.bud, &occupied)
			}
			h.f.push("gho_aaa", reply{status: 200, body: searchResp})
			body := alphaBody(8 << 10)
			rec := alphaServe(h, strings.NewReader(body), lengthOf(body, c.known))
			checkAlphaError(t, rec, 503, "server busy, retry later")
			if ra := rec.Header().Get("Retry-After"); ra != "5" {
				t.Errorf("Retry-After %q, want 5", ra)
			}
			if n := len(h.f.requests("/responses")); n != 0 {
				t.Errorf("%d searches after the refusal", n)
			}
			waitBudget(t, h.s.bud, occupied.Load())
			h.s.bud.release(occupied.Load())
		})
	}
}

// A body that has to wait for budget goes ahead once another request gives
// its reservation back within the wait.
func TestAlphaSearchBodyWaitsForBudget(t *testing.T) {
	shortSearchWait(t, 3*time.Second)
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.BodyBudget = 1 << 20 })
	h.f.push("gho_aaa", reply{status: 200, body: searchResp})
	var occupied atomic.Int64
	fillBudget(t, h.s.bud, &occupied)
	time.AfterFunc(200*time.Millisecond, func() { h.s.bud.release(occupied.Load()) })
	begin := time.Now()
	body := alphaBody(8 << 10)
	rec := alphaServe(h, strings.NewReader(body), int64(len(body)))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if d := time.Since(begin); d < 150*time.Millisecond {
		t.Fatalf("answered after %v: the body did not wait for budget", d)
	}
	waitBudgetZero(t, h.s.bud)
}

// The limit stays 1 MiB; a larger body is 413, a body that cannot be read
// 400, and neither searches or keeps budget.
func TestAlphaSearchBodyErrors(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	for _, c := range []struct {
		name   string
		body   io.Reader
		length int64
		status int
		msg    string
	}{
		{"1 MiB", strings.NewReader(alphaBody(limit)), limit, 200, ""},
		{"1 MiB, chunked", strings.NewReader(alphaBody(limit)), -1, 200, ""},
		{"over 1 MiB", strings.NewReader(alphaBody(limit + 1)), limit + 1, 413, "request body too large"},
		{"over 1 MiB, chunked", strings.NewReader(alphaBody(limit + 1)), -1, 413, "request body too large"},
		{"cut short", strings.NewReader(alphaBody(1000)), 1010, 400, "cannot read request body"},
		{"read error, chunked", &sampler{r: strings.NewReader(alphaBody(1000)), fail: errors.New("connection reset")}, -1, 400, "cannot read request body"},
		{"not JSON", strings.NewReader("{"), 1, 400, "request body is not JSON"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, []string{"gho_aaa"}, func(cfg *Config) { cfg.WebSearch = true })
			if sm, ok := c.body.(*sampler); ok {
				sm.bud = h.s.bud
			}
			h.f.push("gho_aaa", reply{status: 200, body: searchResp})
			rec := alphaServe(h, c.body, c.length)
			searches := len(h.f.requests("/responses"))
			if c.status == 200 {
				if rec.Code != 200 || searches != 1 {
					t.Fatalf("%d after %d searches: %s", rec.Code, searches, rec.Body.String())
				}
			} else {
				checkAlphaError(t, rec, c.status, c.msg)
				if searches != 0 {
					t.Errorf("%d searches after a %d", searches, c.status)
				}
			}
			waitBudgetZero(t, h.s.bud)
		})
	}
}
