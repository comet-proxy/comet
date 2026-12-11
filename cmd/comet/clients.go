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

// A first-time check is a GitHub call made for an account that is not
// verified (see verified): the credential fetch (credential, account.go: the
// copilot_internal/user call and the token exchange, wherever it is asked
// for) and serveCopilotUser's call. Without a bound, a client sending many
// made-up tokens makes one GitHub call per token at once, which can get this
// host rate-limited by GitHub. Package variables so tests can shorten them;
// newServer reads them.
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
	catAt   atomic.Int64 // unix nanos of the last fetch attempt, or of the last rejection
	catGood atomic.Int64 // unix nanos of the last successful fetch
	reject  atomic.Bool  // GitHub refused the token (401, 403, 404) when it last gave a verdict; only an acceptance clears it
	vouched atomic.Bool  // GitHub has answered 200 for the token: a credential came, or copilot_internal/user
	userMu  sync.Mutex   // serveCopilotUser: one call at a time while the token is not verified

	// active counts the token's requests that hold a concurrency slot, for
	// their whole life (server.enter to server.leave), checked against
	// COMET_ACCOUNT_CONCURRENCY; counted with the limit off too, as it keeps
	// the account in the cache. account.inflight is narrower: it covers a
	// request only while it waits for upstream or relays its answer (and a
	// first-time check), not while its body is read and prepared.
	active atomic.Int32
	// dropped is set by dropLocked when it takes the account out of the
	// cache (for a moment also when it then finds the account active and
	// keeps it): hold does not count a request on a dropped account, so a
	// token never has two counters (see hold).
	dropped atomic.Bool
}

// hold counts a request in the token's active and returns the account it is
// counted on, which the caller uses from then on, and the count with it.
// Usually that is ca: one atomic add and one load. When eviction has dropped
// ca since admit found it (or is deciding whether to), the request is not
// counted there: hold waits for the eviction to end and counts it on the
// account cached for the token now, so a token in the cache and an evicted
// copy of it never both count requests. dropLocked's store of dropped and
// load of active, and hold's add and load here, are sequentially consistent:
// either eviction sees the request and keeps the account, or hold sees the
// mark and moves.
func (c *clientAccounts) hold(ca *clientAcct) (*clientAcct, int32) {
	for {
		n := ca.active.Add(1)
		if !ca.dropped.Load() {
			return ca, n
		}
		ca.active.Add(-1)
		// wait for the eviction that set the mark: it runs under mu
		c.mu.Lock()
		//lint:ignore SA2001 taken only to wait for the holder
		c.mu.Unlock()
		if cur := c.get(ca.a.gh); cur != nil {
			ca = cur // the cached account, or a new one; ca itself if it was kept
		}
	}
}

// dropLocked takes k's account ca out of the cache unless a request is
// counted on it (see hold); it reports whether it did. Called under mu.
func (c *clientAccounts) dropLocked(k string, ca *clientAcct) bool {
	ca.dropped.Store(true)
	if ca.active.Load() != 0 {
		ca.dropped.Store(false)
		return false
	}
	c.m.Delete(k)
	c.n.Add(-1)
	return true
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
	ca       *clientAcct
	verified bool // see clientAcct.verified
	used     int64
}

// verified reports whether GitHub has accepted the token (a successful
// catalog fetch, a credential, or a 200 from copilot_internal/user) and has
// not refused it since. Eviction drops the others first, so tokens nobody has
// vouched for cannot push out the accounts of real users, and only GitHub
// calls for the others are first-time checks.
func (ca *clientAcct) verified() bool {
	return (ca.catGood.Load() != 0 || ca.vouched.Load()) && !ca.reject.Load()
}

// noteVerdict records what GitHub answered about the token: err nil (a
// credential, or a 200) verifies it; errCredRejected demotes it and starts
// the catalogRetry backoff that ensureCatalog and serveCopilotUser apply to a
// refused token; any other failure tells nothing. A no-op on nil, for an
// account outside the cache.
func (ca *clientAcct) noteVerdict(err error) {
	switch {
	case ca == nil:
	case err == nil:
		ca.reject.Store(false)
		ca.vouched.Store(true)
	case errors.Is(err, errCredRejected):
		ca.catAt.Store(time.Now().UnixNano()) // before reject: whoever sees reject sees the fresh time
		ca.reject.Store(true)
	}
}

// rejectedLately reports whether GitHub refused the token less than
// catalogRetry ago: it is not asked again yet.
func (ca *clientAcct) rejectedLately() bool {
	return ca.reject.Load() && time.Now().UnixNano()-ca.catAt.Load() < int64(catalogRetry)
}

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
	a.owner = ca
	c.m.Store(token, ca)
	c.n.Add(1)
	return ca
}

// evictLocked drops up to n idle accounts, the least recently used first as
// before, but from one group: the accounts not verified while any of them is
// idle, the verified ones only when none is. So new tokens evict each other
// and leave real users' accounts alone, even when fewer than n of them are
// idle (some are being checked). Accounts in flight or active are never dropped. It
// runs under mu, which only other misses wait for; lookups of cached tokens
// go on meanwhile. Each account's inflight, state and lastUsed are read
// once; ties in lastUsed at the cut are broken arbitrarily, as before.
func (c *clientAccounts) evictLocked(n int) {
	all, unverified := c.buf[:0], 0
	c.m.Range(func(k, v any) bool {
		ca := v.(*clientAcct)
		if a := ca.a; a.inflight.Load() == 0 && ca.active.Load() == 0 {
			e := evictEnt{k.(string), ca, ca.verified(), a.lastUsed.Load()}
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
		c.dropLocked(e.k, e.ca)
	}
	clear(all) // keep no tokens or accounts alive in the scratch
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

// sweep drops accounts unused for clientIdle, unless in flight or active.
func (c *clientAccounts) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m.Range(func(k, v any) bool {
		ca := v.(*clientAcct)
		if a := ca.a; a.inflight.Load() == 0 && now.UnixNano()-a.lastUsed.Load() > int64(clientIdle) {
			c.dropLocked(k.(string), ca)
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
// first-time check for a token not verified found no free slot (see
// ensureCatalog). On false the error has been written and the account is nil.
//
// For a token not verified, the GitHub work the handler would do is done
// here. A request that will go to Copilot needs a credential; when the
// account has none (its check failed a moment ago for a reason other than a
// refusal, so ensureCatalog let the request go on; or GitHub refused the
// token after it had a list, and the credential was dropped) admit fetches
// it, a first-time check with what is left of the request's wait for a slot.
// A refusal is then answered here in the endpoint's shape, and the handler
// finds the credential cached; when the fetch fails otherwise admit answers
// 502 as the handler would have, and the handler does not ask GitHub again.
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
	err := s.ensureCatalog(r.Context(), ca)
	switch {
	case errors.Is(err, errCredRejected), errors.Is(err, errCheckBusy):
	case !ca.verified() && sendsUpstream(r, ep):
		_, err = ca.a.credential(checkBy(r.Context(), start.Add(s.checkWait)), s.gh, false)
	default:
		err = nil // a fetch that failed for another reason lets the request go on
	}
	if err == nil {
		return ca, true
	}
	if errors.Is(err, errCredRejected) {
		s.writeError(w, ep, 401, typ, "GitHub rejected the token, or the account has no Copilot access")
		return nil, false
	}
	le := logEntry{ep: ep.String(), acct: ca.a.id}
	if le.id = r.Header.Get("X-Request-Id"); le.id == "" {
		le.id = newUUID()
	}
	switch {
	case errors.Is(err, errCheckBusy):
		s.writeCheckBusy(w, ep, &le, start)
	case r.Context().Err() != nil:
		le.status, le.err, le.dur = 499, "client canceled", time.Since(start)
		s.logAccess(&le)
	default: // as dispatch answers a credential that fails there
		s.stats.tokenRefresh.add("error")
		s.writeError(w, ep, 502, "api_error", "Copilot request failed: "+clientErrText(err)) // le.err has the detail
		le.status, le.err, le.dur = 502, err.Error(), time.Since(start)
		s.logAccess(&le)
	}
	if r.Method == http.MethodPost {
		s.stats.observe(ep, &le) // as the POST handlers count their refusals
	}
	return nil, false
}

// sendsUpstream reports whether the request's handler sends it to Copilot,
// and so needs the account's credential: every POST but the two count_tokens,
// which only estimate (Gemini's comes as epGemini, by its path).
func sendsUpstream(r *http.Request, ep endpoint) bool {
	return r.Method == http.MethodPost && ep != epCount && ep != epGeminiCount && !strings.HasSuffix(r.URL.Path, ":countTokens")
}

// writeCheckBusy answers a request whose first-time check found no free slot
// within checkWait: 503 with Retry-After: 5 in the entry protocol's shape,
// logged as the handlers log a request they refuse. le.id is set.
func (s *server) writeCheckBusy(w http.ResponseWriter, ep endpoint, le *logEntry, start time.Time) {
	w.Header().Set("Retry-After", "5")
	s.writeError(w, ep, 503, "overloaded_error", "server busy, retry later")
	le.status, le.err, le.dur = 503, errCheckBusy.Error(), time.Since(start)
	s.logAccess(le)
}

// checkSlots holds one value per first-time check in progress, at most
// firstCheckMax (server.checks; githubClient.checks is the same channel).
type checkSlots chan struct{}

// begin takes a first-time check slot for a, waiting up to wait and no longer
// than ctx; false when none came free. While it holds the slot the account
// counts as in flight, so eviction does not drop it mid-check (which would
// lose the result and let the next request for the token check again).
func (cs checkSlots) begin(ctx context.Context, a *account, wait time.Duration) bool {
	select {
	case cs <- struct{}{}:
	default:
		if wait <= 0 {
			return false
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case cs <- struct{}{}:
		case <-t.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
	a.inflight.Add(1)
	return true
}

func (cs checkSlots) end(a *account) {
	a.inflight.Add(-1)
	<-cs
}

// checkKey carries a checkOpt in a context, for credential (see firstCheck).
type checkKey struct{}

// checkOpt says how a GitHub call for a token not verified gets its slot:
// a background refresh takes none; a request's check waits until by, its
// deadline for a slot (checkWait after the request reached admit).
type checkOpt struct {
	by         time.Time
	background bool
}

func checkBy(ctx context.Context, by time.Time) context.Context {
	return context.WithValue(ctx, checkKey{}, checkOpt{by: by})
}

func inBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkKey{}, checkOpt{background: true})
}

// firstCheck is called by credential, holding a.exch, before it asks GitHub
// for a's credential. When a's token is not verified that call is a
// first-time check: firstCheck takes a slot (held reports it; the caller
// ends it once GitHub has answered), waiting until the deadline ctx carries
// (checkBy), or until by when it carries none; errCheckBusy when none came
// free. Requests for the same token wait on a.exch holding no slot, so a
// slot holder waits only for GitHub. Background refreshes (inBackground) and
// verified tokens take none.
func (c *githubClient) firstCheck(ctx context.Context, a *account, by time.Time) (held bool, err error) {
	if c.checks == nil || a.owner == nil || a.owner.verified() {
		return false, nil
	}
	switch o, _ := ctx.Value(checkKey{}).(checkOpt); {
	case o.background:
		return false, nil
	case !o.by.IsZero():
		by = o.by
	}
	if !c.checks.begin(ctx, a, time.Until(by)) {
		return false, errCheckBusy
	}
	return true, nil
}

// ensureCatalog loads the account's model list. The first request of a new
// token waits for it (which also exchanges the token, so a bad one is found
// here); later refreshes run in the background.
//
// An account without a list fetches it in the request, under catMu: the
// requests for a token whose fetch is in progress wait on catMu holding no
// slot, and find the result when they get it. The fetch's GitHub calls for a
// token not verified are first-time checks (firstCheck), with a slot waited
// for until checkWait after the request came (errCheckBusy if none came free;
// then nothing is recorded, and the next request for the token tries again,
// until its own deadline).
// Verified accounts never touch the slots, nor do background refreshes. The
// catalogWaitMax budget covers the wait for a slot and the fetch. An account
// with a list takes the fast path even when refused since (admit makes the
// GitHub calls its request needs, as first-time checks).
func (s *server) ensureCatalog(ctx context.Context, ca *clientAcct) error {
	now := time.Now().UnixNano()
	if good := ca.catGood.Load(); good != 0 {
		if now-good > int64(catalogTTL) && now-ca.catAt.Load() > int64(catalogRetry) && ca.catMu.TryLock() {
			go func() {
				defer ca.catMu.Unlock()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_ = s.loadCatalog(inBackground(ctx), ca)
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
	return s.loadCatalog(checkBy(ctx, slotBy), ca)
}

func (s *server) loadCatalog(ctx context.Context, ca *clientAcct) error {
	start := time.Now().UnixNano()
	rows, err := s.fetchModelRows(ctx, ca.a)
	if errors.Is(err, errCheckBusy) {
		return err // GitHub was not asked: nothing to record
	}
	ca.catAt.Store(start)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errCredRejected) {
			logEvent("model catalog fetch failed", "acct", ca.a.id, "err", err.Error())
		}
		// a failure that is not a refusal tells nothing about the token: a
		// token refused before stays refused (and not verified) until GitHub
		// accepts it again
		if errors.Is(err, errCredRejected) {
			ca.reject.Store(true)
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
// The renewals take no first-time check slot: only an account GitHub gave a
// credential to has one to renew.
func (s *server) maintain(ctx context.Context) {
	var running sync.Map
	ctx = inBackground(ctx)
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
