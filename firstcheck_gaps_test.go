package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two gaps in the first-time check rule (DESIGN.md 4.1). A token whose first
// check failed for a reason other than a refusal goes on for catalogRetry
// without another check, and its requests still need a credential: that
// GitHub call is a first-time check too. And /copilot_internal/user: one call
// at a time per token not verified, and a 200 there verifies the token.
//
// These tests use only what the code before the fix had, so they can be run
// against it; firstcheck_cred_test.go tests credential's gate directly.

// ghSim plays GitHub like ghGate (firstcheck_test.go), with the answer set by
// the test: status for every call (0 is 200; simDrop drops the connection),
// 401 for refused tokens whatever status says. It holds every call (holdN
// negative) or only the next holdN, until let through; it counts the calls,
// and the calls at once in all and per token.
type ghSim struct {
	srv      *httptest.Server
	holdN    atomic.Int64
	rel      chan struct{} // each value lets one held call through
	done     chan struct{} // closed: nothing is held any more
	doneOnce sync.Once
	status   atomic.Int32

	mu       sync.Mutex
	refused  map[string]bool
	calls    int
	cur, max int
	tokCur   map[string]int
	tokMax   map[string]int
}

const simDrop = -1

func newGHSim(t *testing.T) *ghSim {
	g := &ghSim{rel: make(chan struct{}, 1024), done: make(chan struct{}),
		refused: map[string]bool{}, tokCur: map[string]int{}, tokMax: map[string]int{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.handle))
	t.Cleanup(g.srv.Close)
	return g
}

// newSimHarness is a harness whose GitHub is a ghSim; Copilot stays the fake.
func newSimHarness(t *testing.T, wait time.Duration) (*harness, *ghSim) {
	g := newGHSim(t)
	h := newHarness(t, nil, func(c *Config) { c.GitHubAPI = g.srv.URL })
	setCheckWait(h, wait)
	t.Cleanup(g.open) // runs before the servers wait for handlers held here
	return h, g
}

func (g *ghSim) open() { g.doneOnce.Do(func() { close(g.done) }) }

func (g *ghSim) refuse(tok string) { g.mu.Lock(); g.refused[tok] = true; g.mu.Unlock() }

func (g *ghSim) ncalls() int  { g.mu.Lock(); defer g.mu.Unlock(); return g.calls }
func (g *ghSim) held() int    { g.mu.Lock(); defer g.mu.Unlock(); return g.cur }
func (g *ghSim) maxHeld() int { g.mu.Lock(); defer g.mu.Unlock(); return g.max }

// maxFor is the most calls for tok GitHub has had at once.
func (g *ghSim) maxFor(tok string) int { g.mu.Lock(); defer g.mu.Unlock(); return g.tokMax[tok] }

// holding reports whether the call arriving now is to be held.
func (g *ghSim) holding() bool {
	for {
		n := g.holdN.Load()
		if n <= 0 {
			return n < 0
		}
		if g.holdN.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

func (g *ghSim) handle(w http.ResponseWriter, r *http.Request) {
	gh := strings.TrimPrefix(r.Header.Get("Authorization"), "token ")
	g.mu.Lock()
	g.calls++
	g.cur++
	g.max = max(g.max, g.cur)
	g.tokCur[gh]++
	g.tokMax[gh] = max(g.tokMax[gh], g.tokCur[gh])
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.cur--; g.tokCur[gh]--; g.mu.Unlock() }()
	if g.holding() {
		select {
		case <-g.rel:
		case <-g.done:
		case <-r.Context().Done():
			return
		}
	}
	g.mu.Lock()
	refused := g.refused[gh]
	g.mu.Unlock()
	switch st := int(g.status.Load()); {
	case refused:
		http.Error(w, `{"message":"Bad credentials"}`, 401)
	case st == simDrop:
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	case st != 0:
		http.Error(w, "GitHub is down", st)
	case r.URL.Path == "/copilot_internal/user":
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"login":"octo","copilot_plan":"individual","endpoints":{"api":"https://api.individual.githubcopilot.com"}}`))
	case r.URL.Path == "/copilot_internal/v2/token":
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"token":"cop-` + gh + `","refresh_in":1500,"expires_at":` + itoa(int(time.Now().Add(30*time.Minute).Unix())) + `}`))
	default:
		http.NotFound(w, r)
	}
}

// counted puts a front before h's server that counts the requests come in.
func counted(t *testing.T, h *harness, g *ghSim) (*harness, *atomic.Int32) {
	var n atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h.s.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Cleanup(g.open) // before front.Close waits for handlers held in g
	hf := *h
	hf.srv = front
	return &hf, &n
}

func userAs(h *harness, tok string) checkResult {
	return sendAs(h, http.MethodGet, "/copilot_internal/user", tok, "", map[string]string{"Authorization": "token " + tok})
}

// inWindow reports whether the token's first check failed for a reason other
// than a refusal less than catalogRetry ago: ensureCatalog lets its requests
// go on without another fetch.
func inWindow(h *harness, tok string) bool {
	ca := h.s.clients.get(tok)
	return !ca.verified() && ca.catGood.Load() == 0 && !ca.reject.Load() &&
		time.Since(time.Unix(0, ca.catAt.Load())) < catalogRetry
}

// The ways a first check fails without a refusal: each leaves the token in
// its catalogRetry window, its request answered 502.
var firstCheckFailures = []struct {
	name string
	fail func(t *testing.T, h *harness, g *ghSim, tok string)
}{
	{"5xx", func(t *testing.T, h *harness, g *ghSim, tok string) {
		g.status.Store(502)
		if r := chatAs(h, tok); r.status != 502 {
			t.Fatalf("%s, GitHub answering 502: %d %s", tok, r.status, r.body)
		}
	}},
	{"connection dropped", func(t *testing.T, h *harness, g *ghSim, tok string) {
		g.status.Store(simDrop)
		if r := chatAs(h, tok); r.status != 502 {
			t.Fatalf("%s, GitHub dropping connections: %d %s", tok, r.status, r.body)
		}
	}},
	{"timeout", func(t *testing.T, h *harness, g *ghSim, tok string) {
		// the check's call gets no answer until the client gives up; the
		// next one is answered 502
		g.status.Store(502)
		g.holdN.Store(1)
		old := h.s.gh.hc.Timeout
		h.s.gh.hc.Timeout = 100 * time.Millisecond
		r := chatAs(h, tok)
		h.s.gh.hc.Timeout = old
		if r.status != 502 {
			t.Fatalf("%s, GitHub not answering: %d %s", tok, r.status, r.body)
		}
		if g.holdN.Load() != 0 {
			t.Fatalf("%s: the check's call never reached GitHub", tok)
		}
	}},
}

// While GitHub fails, every new token's first check fails and the token is
// let through for catalogRetry. A flood of requests for many such tokens
// then: at most firstCheckMax GitHub calls at once, the other requests 503
// with Retry-After: 5 after the wait, in their endpoint's shape, logged and
// counted, none reaching GitHub; requests that need no credential pass
// without GitHub; a verified token is served throughout; and once GitHub
// answers again, the next request of a flood token is served.
func TestFirstCheckFailedThenFlood(t *testing.T) {
	// parallel: it counts its own "checks busy" access lines, and no other
	// parallel test makes one (the other first-check tests stay serial)
	t.Parallel()
	for _, how := range firstCheckFailures {
		t.Run(how.name, func(t *testing.T) { floodAfterFailedChecks(t, how.fail) })
	}
}

func floodAfterFailedChecks(t *testing.T, fail func(*testing.T, *harness, *ghSim, string)) {
	const wait = 300 * time.Millisecond
	h, g := newSimHarness(t, wait)
	if r := chatAs(h, "gho_known"); r.status != 200 {
		t.Fatalf("verifying a token: %d %s", r.status, r.body)
	}
	var held, flood []string
	for i := range firstCheckMax {
		held = append(held, "gho_held"+itoa(i))
	}
	for i := range 6 {
		flood = append(flood, []string{"gho_", "ghu_", "github_pat_"}[i%3]+"flood"+itoa(i))
	}
	for _, tok := range append(append([]string{}, held...), flood...) {
		fail(t, h, g, tok)
		if !inWindow(h, tok) {
			t.Fatalf("%s: not in its catalogRetry window after a failed check", tok)
		}
	}
	eventually(t, "GitHub idle", func() bool { return g.held() == 0 })

	// GitHub still failing, and slow: every call is held until let through
	g.status.Store(502)
	g.holdN.Store(-1)
	calls := g.ncalls()
	heldRes := make(chan checkResult, len(held))
	for _, tok := range held {
		go func() { heldRes <- chatAs(h, tok) }()
	}
	eventually(t, "every slot held", func() bool { return g.held() >= firstCheckMax })

	type req struct {
		method, path, tok, body string
		hdr                     map[string]string
		ep, want                string
	}
	const (
		anthropic = `{"type":"error","error":{"type":"overloaded_error","message":"server busy, retry later"}}`
		gemini    = `{"error":{"code":503,"message":"server busy, retry later","status":"UNAVAILABLE"}}`
	)
	var reqs []req
	for _, tok := range flood {
		for range 3 {
			reqs = append(reqs, req{"POST", "/v1/chat/completions", tok, chatReq, nil, "chat", busyOpenAI})
		}
	}
	reqs = append(reqs,
		req{"POST", "/v1/responses", flood[0], `{"model":"gpt-x","input":"hi"}`, nil, "responses", busyOpenAI},
		req{"POST", "/v1/messages", flood[1], `{"model":"claude-sonnet-4.5","messages":[]}`,
			map[string]string{"Authorization": "", "X-Api-Key": flood[1]}, "messages", anthropic},
		req{"POST", "/v1beta/models/gemini-x:generateContent", flood[2], `{"contents":[]}`,
			map[string]string{"Authorization": "", "X-Goog-Api-Key": flood[2]}, "gemini", gemini},
	)
	res := make([]checkResult, len(reqs))
	var answered atomic.Int32
	var wg sync.WaitGroup
	for i, q := range reqs {
		wg.Go(func() {
			res[i] = sendAs(h, q.method, q.path, q.tok, q.body, q.hdr)
			answered.Add(1)
		})
	}
	// the verified token needs no slot, and no GitHub call
	if r := chatAs(h, "gho_known"); r.status != 200 {
		t.Fatalf("verified token during the flood: %d %s", r.status, r.body)
	}
	eventually(t, "every flood request answered, or GitHub calls past the limit", func() bool {
		return int(answered.Load()) == len(reqs) || g.held() > firstCheckMax
	})
	if n := g.maxHeld(); n > firstCheckMax {
		t.Fatalf("%d GitHub calls at once for tokens not verified, want at most %d", n, firstCheckMax)
	}
	wg.Wait()
	want := map[string]uint64{}
	for i, r := range res {
		checkBusy(t, reqs[i].path+" for "+reqs[i].tok, r, reqs[i].want)
		if r.dur < wait {
			t.Fatalf("%s for %s refused after %v, before the %v wait", reqs[i].path, reqs[i].tok, r.dur, wait)
		}
		want[reqs[i].ep+" 503"]++
	}
	if n := g.ncalls(); n != calls+firstCheckMax {
		t.Fatalf("%d GitHub calls, want %d: the refused requests reached GitHub", n, calls+firstCheckMax)
	}
	if n := len(h.s.checks); n != firstCheckMax {
		t.Fatalf("%d slots taken by the held calls, want %d", n, firstCheckMax)
	}
	// requests that do not go to Copilot need no credential: no GitHub call
	for _, q := range []req{
		{"POST", "/v1/messages/count_tokens", flood[3], `{"model":"claude-sonnet-4.5","messages":[]}`,
			map[string]string{"Authorization": "", "X-Api-Key": flood[3]}, "", ""},
		{"POST", "/v1beta/models/gemini-x:countTokens", flood[4], `{"contents":[]}`,
			map[string]string{"Authorization": "", "X-Goog-Api-Key": flood[4]}, "", ""},
		{"GET", "/v1/models", flood[5], "", nil, "", ""},
	} {
		if r := sendAs(h, q.method, q.path, q.tok, q.body, q.hdr); r.status != 200 {
			t.Fatalf("%s %s with every slot taken: %d %s", q.method, q.path, r.status, r.body)
		}
	}
	if n := g.ncalls(); n != calls+firstCheckMax {
		t.Fatalf("%d GitHub calls after requests that need no credential, want %d", n, calls+firstCheckMax)
	}

	g.open() // the held calls are answered 502
	for range held {
		if r := <-heldRes; r.status != 502 {
			t.Fatalf("held request, GitHub answering 502: %d %s", r.status, r.body)
		}
	}
	g.status.Store(0)
	if r := chatAs(h, flood[0]); r.status != 200 {
		t.Fatalf("flood token once GitHub answers: %d %s", r.status, r.body)
	}
	if n := strings.Count(h.logs.String(), `err="first-time token checks busy"`); n != len(reqs) {
		t.Fatalf("%d refusals logged, want %d", n, len(reqs))
	}
	got := h.s.stats.requests.snapshot()
	for k, n := range want {
		if got[k] != n {
			t.Fatalf("%s counted %d times, want %d (all: %v)", k, got[k], n, got)
		}
	}
}

// Many requests at once for one token in its window: one GitHub call at a
// time, holding one slot; the others wait for it holding none. While GitHub
// fails, each asks in turn; once a credential comes, the rest use it.
func TestFirstCheckWindowOneCallPerToken(t *testing.T) {
	h, g := newSimHarness(t, 10*time.Second)
	g.status.Store(502)
	if r := chatAs(h, "gho_same"); r.status != 502 || !inWindow(h, "gho_same") {
		t.Fatalf("first check, GitHub answering 502: %d %s", r.status, r.body)
	}
	g.holdN.Store(-1)
	calls := g.ncalls()
	const n = 12
	res := make([]checkResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { res[i] = chatAs(h, "gho_same") })
	}
	over := func() bool { return g.maxFor("gho_same") > 1 || len(h.s.checks) > 1 }
	eventually(t, "a call held", func() bool { return g.held() == 1 || over() })
	if k := len(h.s.checks); k != 1 || over() {
		t.Fatalf("%d slots taken, %d calls at once for the token; want 1 and 1", k, g.maxFor("gho_same"))
	}
	g.rel <- struct{}{} // answered 502: the next request asks in turn
	eventually(t, "the next call held", func() bool { return g.ncalls() == calls+2 && g.held() == 1 || over() })
	if over() {
		t.Fatalf("%d calls at once for the token, %d slots taken", g.maxFor("gho_same"), len(h.s.checks))
	}
	g.status.Store(0)
	g.rel <- struct{}{} // answered: the credential comes
	wg.Wait()
	var ok, bad int
	for _, r := range res {
		switch r.status {
		case 200:
			ok++
		case 502:
			bad++
		default:
			t.Fatalf("request for the token: %d %s", r.status, r.body)
		}
	}
	if ok != n-1 || bad != 1 {
		t.Fatalf("%d served and %d 502, want %d and 1", ok, bad, n-1)
	}
	if c := g.ncalls(); c != calls+2 {
		t.Fatalf("%d GitHub calls, want 2", c-calls)
	}
	if m := g.maxFor("gho_same"); m != 1 {
		t.Fatalf("%d calls at once for the token, want 1", m)
	}
}

// /copilot_internal/user for a token not verified: however many calls at
// once, one reaches GitHub at a time, holding one slot. While GitHub fails,
// its status goes back to each caller in turn; the first 200 verifies the
// token, and the calls still waiting then go to GitHub at once, each its own,
// holding no slot.
func TestCopilotUserOneCallPerToken(t *testing.T) {
	h, g := newSimHarness(t, 10*time.Second)
	g.status.Store(502)
	g.holdN.Store(-1)
	hf, arrived := counted(t, h, g)
	const n = 10
	res := make([]checkResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { res[i] = userAs(hf, "gho_u") })
	}
	over := func() bool { return g.maxFor("gho_u") > 1 || len(h.s.checks) > 1 }
	eventually(t, "every call in, one at GitHub", func() bool { return arrived.Load() == n && g.held() == 1 || over() })
	for i := range 2 { // GitHub answers 502 twice: still not verified, the next caller asks
		if over() || len(h.s.checks) != 1 {
			t.Fatalf("token not verified: %d calls at once, %d slots taken; want 1 and 1", g.maxFor("gho_u"), len(h.s.checks))
		}
		g.rel <- struct{}{}
		eventually(t, "the next call at GitHub", func() bool { return g.ncalls() == i+2 && g.held() == 1 || over() })
	}
	if over() {
		t.Fatalf("token not verified: %d calls at once, %d slots taken", g.maxFor("gho_u"), len(h.s.checks))
	}
	g.status.Store(0)
	g.rel <- struct{}{}
	eventually(t, "the other calls at GitHub", func() bool { return g.ncalls() == n })
	if k := len(h.s.checks); k != 0 {
		t.Fatalf("%d slots taken by a verified token's calls", k)
	}
	g.open()
	wg.Wait()
	var ok, bad int
	for _, r := range res {
		switch {
		case r.status == 200 && strings.Contains(r.body, `"copilot_plan":"individual"`):
			ok++
		case r.status == 502 && strings.Contains(r.body, "GitHub is down"):
			bad++ // GitHub's own answer, passed through
		default:
			t.Fatalf("call: %d %s", r.status, r.body)
		}
	}
	if ok != n-2 || bad != 2 {
		t.Fatalf("%d 200 and %d 502, want %d and 2", ok, bad, n-2)
	}
	if ca := h.s.clients.get("gho_u"); !ca.verified() || ca.catGood.Load() != 0 || ca.cat.loaded() {
		t.Fatalf("after a 200: verified %v, list fetched %v", ca.verified(), ca.catGood.Load() != 0)
	}
}

// A 200 from /copilot_internal/user verifies the token without a model list:
// it is not evicted while tokens not verified are, its calls take no slot,
// and neither does its first catalog fetch.
func TestCopilotUserVerifies(t *testing.T) {
	const wait = 200 * time.Millisecond
	h, g := newSimHarness(t, wait)
	if r := userAs(h, "gho_u"); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	v, _ := h.s.clients.m.Load("gho_u")
	if ca := v.(*clientAcct); !ca.verified() || ca.catGood.Load() != 0 {
		t.Fatalf("after a 200: verified %v, list fetched %v", ca.verified(), ca.catGood.Load() != 0)
	}
	for i := range 2 * clientAcctMax {
		// stamped as admit stamps them: all newer than gho_u
		h.s.clients.get("gho_newcomer" + itoa(i)).a.lastUsed.Store(time.Now().UnixNano())
	}
	if now, ok := h.s.clients.m.Load("gho_u"); !ok || now != v {
		t.Fatal("the account verified by /copilot_internal/user was evicted before tokens not verified")
	}

	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	calls := g.ncalls()
	if r := userAs(h, "gho_u"); r.status != 200 || g.ncalls() != calls+1 {
		t.Fatalf("verified token, no slot free: %d %s", r.status, r.body)
	}
	if r := chatAs(h, "gho_u"); r.status != 200 || !h.s.clients.get("gho_u").cat.loaded() {
		t.Fatalf("verified token's first catalog fetch, no slot free: %d %s", r.status, r.body)
	}
	r := userAs(h, "gho_other")
	checkBusy(t, "token not verified, no slot free", r, busyOpenAI)
	if r.dur < wait {
		t.Fatalf("refused after %v, before the %v wait", r.dur, wait)
	}
	for range firstCheckMax {
		<-h.s.checks
	}
}

// A 401 from /copilot_internal/user refuses the token as before; the calls
// that waited for it are answered 401 without asking GitHub again, and so is
// the token's next request elsewhere.
func TestCopilotUserRefused(t *testing.T) {
	h, g := newSimHarness(t, 10*time.Second)
	g.refuse("gho_bad")
	g.holdN.Store(-1)
	hf, arrived := counted(t, h, g)
	const n = 8
	res := make([]checkResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { res[i] = userAs(hf, "gho_bad") })
	}
	eventually(t, "every call in, one at GitHub", func() bool { return arrived.Load() == n && g.held() >= 1 })
	if c := g.held(); c != 1 {
		t.Fatalf("%d calls at GitHub at once for a token not verified, want 1", c)
	}
	g.open()
	wg.Wait()
	gh := 0
	for _, r := range res {
		switch {
		case r.status == 401 && strings.Contains(r.body, "Bad credentials"):
			gh++ // GitHub's own answer, passed through
		case r.status == 401 && strings.Contains(r.body, "GitHub rejected the token"):
		default:
			t.Fatalf("call: %d %s", r.status, r.body)
		}
	}
	if c := g.ncalls(); c != 1 || gh != 1 {
		t.Fatalf("%d GitHub calls, %d answers passed through; want 1 and 1", c, gh)
	}
	if ca := h.s.clients.get("gho_bad"); ca.verified() || !ca.reject.Load() {
		t.Fatalf("refused token: verified %v, rejected %v", ca.verified(), ca.reject.Load())
	}
	if r := chatAs(h, "gho_bad"); r.status != 401 || g.ncalls() != 1 {
		t.Fatalf("chat right after: %d, %d GitHub calls", r.status, g.ncalls())
	}
}

// A token verified by /copilot_internal/user and revoked since: the token
// exchange in its first catalog fetch finds it refused, and it is demoted.
func TestCopilotUserVerifiedThenRefused(t *testing.T) {
	h, g := newSimHarness(t, 200*time.Millisecond)
	if r := userAs(h, "gho_rev"); r.status != 200 || !h.s.clients.get("gho_rev").verified() {
		t.Fatalf("first call: %d %s, verified %v", r.status, r.body, h.s.clients.get("gho_rev").verified())
	}
	g.refuse("gho_rev")
	if r := chatAs(h, "gho_rev"); r.status != 401 || !strings.Contains(r.body, "GitHub rejected the token") {
		t.Fatalf("chat after the token was revoked: %d %s", r.status, r.body)
	}
	if ca := h.s.clients.get("gho_rev"); ca.verified() || !ca.reject.Load() {
		t.Fatalf("revoked token: verified %v, rejected %v", ca.verified(), ca.reject.Load())
	}
	calls := g.ncalls()
	if r := userAs(h, "gho_rev"); r.status != 401 || g.ncalls() != calls {
		t.Fatalf("user call right after: %d, %d more GitHub calls", r.status, g.ncalls()-calls)
	}
}

// A token verified by its model list and revoked since: Copilot refuses the
// credential, the token exchange that follows finds the token refused, and
// the account is demoted at once (it used to stay verified until its next
// catalog refresh): its next request's GitHub call is a first-time check,
// refused with 503 when no slot is free and with 401 by GitHub otherwise, and
// it is evicted with the tokens not verified.
func TestExchangeRefusalDemotes(t *testing.T) {
	const wait = 200 * time.Millisecond
	h, g := newSimHarness(t, wait)
	for _, tok := range []string{"gho_known", "gho_rev"} {
		if r := chatAs(h, tok); r.status != 200 || !h.s.clients.get(tok).verified() {
			t.Fatalf("verifying %s: %d %s", tok, r.status, r.body)
		}
	}
	g.refuse("gho_rev")
	h.f.push("gho_rev", reply{status: 401, body: "unauthorized"}) // Copilot refuses the token as Bearer
	if r := chatAs(h, "gho_rev"); r.status != 401 || !strings.Contains(r.body, "GitHub rejected the token") {
		t.Fatalf("chat after the token was revoked: %d %s", r.status, r.body)
	}
	ca := h.s.clients.get("gho_rev")
	if ca.verified() || !ca.reject.Load() {
		t.Fatalf("revoked token: verified %v, rejected %v", ca.verified(), ca.reject.Load())
	}
	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	calls := g.ncalls()
	r := chatAs(h, "gho_rev")
	checkBusy(t, "demoted token, no slot free", r, busyOpenAI)
	if r.dur < wait || g.ncalls() != calls {
		t.Fatalf("refused after %v (wait %v), %d GitHub calls", r.dur, wait, g.ncalls()-calls)
	}
	if r := chatAs(h, "gho_known"); r.status != 200 {
		t.Fatalf("verified token, no slot free: %d %s", r.status, r.body)
	}
	for range firstCheckMax {
		<-h.s.checks
	}
	if r := chatAs(h, "gho_rev"); r.status != 401 || len(h.s.checks) != 0 {
		t.Fatalf("demoted token, slots free: %d %s", r.status, r.body)
	}
	for i := range 2 * clientAcctMax {
		h.s.clients.get("gho_newcomer" + itoa(i)).a.lastUsed.Store(time.Now().UnixNano())
	}
	if _, ok := h.s.clients.m.Load("gho_rev"); ok {
		t.Fatal("the demoted account outlived tokens not verified")
	}
	if _, ok := h.s.clients.m.Load("gho_known"); !ok {
		t.Fatal("a verified account was evicted")
	}
}
