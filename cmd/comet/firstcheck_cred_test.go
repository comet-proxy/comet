package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// credential's own first-time check gate (firstCheck, DESIGN.md 4.1), called
// as the handlers and the background refreshes call it, without admit: a
// GitHub call for a token not verified takes a slot, waiting until the
// deadline its context carries or else checkWait; a background refresh and a
// verified token take none; GitHub's answer verifies or demotes the token.
func TestCredentialFirstCheck(t *testing.T) {
	const wait = 100 * time.Millisecond
	h, g := newSimHarness(t, wait)
	ca := h.s.clients.get("gho_gate")
	a := ca.a
	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	start := time.Now()
	if _, err := a.credential(context.Background(), h.s.gh, false); !errors.Is(err, errCheckBusy) {
		t.Fatalf("token not verified, no slot free: %v, want errCheckBusy", err)
	}
	if d := time.Since(start); d < wait {
		t.Fatalf("refused after %v, before the %v wait", d, wait)
	}
	// a deadline in the context replaces checkWait: one already past means
	// no wait (only a free slot would do)
	if _, err := a.credential(checkBy(context.Background(), time.Now()), h.s.gh, false); !errors.Is(err, errCheckBusy) {
		t.Fatalf("deadline passed, no slot free: %v, want errCheckBusy", err)
	}
	if n := g.ncalls(); n != 0 {
		t.Fatalf("%d GitHub calls for refused checks", n)
	}

	// a background refresh takes no slot; the credential verifies the token
	if _, err := a.credential(inBackground(context.Background()), h.s.gh, false); err != nil {
		t.Fatalf("background, no slot free: %v", err)
	}
	if !ca.verified() || ca.catGood.Load() != 0 || g.ncalls() != 1 {
		t.Fatalf("after a credential: verified %v, list fetched %v, %d GitHub calls", ca.verified(), ca.catGood.Load() != 0, g.ncalls())
	}
	// verified: a request's refresh takes no slot either
	if _, err := a.credential(context.Background(), h.s.gh, true); err != nil || g.ncalls() != 2 {
		t.Fatalf("verified token, no slot free: %v, %d GitHub calls", err, g.ncalls())
	}

	// refused: demoted, and the refusal starts the catalogRetry backoff
	g.refuse("gho_gate")
	if _, err := a.credential(context.Background(), h.s.gh, true); !errors.Is(err, errCredRejected) {
		t.Fatalf("refused token: %v, want errCredRejected", err)
	}
	if ca.verified() || !ca.reject.Load() || !ca.rejectedLately() {
		t.Fatalf("after a refusal: verified %v, rejected %v, lately %v", ca.verified(), ca.reject.Load(), ca.rejectedLately())
	}
	calls := g.ncalls()
	if _, err := a.credential(context.Background(), h.s.gh, true); !errors.Is(err, errCheckBusy) || g.ncalls() != calls {
		t.Fatalf("demoted token, no slot free: %v, %d GitHub calls; want errCheckBusy and none", err, g.ncalls()-calls)
	}
	if n := len(h.s.checks); n != firstCheckMax || a.inflight.Load() != 0 {
		t.Fatalf("%d slots taken, inflight %d after refusals: a slot leaked", n, a.inflight.Load())
	}
	for range firstCheckMax {
		<-h.s.checks
	}

	// with a slot free, the demoted token's call takes it while GitHub
	// answers, and gives it back after
	g.holdN.Store(1)
	done := make(chan error, 1)
	go func() { _, err := a.credential(context.Background(), h.s.gh, true); done <- err }()
	eventually(t, "the call held", func() bool { return g.held() == 1 })
	if n := len(h.s.checks); n != 1 || a.inflight.Load() != 1 {
		t.Fatalf("%d slots taken, inflight %d while GitHub answers; want 1 and 1", n, a.inflight.Load())
	}
	g.rel <- struct{}{}
	if err := <-done; !errors.Is(err, errCredRejected) {
		t.Fatalf("%v, want errCredRejected", err)
	}
	if n := len(h.s.checks); n != 0 || a.inflight.Load() != 0 {
		t.Fatalf("%d slots taken, inflight %d after the call", n, a.inflight.Load())
	}
}

// An account outside the cache (no owner) has no first-time checks, and its
// GitHub answers are recorded nowhere.
func TestCredentialNoOwner(t *testing.T) {
	h, g := newSimHarness(t, time.Minute)
	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	a, _ := newAccount("gho_loose")
	if _, err := a.credential(context.Background(), h.s.gh, false); err != nil || g.ncalls() != 1 {
		t.Fatalf("%v, %d GitHub calls", err, g.ncalls())
	}
	for range firstCheckMax {
		<-h.s.checks
	}
}

// noteVerdict's transitions: a credential or a 200 verifies and clears a
// refusal; a refusal demotes and stamps catAt; other failures change nothing.
func TestNoteVerdict(t *testing.T) {
	var c clientAccounts
	ca := c.get("gho_v")
	ca.noteVerdict(errors.New("GitHub: HTTP 502"))
	if ca.verified() || ca.reject.Load() || ca.catAt.Load() != 0 {
		t.Fatal("a failure that is not a refusal changed the state")
	}
	ca.noteVerdict(nil)
	if !ca.verified() || ca.catGood.Load() != 0 {
		t.Fatal("a 200 did not verify, or pretended a list was fetched")
	}
	ca.noteVerdict(errCredRejected)
	if ca.verified() || !ca.rejectedLately() {
		t.Fatal("a refusal did not demote")
	}
	ca.noteVerdict(context.DeadlineExceeded)
	if ca.verified() || !ca.reject.Load() {
		t.Fatal("a timeout cleared the refusal")
	}
	ca.noteVerdict(nil)
	if !ca.verified() || ca.reject.Load() {
		t.Fatal("a 200 after a refusal did not verify again")
	}
	(*clientAcct)(nil).noteVerdict(errCredRejected) // no owner: nothing to record
}
