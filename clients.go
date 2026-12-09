package main

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Every client sends its own GitHub token (gho_, ghu_ or github_pat_) where an
// API key would go, usually Authorization: Bearer. comet has no
// authentication of its own: the token is the request's Copilot account, and
// GitHub and Copilot decide whether it is valid.

const (
	clientAcctMax  = 1024             // cached accounts; the least recently used are evicted past this
	clientIdle     = time.Hour        // an unused account is dropped after this
	catalogTTL     = 10 * time.Minute // model list refresh
	catalogRetry   = 30 * time.Second // after a failed fetch
	catalogWaitMax = 10 * time.Second // first request of a new token waits this long for the list
)

// A first-time check is the GitHub work a request does for an account that
// has never fetched its model list (catGood == 0): the first fetch in
// ensureCatalog (which also exchanges the token) and serveCopilotUser's call.
// Without a bound, a client sending many made-up tokens makes one GitHub call
// per token at once, which can get this host rate-limited by GitHub. Package
// variables so tests can shorten them; newServer reads them.
var (
	firstCheckMax  = 4               // first-time checks at once, across the process
	firstCheckWait = 5 * time.Second // a request waits this long for one to end, then gets 503
)

var errCheckBusy = errors.New("first-time token checks busy")

// clientAcct is one client token's account and model list.
type clientAcct struct {
	a       *account
	cat     catalog
	catMu   sync.Mutex   // one fetch at a time
	catAt   atomic.Int64 // unix nanos of the last fetch attempt
	catGood atomic.Int64 // unix nanos of the last successful fetch
	reject  atomic.Bool  // the last fetch found the token rejected
}

// clientAccounts caches one account per token, so the exchanged Copilot
// token and the model list are reused across requests.
//
// Lookups of a cached token take no lock: m is a sync.Map (a concurrent hash
// trie), so hits on different tokens, or on the same one, do not wait for
// each other or for a miss. Every change to m (store, evict, sweep) is made
// under mu, so a miss re-checks under mu before it builds an account (one
// account per token however many requests race on it), n is exact, and a
// Range under mu sees a fixed set of entries.
type clientAccounts struct {
	mu  sync.Mutex
	m   sync.Map     // token -> *clientAcct
	n   atomic.Int64 // entries in m; changed only under mu
	buf []evictEnt   // evict's scratch, reused; guarded by mu
}

type evictEnt struct {
	k        string
	verified bool // has fetched its model list and was not rejected since
	used     int64
}

// verified reports whether the account has had a successful catalog fetch
// and has not been found rejected since. Eviction drops the others first, so
// tokens nobody has vouched for cannot push out the accounts of real users.
func (ca *clientAcct) verified() bool { return ca.catGood.Load() != 0 && !ca.reject.Load() }

// get returns the token's account, creating it on first sight; nil if the
// value is not a GitHub token. A cached token costs one lock-free lookup: the
// account (and its sha256-derived id) is built only on a miss.
func (c *clientAccounts) get(token string) *clientAcct {
	if _, ok := classifyToken(token); !ok {
		return nil
	}
	if v, ok := c.m.Load(token); ok {
		return v.(*clientAcct)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.m.Load(token); ok {
		return v.(*clientAcct) // stored by a request that raced with this one
	}
	a, ok := newAccount(token)
	if !ok {
		return nil
	}
	if c.n.Load() >= clientAcctMax {
		c.evictLocked(clientAcctMax / 4)
	}
	ca := &clientAcct{a: a}
	c.m.Store(token, ca)
	c.n.Add(1)
	return ca
}

// evictLocked drops up to n idle accounts, the least recently used first as
// before, but from one group: the accounts not verified while any of them is
// idle, the verified ones only when none is. So new tokens evict each other
// and leave real users' accounts alone, even when fewer than n of them are
// idle (some are being checked). Accounts in flight are never dropped. It
// runs under mu, which only other misses wait for; lookups of cached tokens
// go on meanwhile. Each account's inflight, state and lastUsed are read
// once; ties in lastUsed at the cut are broken arbitrarily, as before.
func (c *clientAccounts) evictLocked(n int) {
	all, unverified := c.buf[:0], 0
	c.m.Range(func(k, v any) bool {
		ca := v.(*clientAcct)
		if a := ca.a; a.inflight.Load() == 0 {
			e := evictEnt{k.(string), ca.verified(), a.lastUsed.Load()}
			if !e.verified {
				unverified++
			}
			all = append(all, e)
		}
		return true
	})
	es := all
	if unverified > 0 && unverified < len(es) {
		es = slices.DeleteFunc(es, func(e evictEnt) bool { return e.verified })
	}
	if len(es) > n {
		slices.SortFunc(es, func(x, y evictEnt) int { return cmp.Compare(x.used, y.used) })
		es = es[:n]
	}
	for _, e := range es {
		c.m.Delete(e.k)
		c.n.Add(-1)
	}
	clear(all) // keep no tokens alive in the scratch
	c.buf = all[:0]
}

func (c *clientAccounts) list() []*clientAcct {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*clientAcct, 0, c.n.Load())
	c.m.Range(func(_, v any) bool {
		out = append(out, v.(*clientAcct))
		return true
	})
	return out
}

// sweep drops accounts unused for clientIdle.
func (c *clientAccounts) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m.Range(func(k, v any) bool {
		if a := v.(*clientAcct).a; a.inflight.Load() == 0 && now.UnixNano()-a.lastUsed.Load() > int64(clientIdle) {
			c.m.Delete(k)
			c.n.Add(-1)
		}
		return true
	})
}

func (c *clientAccounts) count() int { return int(c.n.Load()) }

// presentedKeys lists every credential the request carries, in the order
// they are tried. It is small enough to inline, so the backing array lives in
// the caller's frame unless the caller keeps the slice.
func presentedKeys(r *http.Request, gemini bool) []string {
	var buf [maxPresentedKeys]string
	return appendPresentedKeys(buf[:0], r, gemini)
}

const maxPresentedKeys = 5 // x-goog-api-key, x-api-key, api-key, bearer, ?key=

func appendPresentedKeys(out []string, r *http.Request, gemini bool) []string {
	add := func(k string) {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	if gemini {
		add(r.Header.Get("X-Goog-Api-Key"))
	}
	add(r.Header.Get("X-Api-Key"))
	add(r.Header.Get("Api-Key"))
	if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
		add(a[7:])
	}
	if gemini {
		add(queryParam(r.URL.RawQuery, "key"))
	}
	return out
}

// hasGeminiCreds tells a Gemini client (x-goog-api-key or ?key=) from an
// OpenAI one on the paths both use.
func hasGeminiCreds(r *http.Request) bool {
	return r.Header.Get("X-Goog-Api-Key") != "" || queryParam(r.URL.RawQuery, "key") != ""
}

// admit finds the request's GitHub token and returns its account, which the
// caller hands to the handler as an argument: putting it in the request's
// context would cost a context node and a copy of the request on every
// request. comet checks nothing itself; it only answers 401 when there is no
// GitHub token to send, or when GitHub refuses the one sent, and 503 when a
// new token's first check found no free slot (see ensureCatalog). On false
// the error has been written and the account is nil.
func (s *server) admit(w http.ResponseWriter, r *http.Request, ep endpoint) (*clientAcct, bool) {
	gemini := ep == epGemini || ep == epGeminiCount
	typ := "authentication_error"
	if gemini {
		typ = ""
	}
	var ca *clientAcct
	for _, k := range presentedKeys(r, gemini) {
		if ca = s.clients.get(k); ca != nil {
			break
		}
	}
	if ca == nil {
		s.writeError(w, ep, 401, typ, "send your GitHub token (gho_, ghu_ or github_pat_) as the API key")
		return nil, false
	}
	start := time.Now()
	ca.a.lastUsed.Store(start.UnixNano())
	switch err := s.ensureCatalog(r.Context(), ca); {
	case errors.Is(err, errCredRejected):
		s.writeError(w, ep, 401, typ, "GitHub rejected the token, or the account has no Copilot access")
		return nil, false
	case errors.Is(err, errCheckBusy):
		le := logEntry{ep: ep.String(), acct: ca.a.id}
		s.writeCheckBusy(w, r, ep, &le, start)
		if r.Method == http.MethodPost {
			s.stats.observe(ep, &le) // as the POST handlers count their refusals
		}
		return nil, false
	}
	return ca, true
}

// writeCheckBusy answers a request whose first-time check found no free slot
// within checkWait: 503 with Retry-After: 5 in the entry protocol's shape,
// logged as the handlers log a request they refuse.
func (s *server) writeCheckBusy(w http.ResponseWriter, r *http.Request, ep endpoint, le *logEntry, start time.Time) {
	if le.id = r.Header.Get("X-Request-Id"); le.id == "" {
		le.id = newUUID()
	}
	w.Header().Set("Retry-After", "5")
	s.writeError(w, ep, 503, "overloaded_error", "server busy, retry later")
	le.status, le.err, le.dur = 503, errCheckBusy.Error(), time.Since(start)
	s.logAccess(le)
}

// beginCheck takes a first-time check slot for a, waiting up to wait and no
// longer than ctx; false when none came free. While it holds the slot the
// account counts as in flight, so eviction does not drop it mid-check (which
// would lose the result and let the next request for the token check again).
func (s *server) beginCheck(ctx context.Context, a *account, wait time.Duration) bool {
	select {
	case s.checks <- struct{}{}:
	default:
		if wait <= 0 {
			return false
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case s.checks <- struct{}{}:
		case <-t.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
	a.inflight.Add(1)
	return true
}

func (s *server) endCheck(a *account) {
	a.inflight.Add(-1)
	<-s.checks
}

// ensureCatalog loads the account's model list. The first request of a new
// token waits for it (which also exchanges the token, so a bad one is found
// here); later refreshes run in the background.
//
// The first fetch is a first-time check: it runs only with one of the
// checks slots, waited for up to checkWait (errCheckBusy if none comes
// free). catMu is taken before the slot, so the requests for a token whose
// check is in progress wait on catMu holding no slot, and find the result
// when they get it; only when the holder gave up without a slot does the
// next one wait for a slot itself, until its own deadline. Accounts that
// have fetched once never touch the slots, nor do background refreshes.
// The catalogWaitMax budget covers the wait for a slot and the fetch.
func (s *server) ensureCatalog(ctx context.Context, ca *clientAcct) error {
	now := time.Now().UnixNano()
	if good := ca.catGood.Load(); good != 0 {
		if now-good > int64(catalogTTL) && now-ca.catAt.Load() > int64(catalogRetry) && ca.catMu.TryLock() {
			go func() {
				defer ca.catMu.Unlock()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_ = s.loadCatalog(ctx, ca)
			}()
		}
		return nil
	}
	slotBy := time.Now().Add(s.checkWait)
	ctx, cancel := context.WithTimeout(ctx, catalogWaitMax)
	defer cancel()
	ca.catMu.Lock()
	defer ca.catMu.Unlock()
	if ca.catGood.Load() != 0 {
		return nil // loaded meanwhile
	}
	if time.Now().UnixNano()-ca.catAt.Load() < int64(catalogRetry) {
		if ca.reject.Load() {
			return errCredRejected // rejected a moment ago: do not ask GitHub again yet
		}
		return nil // failed a moment ago for another reason: let the request go on
	}
	if !s.beginCheck(ctx, ca.a, time.Until(slotBy)) {
		return errCheckBusy // nothing was asked: the next request for the token tries again
	}
	defer s.endCheck(ca.a)
	return s.loadCatalog(ctx, ca)
}

func (s *server) loadCatalog(ctx context.Context, ca *clientAcct) error {
	ca.catAt.Store(time.Now().UnixNano())
	rows, err := s.fetchModelRows(ctx, ca.a)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errCredRejected) {
			logEvent("model catalog fetch failed", "acct", ca.a.id, "err", err.Error())
		}
		rejected := errors.Is(err, errCredRejected)
		ca.reject.Store(rejected)
		if rejected {
			ca.a.dropCred()
		}
		return err
	}
	ca.reject.Store(false)
	ca.cat.set(rows)
	ca.catGood.Store(time.Now().UnixNano())
	return nil
}

// maintain drops idle accounts and renews the Copilot tokens of accounts in
// use shortly before they expire, so a request never waits for an exchange.
func (s *server) maintain(ctx context.Context) {
	var running sync.Map
	for {
		now := time.Now()
		s.clients.sweep(now)
		s.gh.shared.sweep(now)
		imgSharedCur.Load().sweep(now)
		for _, ca := range s.clients.list() {
			a := ca.a
			cr := a.cred.Load()
			if cr == nil || now.UnixNano()-a.lastUsed.Load() > int64(30*time.Minute) || cr.refreshAt.Sub(now) > 2*time.Minute {
				continue
			}
			if _, busy := running.LoadOrStore(a, true); !busy {
				go func() {
					defer running.Delete(a)
					if _, err := a.credential(ctx, s.gh, false); err != nil && ctx.Err() == nil {
						s.stats.tokenRefresh.add("error")
					}
				}()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}
