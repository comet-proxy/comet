package main

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"
)

// Eviction drops accounts nobody has vouched for (never fetched a model list,
// or rejected since) before verified ones, and verified ones only when no
// other account is idle (DESIGN.md 4.1). Within each group the policy is the
// old one, kept in clients_ref_test.go: the least recently used idle
// accounts go first, accounts in flight never.

// fillGroups puts n tokens in a cache, a random mix of verified, rejected and
// never-verified accounts, some in flight (with pin, every one not verified),
// with distinct lastUsed; and the same accounts in two references, one per
// group.
func fillGroups(t *testing.T, rng *rand.Rand, n int, pin bool) (c *clientAccounts, unver, ver *refClientAccounts) {
	t.Helper()
	c, unver, ver = &clientAccounts{}, &refClientAccounts{}, &refClientAccounts{}
	perm := rng.Perm(n)
	for i := range n {
		tok := "gho_grp" + strconv.Itoa(i)
		ca := c.get(tok)
		var good int64
		var rejected bool
		switch rng.IntN(4) {
		case 0: // verified
			good = 1
		case 1: // verified once, rejected since
			good, rejected = 1, true
		case 2: // rejected at its first fetch
			rejected = true
		}
		ca.catGood.Store(good)
		ca.reject.Store(rejected)
		ref := unver
		if good != 0 && !rejected {
			ref = ver
		}
		r := ref.get(tok)
		u := int64(perm[i]) + 1
		ca.a.lastUsed.Store(u)
		r.a.lastUsed.Store(u)
		if rng.IntN(5) == 0 || (pin && ref == unver) {
			ca.a.inflight.Store(1)
			r.a.inflight.Store(1)
		}
	}
	if c.count() != n || len(unver.m)+len(ver.m) != n {
		t.Fatalf("filled %d and %d+%d, want %d", c.count(), len(unver.m), len(ver.m), n)
	}
	return c, unver, ver
}

// Evicting k drops what the old policy drops from the unverified accounts
// alone when one of them is idle, and otherwise what it drops from the
// verified ones alone.
func TestClientEvictGroupsMatchRef(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	for _, size := range []int{0, 1, 2, 10, 300, clientAcctMax} {
		for _, k := range []int{0, 1, 7, clientAcctMax / 4, clientAcctMax * 2} {
			for i := range 6 {
				pin := i%3 == 2 // the unverified all in flight: the verified group's turn
				c, unver, ver := fillGroups(t, rng, size, pin)
				c.mu.Lock()
				c.evictLocked(k)
				c.mu.Unlock()
				idle := 0
				for _, ca := range unver.m {
					if ca.a.inflight.Load() == 0 {
						idle++
					}
				}
				if idle > 0 {
					unver.evictLocked(k)
				} else {
					ver.evictLocked(k)
				}
				want := append(refTokens(unver), refTokens(ver)...)
				slices.Sort(want)
				if got := cachedTokens(c); !slices.Equal(got, want) {
					t.Fatalf("size %d k %d pin %v: kept %d accounts, reference kept %d", size, k, pin, len(got), len(want))
				}
				if c.count() != len(want) {
					t.Fatalf("size %d k %d pin %v: count %d, want %d", size, k, pin, c.count(), len(want))
				}
			}
		}
	}
}

// A cache full of verified accounts and a flood of new tokens, each stamped
// as admit stamps it (newer than every verified account): the first new token
// makes room as before, a quarter of the least recently used; after that the
// flood evicts only its own accounts. The cache never holds more than
// clientAcctMax, and an account in flight stays.
func TestClientFloodKeepsVerified(t *testing.T) {
	var c clientAccounts
	base := time.Now().UnixNano()
	users := make([]*clientAcct, clientAcctMax)
	for i := range users {
		ca := c.get("gho_user" + strconv.Itoa(i))
		ca.catGood.Store(base)
		ca.a.lastUsed.Store(base + int64(i))
		users[i] = ca
	}
	stamp := base + clientAcctMax
	busy := c.get("ghu_busy") // makes room: no unverified account to take yet
	busy.a.lastUsed.Store(1)  // the oldest of all
	busy.a.inflight.Store(1)  // e.g. its first check is running
	cached := func(ca *clientAcct) bool { v, ok := c.m.Load(ca.a.gh); return ok && v == ca }
	for i, ca := range users {
		if want := i >= clientAcctMax/4; cached(ca) != want {
			t.Fatalf("verified account %d cached %v after the first eviction, want %v", i, !want, want)
		}
	}
	for i := range 4 * clientAcctMax {
		stamp++
		c.get([]string{"gho_", "ghu_", "github_pat_"}[i%3] + "flood" + strconv.Itoa(i)).a.lastUsed.Store(stamp)
		if n := c.count(); n > clientAcctMax {
			t.Fatalf("cache grew to %d", n)
		}
	}
	for i, ca := range users[clientAcctMax/4:] {
		if !cached(ca) {
			t.Fatalf("verified account %d evicted while unverified ones were cached", i+clientAcctMax/4)
		}
	}
	if !cached(busy) {
		t.Fatal("account in flight evicted")
	}
}
