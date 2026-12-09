package main

// The token-to-account cache as it was before lookups of cached tokens stopped
// taking the global lock (ce8180b). Kept word for word, apart from the names,
// as the reference for clients_conc_test.go: the new eviction must pick the
// same accounts on a quiescent cache. Nothing here calls the code it is the
// reference for.

import (
	"sort"
	"sync"
)

type refClientAccounts struct {
	mu sync.Mutex
	m  map[string]*clientAcct
}

func (c *refClientAccounts) get(token string) *clientAcct {
	if _, ok := classifyToken(token); !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ca := c.m[token]; ca != nil {
		return ca
	}
	a, ok := newAccount(token)
	if !ok {
		return nil
	}
	if c.m == nil {
		c.m = map[string]*clientAcct{}
	}
	if len(c.m) >= clientAcctMax {
		c.evictLocked(clientAcctMax / 4)
	}
	ca := &clientAcct{a: a}
	c.m[token] = ca
	return ca
}

// evictLocked drops up to n of the least recently used idle accounts.
func (c *refClientAccounts) evictLocked(n int) {
	type ent struct {
		k    string
		used int64
	}
	es := make([]ent, 0, len(c.m))
	for k, ca := range c.m {
		if ca.a.inflight.Load() == 0 {
			es = append(es, ent{k, ca.a.lastUsed.Load()})
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].used < es[j].used })
	for _, e := range es[:min(len(es), n)] {
		delete(c.m, e.k)
	}
}
