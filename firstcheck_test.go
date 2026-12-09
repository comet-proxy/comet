package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// First-time checks of new tokens: at most firstCheckMax reach GitHub at
// once, the rest wait checkWait and then get 503 (DESIGN.md 4.1).

// ghGate plays GitHub (copilot_internal/user and the token exchange) and can
// hold every call until it is let through, counting the calls held at once.
type ghGate struct {
	srv      *httptest.Server
	hold     atomic.Bool   // hold calls until let through
	rel      chan struct{} // each value lets one held call through
	done     chan struct{} // closed: everything goes through
	doneOnce sync.Once
	calls    atomic.Int32

	mu       sync.Mutex
	cur, max int
}

func newGHGate(t *testing.T) *ghGate {
	g := &ghGate{rel: make(chan struct{}, 1024), done: make(chan struct{})}
	g.srv = httptest.NewServer(http.HandlerFunc(g.handle))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *ghGate) open() { g.doneOnce.Do(func() { close(g.done) }) }

func (g *ghGate) held() int    { g.mu.Lock(); defer g.mu.Unlock(); return g.cur }
func (g *ghGate) maxHeld() int { g.mu.Lock(); defer g.mu.Unlock(); return g.max }
func (g *ghGate) ncalls() int  { return int(g.calls.Load()) }

func (g *ghGate) handle(w http.ResponseWriter, r *http.Request) {
	gh := strings.TrimPrefix(r.Header.Get("Authorization"), "token ")
	g.calls.Add(1)
	g.mu.Lock()
	g.cur++
	g.max = max(g.max, g.cur)
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.cur--; g.mu.Unlock() }()
	if g.hold.Load() {
		select {
		case <-g.rel:
		case <-g.done:
		case <-r.Context().Done():
			return
		}
	}
	switch r.URL.Path {
	case "/copilot_internal/user":
		fmt.Fprint(w, `{"login":"octo","copilot_plan":"individual","endpoints":{"api":"https://api.individual.githubcopilot.com"}}`)
	case "/copilot_internal/v2/token":
		fmt.Fprintf(w, `{"token":"cop-%s","refresh_in":1500,"expires_at":%d}`, gh, time.Now().Add(30*time.Minute).Unix())
	default:
		http.NotFound(w, r)
	}
}

// setCheckWait sets h's wait for a slot, before its first request; the
// global firstCheckWait stays as it is, so tests that use it may run in
// parallel.
func setCheckWait(h *harness, d time.Duration) {
	h.s.checkWait = d
	h.s.gh.checkWait = d
}

// newCheckHarness is a harness whose GitHub is a gate; Copilot stays the fake.
func newCheckHarness(t *testing.T, wait time.Duration) (*harness, *ghGate) {
	g := newGHGate(t)
	h := newHarness(t, nil, func(c *Config) { c.GitHubAPI = g.srv.URL })
	setCheckWait(h, wait)
	t.Cleanup(g.open) // runs before the server waits for handlers held in the gate
	return h, g
}

type checkResult struct {
	status int
	retry  string
	body   string
	dur    time.Duration
	err    error
}

const chatReq = `{"model":"chat-m","messages":[]}`

func sendAs(h *harness, method, path, tok, body string, hdr map[string]string) checkResult {
	start := time.Now()
	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return checkResult{err: err}
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return checkResult{status: resp.StatusCode, retry: resp.Header.Get("Retry-After"), body: string(b), dur: time.Since(start)}
}

func chatAs(h *harness, tok string) checkResult {
	return sendAs(h, http.MethodPost, "/v1/chat/completions", tok, chatReq, nil)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const busyOpenAI = `{"error":{"message":"server busy, retry later","type":"overloaded_error","code":"503"}}`

func checkBusy(t *testing.T, what string, r checkResult, body string) {
	t.Helper()
	if r.err != nil || r.status != 503 || r.retry != "5" || r.body != body {
		t.Fatalf("%s: %d, Retry-After %q, %s (err %v); want 503, Retry-After 5, %s", what, r.status, r.retry, r.body, r.err, body)
	}
}

// A flood of new tokens: at most firstCheckMax checks reach GitHub, the rest
// get 503 with Retry-After: 5 after the wait and never reach GitHub; a token
// already verified is served while every slot is taken; the checks held
// finish once GitHub answers, and a refused token is checked on its next
// request.
func TestFirstCheckLimit(t *testing.T) {
	const wait = 300 * time.Millisecond
	h, g := newCheckHarness(t, wait)
	if r := chatAs(h, "gho_known"); r.status != 200 {
		t.Fatalf("verifying a token: %d %s", r.status, r.body)
	}
	g.hold.Store(true)

	held := make(chan checkResult, firstCheckMax)
	for i := range firstCheckMax {
		go func() { held <- chatAs(h, "gho_held"+itoa(i)) }()
	}
	eventually(t, "every slot held", func() bool { return g.held() == firstCheckMax })

	const flood = 18
	res := make([]checkResult, flood)
	var wg sync.WaitGroup
	for i := range flood {
		tok := []string{"gho_", "ghu_", "github_pat_"}[i%3] + "flood" + itoa(i)
		wg.Go(func() { res[i] = chatAs(h, tok) })
	}
	// the verified token needs no slot: with all of them held it would wait
	// and be refused if it did
	if r := chatAs(h, "gho_known"); r.status != 200 {
		t.Fatalf("verified token during the flood: %d %s", r.status, r.body)
	}
	if n := g.held(); n != firstCheckMax {
		t.Fatalf("%d checks held after the verified request, want %d", n, firstCheckMax)
	}
	wg.Wait()
	for i, r := range res {
		checkBusy(t, "flood request "+itoa(i), r, busyOpenAI)
		if r.dur < wait {
			t.Fatalf("flood request %d refused after %v, before the %v wait", i, r.dur, wait)
		}
	}
	if n := g.ncalls(); n != 1+firstCheckMax {
		t.Fatalf("%d GitHub calls, want %d: the refused requests reached GitHub", n, 1+firstCheckMax)
	}
	if n := g.maxHeld(); n > firstCheckMax {
		t.Fatalf("%d checks at once, want at most %d", n, firstCheckMax)
	}

	g.open()
	for range firstCheckMax {
		if r := <-held; r.status != 200 {
			t.Fatalf("held check: %d %s", r.status, r.body)
		}
	}
	if r := chatAs(h, "ghu_flood1"); r.status != 200 {
		t.Fatalf("refused token, next request: %d %s", r.status, r.body)
	}
	if n := strings.Count(h.logs.String(), `err="first-time token checks busy"`); n != flood {
		t.Fatalf("%d refusals logged, want %d", n, flood)
	}
	if n := h.s.stats.requests.snapshot()["chat 503"]; n != flood {
		t.Fatalf("%d refusals counted, want %d", n, flood)
	}
}

// Requests waiting for a slot go ahead as checks end, within the wait, and
// still no more than firstCheckMax checks run at once.
func TestFirstCheckWaitersProceed(t *testing.T) {
	h, g := newCheckHarness(t, 5*time.Second)
	g.hold.Store(true)
	const batches = 3
	n := batches * firstCheckMax
	res := make([]checkResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { res[i] = chatAs(h, "gho_wait"+itoa(i)) })
	}
	eventually(t, "every slot held", func() bool { return g.held() == firstCheckMax })
	eventually(t, "every request in", func() bool { return h.s.clients.count() == n })
	for b := 1; b <= batches; b++ {
		if n := g.ncalls(); n != b*firstCheckMax {
			t.Fatalf("batch %d: %d GitHub calls, want %d", b, n, b*firstCheckMax)
		}
		for range firstCheckMax {
			g.rel <- struct{}{}
		}
		if b < batches {
			eventually(t, "the next batch held", func() bool {
				return g.ncalls() == (b+1)*firstCheckMax && g.held() == firstCheckMax
			})
		}
	}
	wg.Wait()
	for i, r := range res {
		if r.status != 200 {
			t.Fatalf("request %d: %d %s", i, r.status, r.body)
		}
	}
	if m := g.maxHeld(); m > firstCheckMax {
		t.Fatalf("%d checks at once, want at most %d", m, firstCheckMax)
	}
}

// Many requests for one new token make one GitHub check. While it runs they
// wait for it holding no slot: with the other slots taken and the check
// taking longer than the wait for a slot, none of them is refused.
func TestFirstCheckOneTokenOnce(t *testing.T) {
	const wait = 200 * time.Millisecond
	h, g := newCheckHarness(t, wait)
	g.hold.Store(true)
	others := make(chan checkResult, firstCheckMax-1)
	for i := range firstCheckMax - 1 {
		go func() { others <- chatAs(h, "gho_other"+itoa(i)) }()
	}
	eventually(t, "the other slots held", func() bool { return g.held() == firstCheckMax-1 })

	const n = 24
	res := make([]checkResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { res[i] = chatAs(h, "gho_same") })
	}
	eventually(t, "the token's check held", func() bool { return g.held() == firstCheckMax })
	time.Sleep(3 * wait) // longer than any of them would wait for a slot
	if n := len(h.s.checks); n != firstCheckMax {
		t.Fatalf("%d slots taken, want %d", n, firstCheckMax)
	}
	g.open()
	wg.Wait()
	for i, r := range res {
		if r.status != 200 {
			t.Fatalf("request %d for the token: %d %s", i, r.status, r.body)
		}
	}
	for range firstCheckMax - 1 {
		if r := <-others; r.status != 200 {
			t.Fatalf("other token: %d %s", r.status, r.body)
		}
	}
	if c := g.ncalls(); c != firstCheckMax {
		t.Fatalf("%d GitHub calls, want %d (one per token)", c, firstCheckMax)
	}
}

// An account whose check is running is not evicted, however many new tokens
// arrive meanwhile: its result is kept, and its next request asks GitHub
// nothing.
func TestFirstCheckAccountNotEvicted(t *testing.T) {
	h, g := newCheckHarness(t, time.Second)
	g.hold.Store(true)
	done := make(chan checkResult, 1)
	go func() { done <- chatAs(h, "gho_checking") }()
	eventually(t, "the check held", func() bool { return g.held() == 1 })
	v, _ := h.s.clients.m.Load("gho_checking")
	for i := range 2 * clientAcctMax {
		// stamped as admit stamps them: newer than the account being checked,
		// which is the least recently used of all
		h.s.clients.get("gho_newcomer" + itoa(i)).a.lastUsed.Store(time.Now().UnixNano())
	}
	if now, ok := h.s.clients.m.Load("gho_checking"); !ok || now != v {
		t.Fatal("the account being checked was evicted")
	}
	g.open()
	if r := <-done; r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	calls := g.ncalls()
	if r := chatAs(h, "gho_checking"); r.status != 200 || g.ncalls() != calls {
		t.Fatalf("next request: %d, %d more GitHub calls", r.status, g.ncalls()-calls)
	}
}

// /copilot_internal/user for a token never verified is a first-time check: it
// holds a slot while GitHub answers, and with none free it gets 503 with
// Retry-After: 5 without asking GitHub. A verified token's call takes none.
func TestCopilotUserFirstCheck(t *testing.T) {
	const wait = 200 * time.Millisecond
	h, g := newCheckHarness(t, wait)
	if r := chatAs(h, "gho_known"); r.status != 200 {
		t.Fatalf("verifying a token: %d %s", r.status, r.body)
	}
	user := func(tok string) checkResult {
		return sendAs(h, http.MethodGet, "/copilot_internal/user", tok, "", map[string]string{"Authorization": "token " + tok})
	}

	g.hold.Store(true)
	done := make(chan checkResult, 1)
	go func() { done <- user("gho_new") }()
	eventually(t, "the call held", func() bool { return g.held() == 1 })
	if n := len(h.s.checks); n != 1 {
		t.Fatalf("%d slots taken during an unverified token's call, want 1", n)
	}
	g.rel <- struct{}{}
	if r := <-done; r.status != 200 || !strings.Contains(r.body, `"copilot_plan":"individual"`) {
		t.Fatalf("%d %s", r.status, r.body)
	}
	eventually(t, "the slot back", func() bool { return len(h.s.checks) == 0 })
	g.hold.Store(false)

	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	calls := g.ncalls()
	r := user("gho_new2") // gho_new's 200 verified it (firstcheck_gaps_test.go)
	checkBusy(t, "unverified token, no slot free", r, busyOpenAI)
	if r.dur < wait {
		t.Fatalf("refused after %v, before the %v wait", r.dur, wait)
	}
	if n := g.ncalls(); n != calls {
		t.Fatalf("the refused call reached GitHub")
	}
	if r := user("gho_known"); r.status != 200 || g.ncalls() != calls+1 {
		t.Fatalf("verified token, no slot free: %d %s", r.status, r.body)
	}
	for range firstCheckMax {
		<-h.s.checks
	}
	if r := user("gho_new2"); r.status != 200 {
		t.Fatalf("unverified token, slots free: %d %s", r.status, r.body)
	}
	if !strings.Contains(h.logs.String(), `ep=copilot_user acct=`) {
		t.Fatalf("refusal not logged:\n%s", h.logs.String())
	}
}

// The refusal in each entry protocol's error shape; POSTs are counted per
// endpoint as the handlers count theirs, and every refusal is logged.
func TestFirstCheckBusyShapes(t *testing.T) {
	h, g := newCheckHarness(t, 50*time.Millisecond)
	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	const (
		anthropic = `{"type":"error","error":{"type":"overloaded_error","message":"server busy, retry later"}}`
		gemini    = `{"error":{"code":503,"message":"server busy, retry later","status":"UNAVAILABLE"}}`
	)
	for _, c := range []struct {
		method, path, body string
		hdr                map[string]string
		want               string
	}{
		{"POST", "/v1/chat/completions", chatReq, nil, busyOpenAI},
		{"POST", "/v1/responses", `{"model":"gpt-x","input":"hi"}`, nil, busyOpenAI},
		{"POST", "/v1/embeddings", `{"model":"emb","input":"hi"}`, nil, busyOpenAI},
		{"POST", "/v1/messages", `{"model":"claude-sonnet-4.5","messages":[]}`, map[string]string{"Authorization": "", "X-Api-Key": "TOKEN"}, anthropic},
		{"POST", "/v1/messages/count_tokens", `{"model":"claude-sonnet-4.5","messages":[]}`, map[string]string{"Authorization": "", "X-Api-Key": "TOKEN"}, anthropic},
		{"POST", "/v1beta/models/gemini-x:generateContent", `{"contents":[]}`, map[string]string{"Authorization": "", "X-Goog-Api-Key": "TOKEN"}, gemini},
		{"GET", "/v1/models", "", nil, busyOpenAI},
		{"GET", "/v1beta/models", "", map[string]string{"Authorization": "", "X-Goog-Api-Key": "TOKEN"}, gemini},
	} {
		tok := "gho_shape" + strings.NewReplacer("/", "_", ":", "_").Replace(c.path)
		hdr := map[string]string{}
		for k, v := range c.hdr {
			hdr[k] = strings.ReplaceAll(v, "TOKEN", tok)
		}
		checkBusy(t, c.method+" "+c.path, sendAs(h, c.method, c.path, tok, c.body, hdr), c.want)
	}
	if n := g.ncalls(); n != 0 {
		t.Fatalf("%d GitHub calls for refused requests", n)
	}
	want := map[string]uint64{"chat 503": 1, "responses 503": 1, "embeddings 503": 1, "messages 503": 1, "count_tokens 503": 1, "gemini 503": 1}
	if got := h.s.stats.requests.snapshot(); !maps.Equal(got, want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
	if n := strings.Count(h.logs.String(), `err="first-time token checks busy"`); n != 8 {
		t.Fatalf("%d refusals logged, want 8:\n%s", n, h.logs.String())
	}
}

// A request waiting for a slot stops waiting when its client goes away.
func TestFirstCheckWaitEndsWithClient(t *testing.T) {
	h, _ := newCheckHarness(t, time.Minute)
	for range firstCheckMax {
		h.s.checks <- struct{}{}
	}
	// A GET: net/http notices a client that leaves only once the request
	// body has been read, and a handler waiting for a slot has not read it,
	// so a POST would be ended by catalogWaitMax instead, not by the client.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer gho_gone")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("answered %d before the client gave up", resp.StatusCode)
	}
	eventually(t, "the handler to stop waiting", func() bool {
		return strings.Contains(h.logs.String(), `err="first-time token checks busy"`)
	})
	if d := time.Since(start); d >= catalogWaitMax/2 {
		t.Fatalf("the wait ended after %v: not when the client left", d)
	}
}
