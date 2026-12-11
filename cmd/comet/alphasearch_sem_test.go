package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// POST /v1/alpha/search runs under COMET_MAX_CONCURRENCY and is counted like
// the other POST endpoints (DESIGN.md 6.5, 12.3).

// With every slot taken the search is refused at once, before its body is
// read or anything is searched: 503 with Retry-After: 1, in the endpoint's
// error shape. Once a slot is free it is served again.
func TestAlphaSearchConcurrencyLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.MaxConc = 2 })
	body := alphaBody(200)
	h.f.push("gho_aaa", reply{status: 200, body: searchResp})
	if rec := alphaServe(h, strings.NewReader(body), int64(len(body))); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	for range cap(h.s.sem) {
		h.s.sem <- struct{}{}
	}
	rec := alphaServe(h, strings.NewReader(body), int64(len(body)))
	checkAlphaError(t, rec, 503, "too many concurrent requests")
	if ra := rec.Header().Get("Retry-After"); ra != "1" {
		t.Errorf("Retry-After %q, want 1", ra)
	}
	if n := len(h.f.requests("/responses")); n != 1 {
		t.Errorf("%d searches, want 1: the refused request searched", n)
	}
	waitBudgetZero(t, h.s.bud)
	for range cap(h.s.sem) {
		<-h.s.sem
	}
	h.f.push("gho_aaa", reply{status: 200, body: searchResp})
	if rec := alphaServe(h, strings.NewReader(body), int64(len(body))); rec.Code != 200 {
		t.Fatalf("after the slots came free: %d %s", rec.Code, rec.Body.String())
	}
}

// While the search runs it holds a slot and counts in inflight; afterwards
// both are back, and the answer is counted per status, its refusals too.
func TestAlphaSearchCountedInflight(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
	h.f.push("gho_aaa", reply{status: 200, body: searchResp, delay: 300 * time.Millisecond})
	body := alphaBody(200)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- alphaServe(h, strings.NewReader(body), int64(len(body))) }()
	eventually(t, "the search sent", func() bool { return len(h.f.requests("/responses")) == 1 })
	if n := h.s.stats.inflight.Load(); n != 1 {
		t.Errorf("inflight %d while the search runs, want 1", n)
	}
	if n := len(h.s.sem); n != 1 {
		t.Errorf("%d slots taken while the search runs, want 1", n)
	}
	if rec := <-done; rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if n := h.s.stats.inflight.Load(); n != 0 {
		t.Errorf("inflight %d afterwards", n)
	}
	if n := len(h.s.sem); n != 0 {
		t.Errorf("%d slots taken afterwards", n)
	}
	checkAlphaError(t, alphaServe(h, strings.NewReader("{"), 1), 400, "request body is not JSON")
	got := h.s.stats.requests.snapshot()
	if got["alpha_search 200"] != 1 || got["alpha_search 400"] != 1 {
		t.Fatalf("counted %v, want one alpha_search 200 and one alpha_search 400", got)
	}
}
