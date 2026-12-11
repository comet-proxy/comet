package main

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// COMET_ACCOUNT_CONCURRENCY: the most requests one account (client token)
// has in progress at once, over every endpoint that takes a global slot
// (server.enter).

// acctFam is one protocol family's request, as a client sends it.
type acctFam struct {
	name, path, body string
	gemini           bool   // the token goes in x-goog-api-key
	ep               string // the endpoint it is counted as
}

var (
	famOpenAI    = acctFam{name: "openai", path: "/v1/chat/completions", body: `{"model":"chat-m","messages":[{"role":"user","content":"hi"}]}`, ep: "chat"}
	famResponses = acctFam{name: "responses", path: "/v1/responses", body: `{"model":"gpt-x","input":"hi"}`, ep: "responses"}
	famAnthropic = acctFam{name: "anthropic", path: "/v1/messages", body: `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, ep: "messages"}
	famCount     = acctFam{name: "count_tokens", path: "/v1/messages/count_tokens", body: `{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"hi"}]}`, ep: "count_tokens"}
	famGemini    = acctFam{name: "gemini", path: "/v1beta/models/gemini-x:generateContent", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, gemini: true, ep: "gemini"}
	famGemCount  = acctFam{name: "gemini_count", path: "/v1beta/models/gemini-x:countTokens", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, gemini: true, ep: "gemini_count"}
	famAlpha     = acctFam{name: "alpha_search", path: "/v1/alpha/search", body: alphaBody(200), ep: "alpha_search"}
)

type acctResult struct {
	status int
	header http.Header
	body   string
	err    error
}

// acctPost sends fam's request with tok, through the harness's listener.
func acctPost(ctx context.Context, h *harness, tok string, fam acctFam) acctResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+fam.path, strings.NewReader(fam.body))
	if err != nil {
		return acctResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if fam.gemini {
		req.Header.Set("X-Goog-Api-Key", tok)
	} else {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return acctResult{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return acctResult{status: resp.StatusCode, header: resp.Header, body: string(b), err: err}
}

// acctHeldReply is an upstream answer that sends its first bytes and then waits
// for hold to close (or the client to go) before it ends.
func acctHeldReply(fam acctFam, hold chan struct{}) reply {
	body := `{"id":"x","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
	if fam.name == "alpha_search" {
		body = searchResp
	}
	return reply{status: 200, chunks: []string{body[:10]}, hold: hold, tail: body[10:]}
}

// acctHarness's first token, h.tok, is the one the tests hold requests of:
// a token of the test's own, so that its access lines, which every harness
// running at the time receives, are told apart by acct.
func acctHarness(t *testing.T, tok string, acct, global int) *harness {
	return newHarness(t, []string{tok, "gho_bbb"}, func(c *Config) {
		c.AcctConc, c.MaxConc, c.WebSearch, c.ImageShrink = acct, global, true, false
	})
}

func acctActive(h *harness, tok string) int32 { return h.s.clients.get(tok).active.Load() }

// holdN starts n requests of fam for h.tok that upstream holds open until
// the returned release is called, and waits until all n are counted and
// upstream has them. wait returns their results.
func holdN(t *testing.T, h *harness, fam acctFam, n int) (release func(), wait func() []acctResult) {
	t.Helper()
	hold := make(chan struct{})
	for range n {
		h.f.push(h.tok, acctHeldReply(fam, hold))
	}
	before := len(h.f.requests(""))
	out := make(chan acctResult, n)
	for range n {
		go func() { out <- acctPost(context.Background(), h, h.tok, fam) }()
	}
	eventually(t, strconv.Itoa(n)+" "+fam.name+" requests held", func() bool {
		return acctActive(h, h.tok) == int32(n) && len(h.f.requests("")) == before+n
	})
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	return release, func() []acctResult {
		var rs []acctResult
		for range n {
			rs = append(rs, <-out)
		}
		return rs
	}
}

// checkAcctRefused checks a refusal by the account's limit: 429, Retry-After:
// 1, and fam's error shape with a message about the account's requests.
func checkAcctRefused(t *testing.T, fam acctFam, r acctResult) {
	t.Helper()
	if r.err != nil || r.status != 429 {
		t.Fatalf("%s: got %d %v %s, want 429", fam.name, r.status, r.err, r.body)
	}
	if ra := r.header.Get("Retry-After"); ra != "1" {
		t.Errorf("%s: Retry-After %q, want 1", fam.name, ra)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("%s: body not JSON: %s", fam.name, r.body)
	}
	e, _ := m["error"].(map[string]any)
	msg, _ := e["message"].(string)
	if !strings.Contains(msg, "this account already has 2 requests in progress") {
		t.Errorf("%s: message %q", fam.name, msg)
	}
	switch fam.name {
	case "anthropic", "count_tokens":
		if m["type"] != "error" || e["type"] != "rate_limit_error" || len(m) != 2 || len(e) != 2 {
			t.Errorf("%s: not Anthropic's rate_limit_error: %s", fam.name, r.body)
		}
	case "gemini", "gemini_count":
		if e["status"] != "RESOURCE_EXHAUSTED" || e["code"] != float64(429) {
			t.Errorf("%s: not Gemini's RESOURCE_EXHAUSTED: %s", fam.name, r.body)
		}
	case "alpha_search":
		if e["type"] != "invalid_request_error" || len(m) != 1 || len(e) != 2 {
			t.Errorf("%s: not the alpha search shape: %s", fam.name, r.body)
		}
	default:
		if e["type"] != "requests" || e["code"] != "rate_limit_exceeded" || len(m) != 1 {
			t.Errorf("%s: not OpenAI's rate_limit_exceeded: %s", fam.name, r.body)
		}
		if p, ok := e["param"]; !ok || p != nil {
			t.Errorf("%s: param %v, want null", fam.name, p)
		}
	}
}

var acctRefusers = []acctFam{famOpenAI, famResponses, famAnthropic, famCount, famGemini, famGemCount, famAlpha}

// With the limit at 2 and two requests of one token held open upstream, on
// each protocol family, the token's next request on any endpoint is refused
// with 429 in that endpoint's shape, takes no global slot, and is counted
// and logged; another token is still served; once the two end the token is
// served again.
func TestAccountConcurrencyLimit(t *testing.T) {
	t.Parallel()
	for _, holder := range []acctFam{famOpenAI, famAnthropic, famGemini, famAlpha} {
		t.Run(holder.name, func(t *testing.T) {
			t.Parallel()
			h := acctHarness(t, "gho_lim_"+holder.name, 2, 8)
			release, wait := holdN(t, h, holder, 2)
			for _, fam := range acctRefusers {
				checkAcctRefused(t, fam, acctPost(context.Background(), h, h.tok, fam))
			}
			if n := len(h.s.sem); n != 2 {
				t.Errorf("%d global slots taken, want 2: a refused request took one", n)
			}
			if n := h.s.stats.inflight.Load(); n != 2 {
				t.Errorf("inflight %d, want 2", n)
			}
			if n := acctActive(h, h.tok); n != 2 {
				t.Errorf("active %d after the refusals, want 2", n)
			}
			if r := acctPost(context.Background(), h, "gho_bbb", famOpenAI); r.status != 200 {
				t.Errorf("another token: %d %s", r.status, r.body)
			}
			release()
			for _, r := range wait() {
				if r.err != nil || r.status != 200 {
					t.Errorf("held request: %d %v %s", r.status, r.err, r.body)
				}
			}
			eventually(t, "the count back to 0", func() bool { return acctActive(h, h.tok) == 0 && len(h.s.sem) == 0 })
			if r := acctPost(context.Background(), h, h.tok, famOpenAI); r.status != 200 {
				t.Errorf("after the held requests ended: %d %s", r.status, r.body)
			}
			fs := h.s.featureStats()
			if fs["account_conc_refused"] != uint64(len(acctRefusers)) {
				t.Errorf("account_conc_refused %d, want %d", fs["account_conc_refused"], len(acctRefusers))
			}
			req := h.s.stats.requests.snapshot()
			for _, fam := range acctRefusers {
				if req[fam.ep+" 429"] != 1 {
					t.Errorf("requests[%q] = %d, want 1 (all: %v)", fam.ep+" 429", req[fam.ep+" 429"], req)
				}
			}
			acct := h.s.clients.get(h.tok).a.id
			var logs string
			for _, l := range strings.SplitAfter(h.logs.String(), "\n") {
				if strings.Contains(l, " acct="+acct+" ") {
					logs += l
				}
			}
			if n := strings.Count(logs, `status=429 tries=0`); n != len(acctRefusers) {
				t.Errorf("%d access lines with status=429 tries=0, want %d:\n%s", n, len(acctRefusers), logs)
			}
			if n := strings.Count(logs, `err="account concurrency limit"`); n != len(acctRefusers) {
				t.Errorf("%d access lines with the account limit's err, want %d", n, len(acctRefusers))
			}
			if !strings.Contains(logs, "ep=alpha_search acct="+acct+" status=429") || !strings.Contains(logs, "ep=gemini_count acct="+acct+" status=429") {
				t.Errorf("refusals not logged with their endpoint and account:\n%s", logs)
			}
		})
	}
}

// The account's limit is checked first: with both limits at 2 and the token
// holding both global slots, its next request gets 429, not 503, and another
// token gets the global 503.
func TestAccountConcurrencyBeforeGlobal(t *testing.T) {
	t.Parallel()
	h := acctHarness(t, "gho_aaa", 2, 2)
	holdN(t, h, famOpenAI, 2)
	checkAcctRefused(t, famOpenAI, acctPost(context.Background(), h, "gho_aaa", famOpenAI))
	if r := acctPost(context.Background(), h, "gho_bbb", famOpenAI); r.status != 503 {
		t.Errorf("another token with the global slots full: %d %s, want 503", r.status, r.body)
	}
	if n := acctActive(h, "gho_bbb"); n != 0 {
		t.Errorf("the token refused a global slot is still counted: %d", n)
	}
	if n := len(h.s.sem); n != 2 {
		t.Errorf("%d global slots taken, want 2", n)
	}
}

// The count comes back when a request ends however it ends: upstream's
// error, the client going away, a stream's end; and while a stream relays,
// it counts.
func TestAccountConcurrencyRelease(t *testing.T) {
	t.Parallel()
	limit1 := func(t *testing.T) *harness { return acctHarness(t, "gho_aaa", 1, 8) }
	served := func(t *testing.T, h *harness, what string) {
		t.Helper()
		eventually(t, "the count back to 0 after "+what, func() bool { return acctActive(h, "gho_aaa") == 0 && len(h.s.sem) == 0 })
		if r := acctPost(context.Background(), h, "gho_aaa", famOpenAI); r.status != 200 {
			t.Fatalf("after %s: %d %s", what, r.status, r.body)
		}
	}
	t.Run("upstream error", func(t *testing.T) {
		t.Parallel()
		h := limit1(t)
		h.f.push("gho_aaa", reply{status: 500, body: `{"error":{"message":"boom"}}`})
		if r := acctPost(context.Background(), h, "gho_aaa", famOpenAI); r.status != 500 {
			t.Fatalf("got %d %s, want upstream's 500", r.status, r.body)
		}
		served(t, h, "an upstream error")
	})
	t.Run("client cancel", func(t *testing.T) {
		t.Parallel()
		h := limit1(t)
		h.f.push("gho_aaa", acctHeldReply(famOpenAI, make(chan struct{})))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan acctResult, 1)
		go func() { done <- acctPost(ctx, h, "gho_aaa", famOpenAI) }()
		eventually(t, "the request held", func() bool { return acctActive(h, "gho_aaa") == 1 && len(h.f.requests("")) == 1 })
		r := acctPost(context.Background(), h, "gho_aaa", famOpenAI)
		if r.status != 429 {
			t.Fatalf("second request: %d %s, want 429", r.status, r.body)
		}
		cancel()
		<-done
		served(t, h, "the client went away")
	})
	t.Run("stream", func(t *testing.T) {
		t.Parallel()
		h := limit1(t)
		hold := make(chan struct{})
		h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
			chunks: []string{"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"}, hold: hold, tail: "data: [DONE]\n\n"})
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"chat-m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer gho_aaa")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		buf := make([]byte, 6)
		if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "data: " {
			t.Fatalf("stream's first bytes: %q %v", buf, err)
		}
		if n := acctActive(h, "gho_aaa"); n != 1 {
			t.Errorf("active %d while the stream relays, want 1", n)
		}
		if r := acctPost(context.Background(), h, "gho_aaa", famOpenAI); r.status != 429 {
			t.Errorf("during the stream: %d %s, want 429", r.status, r.body)
		}
		close(hold)
		_, _ = io.Copy(io.Discard, resp.Body)
		served(t, h, "the stream ended")
	})
}

// panicWriter panics at the first WriteHeader, as a handler that panics
// while it answers.
type panicWriter struct {
	*httptest.ResponseRecorder
	panicked bool
}

func (w *panicWriter) WriteHeader(code int) {
	if !w.panicked {
		w.panicked = true
		panic("boom")
	}
	w.ResponseRecorder.WriteHeader(code)
}

func (w *panicWriter) Write(b []byte) (int, error) {
	if !w.panicked {
		w.WriteHeader(200)
	}
	return w.ResponseRecorder.Write(b)
}

// A handler that panics gives back its account's count and its global slot
// (ServeHTTP recovers and answers 500).
func TestAccountConcurrencyPanic(t *testing.T) {
	t.Parallel()
	h := acctHarness(t, "gho_aaa", 1, 8)
	for _, fam := range []acctFam{famCount, famGemCount} {
		req := httptest.NewRequest(http.MethodPost, fam.path, strings.NewReader(fam.body))
		if fam.gemini {
			req.Header.Set("X-Goog-Api-Key", "gho_aaa")
		} else {
			req.Header.Set("Authorization", "Bearer gho_aaa")
		}
		w := &panicWriter{ResponseRecorder: httptest.NewRecorder()}
		h.s.ServeHTTP(w, req)
		if !w.panicked || w.Code != 500 {
			t.Fatalf("%s: panicked %v, status %d", fam.name, w.panicked, w.Code)
		}
		if n, g, f := acctActive(h, "gho_aaa"), len(h.s.sem), h.s.stats.inflight.Load(); n != 0 || g != 0 || f != 0 {
			t.Fatalf("%s: after the panic active %d, global slots %d, inflight %d", fam.name, n, g, f)
		}
	}
	if r := acctPost(context.Background(), h, "gho_aaa", famOpenAI); r.status != 200 {
		t.Fatalf("after the panics: %d %s", r.status, r.body)
	}
}

// COMET_ACCOUNT_CONCURRENCY=0 sets no limit: the requests are still counted
// (the count keeps the account cached), but none is refused.
func TestAccountConcurrencyOff(t *testing.T) {
	t.Parallel()
	h := acctHarness(t, "gho_aaa", 0, 8)
	release, wait := holdN(t, h, famOpenAI, 3)
	if r := acctPost(context.Background(), h, "gho_aaa", famOpenAI); r.status != 200 {
		t.Fatalf("with the limit off: %d %s", r.status, r.body)
	}
	release()
	wait()
	eventually(t, "the count back to 0", func() bool { return acctActive(h, "gho_aaa") == 0 })
	if n := h.s.featureStats()["account_conc_refused"]; n != 0 {
		t.Errorf("account_conc_refused %d", n)
	}
}

func TestAccountConcurrencyConfig(t *testing.T) {
	for _, c := range []struct {
		env  string
		want int
	}{{"", 128}, {"0", 0}, {"7", 7}, {"-3", 0}, {"100000", 100000}} {
		t.Setenv("COMET_ACCOUNT_CONCURRENCY", c.env)
		cfg, err := loadConfig(nil)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.AcctConc != c.want {
			t.Errorf("COMET_ACCOUNT_CONCURRENCY=%q: %d, want %d", c.env, cfg.AcctConc, c.want)
		}
	}
}

// Many requests of one token at once, through ServeHTTP: each is served or
// refused, never more than the limit hold a global slot at once, and
// afterwards the account's count, the global slots and inflight are all back
// to 0. Run under -race.
func TestAccountConcurrencyHammer(t *testing.T) {
	t.Parallel()
	const limit, workers, each = 3, 16, 40
	h := acctHarness(t, "gho_aaa", limit, 512)
	ca := h.s.clients.get("gho_aaa")
	var served, refused, over atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				req := httptest.NewRequest(http.MethodPost, famCount.path, strings.NewReader(famCount.body))
				req.Header.Set("Authorization", "Bearer gho_aaa")
				rec := httptest.NewRecorder()
				h.s.ServeHTTP(rec, req)
				// active also counts, for a moment, a request on its
				// way to a refusal; the requests admitted hold slots
				if n := len(h.s.sem); n > limit {
					over.Store(int64(n))
				}
				switch rec.Code {
				case 200:
					served.Add(1)
				case 429:
					refused.Add(1)
				default:
					t.Errorf("%d %s", rec.Code, rec.Body.String())
				}
			}
		}()
	}
	wg.Wait()
	t.Logf("served %d, refused %d", served.Load(), refused.Load())
	if served.Load()+refused.Load() != workers*each {
		t.Fatalf("served %d + refused %d, want %d", served.Load(), refused.Load(), workers*each)
	}
	if n := over.Load(); n != 0 {
		t.Errorf("%d global slots held by one account, over its limit %d", n, limit)
	}
	if n := ca.active.Load(); n != 0 {
		t.Errorf("active %d afterwards", n)
	}
	if n, f := len(h.s.sem), h.s.stats.inflight.Load(); n != 0 || f != 0 {
		t.Errorf("afterwards %d global slots taken, inflight %d", n, f)
	}
	if n := h.s.featureStats()["account_conc_refused"]; n != uint64(refused.Load()) {
		t.Errorf("account_conc_refused %d, refused %d", n, refused.Load())
	}
	if ca2 := h.s.clients.get("gho_aaa"); ca2 != ca {
		t.Error("the account was replaced")
	}
}

// An account with requests counted in active stays in the cache however idle
// and old it looks; once they end it can go.
func TestEvictKeepsActiveAccount(t *testing.T) {
	c := &clientAccounts{}
	busy, idle := c.get("gho_busy"), c.get("gho_idle")
	held, _ := c.hold(busy)
	if held != busy {
		t.Fatal("hold moved off a cached account")
	}
	c.mu.Lock()
	c.evictLocked(10)
	c.mu.Unlock()
	if v, ok := c.m.Load("gho_busy"); !ok || v != busy || busy.dropped.Load() {
		t.Fatal("evicted an account with a request in progress")
	}
	if _, ok := c.m.Load("gho_idle"); ok || !idle.dropped.Load() {
		t.Fatal("the idle account stayed")
	}
	c.sweep(time.Now().Add(2 * clientIdle))
	if _, ok := c.m.Load("gho_busy"); !ok {
		t.Fatal("swept an account with a request in progress")
	}
	busy.active.Add(-1)
	c.sweep(time.Now().Add(2 * clientIdle))
	if _, ok := c.m.Load("gho_busy"); ok || c.count() != 0 {
		t.Fatalf("not swept once idle; %d left", c.count())
	}
	// a request that comes with the dropped account is counted on the one
	// cached for its token now, not on the dropped one
	again, n := c.hold(busy)
	if again == busy || n != 1 || busy.active.Load() != 0 {
		t.Fatalf("counted on the dropped account: same %v, n %d, dropped's count %d", again == busy, n, busy.active.Load())
	}
	if v, _ := c.m.Load("gho_busy"); v != again {
		t.Fatal("the account counted on is not the cached one")
	}
}

// Requests counted on accounts while eviction and the sweep run: an account
// a request is counted on is always the one cached for its token, so one
// token never has two counters. Run under -race.
func TestHoldRacesEviction(t *testing.T) {
	c := &clientAccounts{}
	toks := make([]string, 8)
	for i := range toks {
		toks[i] = "gho_race" + strconv.Itoa(i)
	}
	stop := make(chan struct{})
	var evictor sync.WaitGroup
	evictor.Add(1)
	go func() {
		defer evictor.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			c.mu.Lock()
			c.evictLocked(len(toks))
			c.mu.Unlock()
			c.sweep(time.Now().Add(2 * clientIdle))
		}
	}()
	var wg sync.WaitGroup
	var replaced, moved atomic.Int64
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			last := map[string]*clientAcct{}
			deadline := time.Now().Add(5 * time.Second)
			for i := 0; i < 2000 || replaced.Load() < 200 && time.Now().Before(deadline); i++ {
				tok := toks[(w+i)%len(toks)]
				ca := c.get(tok)
				if p := last[tok]; p != nil && p != ca {
					replaced.Add(1)
				}
				last[tok] = ca
				held, _ := c.hold(ca)
				if held != ca {
					moved.Add(1)
				}
				if v, ok := c.m.Load(tok); !ok || v != held {
					t.Errorf("%s: counted on an account not in the cache", tok)
					held.active.Add(-1)
					return
				}
				held.active.Add(-1)
			}
		}()
	}
	wg.Wait()
	close(stop)
	evictor.Wait()
	t.Logf("accounts replaced %d times, requests moved to the cached account %d times", replaced.Load(), moved.Load())
	if replaced.Load() == 0 {
		t.Error("nothing was evicted while requests were counted: the test tested nothing")
	}
	c.m.Range(func(_, v any) bool {
		if n := v.(*clientAcct).active.Load(); n != 0 {
			t.Errorf("active %d afterwards", n)
		}
		return true
	})
}

// enter and leave are the only functions that touch server.sem: an
// endpoint that took a global slot any other way would skip its account's
// limit.
func TestSemOnlyInEnter(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fd, func(n ast.Node) bool {
				if se, ok := n.(*ast.SelectorExpr); ok && se.Sel.Name == "sem" {
					switch fd.Name.Name {
					case "enter", "leave":
						seen[fd.Name.Name] = true
					default:
						t.Errorf("%s: %s uses .sem; take the global slot with server.enter, which checks the account's limit first", fset.Position(se.Pos()), fd.Name.Name)
					}
				}
				return true
			})
		}
	}
	if !seen["enter"] || !seen["leave"] {
		t.Fatalf("enter or leave no longer takes s.sem: %v", seen)
	}
}
