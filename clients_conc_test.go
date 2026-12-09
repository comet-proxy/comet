package main

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func cachedTokens(c *clientAccounts) []string {
	var ks []string
	for _, ca := range c.list() {
		ks = append(ks, ca.a.gh)
	}
	slices.Sort(ks)
	return ks
}

func refTokens(c *refClientAccounts) []string {
	var ks []string
	for k := range c.m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// fillBoth puts the same tokens, with the same lastUsed and inflight, in the
// new cache and in the reference.
func fillBoth(t *testing.T, rng *rand.Rand, n int, used func(i int) int64) (*clientAccounts, *refClientAccounts) {
	t.Helper()
	c, ref := &clientAccounts{}, &refClientAccounts{}
	for i := range n {
		tok := "gho_ev" + strconv.Itoa(i)
		a, b := c.get(tok), ref.get(tok)
		u := used(i)
		a.a.lastUsed.Store(u)
		b.a.lastUsed.Store(u)
		if rng.IntN(5) == 0 {
			a.a.inflight.Store(1)
			b.a.inflight.Store(1)
		}
	}
	if c.count() != n || len(ref.m) != n {
		t.Fatalf("filled %d and %d, want %d", c.count(), len(ref.m), n)
	}
	return c, ref
}

// On a quiescent cache the new eviction drops exactly the accounts the old
// one dropped: the n idle accounts with the smallest lastUsed.
func TestClientEvictMatchesRef(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for _, size := range []int{0, 1, 10, 300, clientAcctMax} {
		for _, n := range []int{0, 1, 7, clientAcctMax / 4, clientAcctMax * 2} {
			perm := rng.Perm(size) // distinct lastUsed: the set is fully determined
			c, ref := fillBoth(t, rng, size, func(i int) int64 { return int64(perm[i]) + 1 })
			c.mu.Lock()
			c.evictLocked(n)
			c.mu.Unlock()
			ref.evictLocked(n)
			got, want := cachedTokens(c), refTokens(ref)
			if !slices.Equal(got, want) {
				t.Fatalf("size %d n %d: kept %d accounts, reference kept %d", size, n, len(got), len(want))
			}
			if c.count() != len(want) {
				t.Fatalf("size %d n %d: count %d, want %d", size, n, c.count(), len(want))
			}
		}
	}
}

// With ties in lastUsed both pick arbitrarily among the tied accounts at the
// cut, so compare what is determined: how many go, the lastUsed values that
// go, and that no account in flight goes.
func TestClientEvictTiesMatchRef(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20 {
		c, ref := fillBoth(t, rng, clientAcctMax, func(int) int64 { return int64(rng.IntN(40)) })
		before := map[string]int64{}
		var busy []*clientAcct
		for _, ca := range c.list() {
			before[ca.a.gh] = ca.a.lastUsed.Load()
			if ca.a.inflight.Load() != 0 {
				busy = append(busy, ca)
			}
		}
		c.mu.Lock()
		c.evictLocked(clientAcctMax / 4)
		c.mu.Unlock()
		ref.evictLocked(clientAcctMax / 4)
		evictedUsed := func(kept []string) []int64 {
			in := map[string]bool{}
			for _, k := range kept {
				in[k] = true
			}
			var us []int64
			for k, u := range before {
				if !in[k] {
					us = append(us, u)
				}
			}
			slices.Sort(us)
			return us
		}
		got, want := evictedUsed(cachedTokens(c)), evictedUsed(refTokens(ref))
		if !slices.Equal(got, want) {
			t.Fatalf("evicted lastUsed %v, reference %v", got, want)
		}
		for _, ca := range busy {
			if v, ok := c.m.Load(ca.a.gh); !ok || v != ca {
				t.Fatal("evicted an account in flight")
			}
		}
	}
}

// Through get: a full cache and one new token evicts the same accounts as
// the reference, and the new token is cached.
func TestClientGetEvictsLikeRef(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	perm := rng.Perm(clientAcctMax)
	c, ref := fillBoth(t, rng, clientAcctMax, func(i int) int64 { return int64(perm[i]) + 1 })
	a, b := c.get("gho_newcomer"), ref.get("gho_newcomer")
	if a == nil || b == nil || c.get("gho_newcomer") != a {
		t.Fatal("new token not cached")
	}
	if got, want := cachedTokens(c), refTokens(ref); !slices.Equal(got, want) {
		t.Fatalf("kept %d accounts, reference kept %d", len(got), len(want))
	}
}

// Many goroutines look up cached, new and invalid tokens while sweep, list
// and count run. Every token has one account at a time: goroutines racing
// on a token never seen get the same account, accounts in flight are never
// dropped, the cache never holds more than clientAcctMax, and count agrees
// with list.
func TestClientAccountsConcurrent(t *testing.T) {
	const (
		workers = 16
		rounds  = 40
		burst   = 200
	)
	var c clientAccounts
	pinned := map[string]*clientAcct{}
	for i := range 32 {
		tok := "gho_pinned" + strconv.Itoa(i)
		ca := c.get(tok)
		ca.a.inflight.Store(1) // in flight for the whole test, and the oldest: never evicted or swept
		pinned[tok] = ca
	}
	pinnedToks := make([]string, 0, len(pinned))
	for k := range pinned {
		pinnedToks = append(pinnedToks, k)
	}

	var stop atomic.Bool
	var fail atomic.Value
	failf := func(s string) { fail.CompareAndSwap(nil, s) }
	var bg sync.WaitGroup
	bg.Go(func() { // readers that never mutate: run through every phase
		for !stop.Load() {
			if n := c.count(); n > clientAcctMax {
				failf("count " + strconv.Itoa(n))
			}
			if l := c.list(); len(l) > clientAcctMax {
				failf("list " + strconv.Itoa(len(l)))
			}
		}
	})
	bg.Go(func() { // hits on accounts that must never change
		for i := 0; !stop.Load(); i++ {
			tok := pinnedToks[i%len(pinnedToks)]
			if c.get(tok) != pinned[tok] {
				failf("pinned account replaced")
			}
		}
	})

	var fresh atomic.Int64
	for round := range rounds {
		// Race phase: every worker asks for the same token never seen.
		tok := "ghu_race" + strconv.Itoa(round)
		got := make([]*clientAcct, workers)
		var start, wg sync.WaitGroup
		start.Add(1)
		for w := range workers {
			wg.Go(func() {
				start.Wait()
				got[w] = c.get(tok)
				got[w].a.lastUsed.Store(time.Now().UnixNano())
			})
		}
		start.Done()
		wg.Wait()
		for _, ca := range got {
			if ca == nil || ca != got[0] || ca.a.gh != tok {
				t.Fatalf("round %d: racing requests got different accounts", round)
			}
		}
		if c.get(tok) != got[0] {
			t.Fatalf("round %d: racing token not cached", round)
		}

		// Burst phase: a mix of hits, new tokens (which evict), invalid
		// values and sweeps.
		for w := range workers {
			wg.Go(func() {
				rng := rand.New(rand.NewPCG(uint64(round), uint64(w)))
				for i := range burst {
					switch r := rng.IntN(16); {
					case r < 2:
						nt := "github_pat_new" + strconv.FormatInt(fresh.Add(1), 10)
						ca := c.get(nt)
						if ca == nil || ca.a.gh != nt {
							failf("new token")
							return
						}
						if rng.IntN(4) == 0 {
							ca.a.lastUsed.Store(1) // old enough to sweep
						} else {
							ca.a.lastUsed.Store(time.Now().UnixNano())
						}
					case r < 4:
						if c.get("sk-not-github"+strconv.Itoa(i)) != nil || c.get("") != nil {
							failf("non-GitHub value made an account")
						}
					case r < 5 && w == 0:
						c.sweep(time.Now())
					default:
						pt := pinnedToks[rng.IntN(len(pinnedToks))]
						if c.get(pt) != pinned[pt] {
							failf("pinned account replaced")
						}
						if ca := c.get(tok); ca == nil || ca.a.gh != tok {
							failf("race token lookup")
						}
					}
				}
			})
		}
		wg.Wait()
		if s := fail.Load(); s != nil {
			break
		}
	}
	stop.Store(true)
	bg.Wait()
	if s := fail.Load(); s != nil {
		t.Fatal(s)
	}

	l := c.list()
	if len(l) != c.count() || len(l) > clientAcctMax {
		t.Fatalf("list %d, count %d", len(l), c.count())
	}
	seen := map[*clientAcct]bool{}
	for _, ca := range l {
		if seen[ca] || c.get(ca.a.gh) != ca {
			t.Fatal("listed account not the one cached under its token")
		}
		seen[ca] = true
	}
	for tok, ca := range pinned {
		if !seen[ca] || c.get(tok) != ca {
			t.Fatal("account in flight was dropped")
		}
	}
}
