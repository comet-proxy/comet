package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A token GitHub refused stays refused when a later catalog fetch fails for
// another reason (GitHub down): a failure is no verdict. It used to clear
// reject, so a background refresh during an outage made a revoked account
// verified again: no first-time check for its GitHub calls, and evicted last.
func TestFailedRefreshKeepsRefusal(t *testing.T) {
	h, g := newSimHarness(t, 200*time.Millisecond)
	const tok = "gho_rev"
	if r := chatAs(h, tok); r.status != 200 || !h.s.clients.get(tok).verified() {
		t.Fatalf("verifying %s: %d %s", tok, r.status, r.body)
	}
	g.refuse(tok)
	h.f.push(tok, reply{status: 401, body: "unauthorized"}) // Copilot refuses the token as Bearer
	if r := chatAs(h, tok); r.status != 401 || !strings.Contains(r.body, "GitHub rejected the token") {
		t.Fatalf("chat after the token was revoked: %d %s", r.status, r.body)
	}
	ca := h.s.clients.get(tok)
	if ca.verified() || !ca.reject.Load() {
		t.Fatalf("revoked token: verified %v, rejected %v", ca.verified(), ca.reject.Load())
	}

	// GitHub goes down; the refusal is no longer what it answers
	g.mu.Lock()
	delete(g.refused, tok)
	g.mu.Unlock()
	g.status.Store(502)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	calls := g.ncalls()
	if err := h.s.loadCatalog(inBackground(ctx), ca); err == nil {
		t.Fatal("catalog refresh with GitHub answering 502: no error")
	}
	if g.ncalls() == calls {
		t.Fatal("the refresh did not ask GitHub")
	}
	if ca.verified() || !ca.reject.Load() {
		t.Fatalf("after a failed refresh: verified %v, rejected %v; want still refused", ca.verified(), ca.reject.Load())
	}

	// GitHub accepts the token again: the refusal goes
	g.status.Store(0)
	if err := h.s.loadCatalog(inBackground(ctx), ca); err != nil {
		t.Fatalf("catalog refresh with GitHub back: %v", err)
	}
	if !ca.verified() || ca.reject.Load() {
		t.Fatalf("after GitHub accepted the token: verified %v, rejected %v", ca.verified(), ca.reject.Load())
	}
}
