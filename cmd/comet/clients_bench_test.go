package main

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// Token-to-account lookups from many goroutines at once, as a busy server
// makes them. Measured under GOMAXPROCS=4; see DESIGN.md 4.1.

func benchTokens(n int, prefix string) []string {
	ts := make([]string, n)
	for i := range ts {
		ts[i] = prefix + strconv.Itoa(i) + "_abcdefghijklmnopqrstuvwxyz0123"
	}
	return ts
}

// Every lookup hits: a full cache of distinct tokens, each goroutine walking
// it from its own starting point.
func BenchmarkClientGetParallel(b *testing.B) {
	var c clientAccounts
	ts := benchTokens(clientAcctMax, "gho_hit")
	for _, t := range ts {
		c.get(t)
	}
	var seed atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(seed.Add(397))
		for pb.Next() {
			if c.get(ts[i%len(ts)]) == nil {
				b.Fatal("lookup")
			}
			i++
		}
	})
	if c.count() != clientAcctMax {
		b.Fatalf("count %d", c.count())
	}
}

// Mostly hits with a steady trickle of new tokens (one lookup in 256) on a
// full cache, so eviction runs every 256 new tokens. Each lookup stamps
// lastUsed as admit does, so the hot tokens stay and the new ones age out.
func BenchmarkClientGetParallelChurn(b *testing.B) {
	var c clientAccounts
	hot := benchTokens(clientAcctMax/2, "gho_hot")
	for _, t := range benchTokens(clientAcctMax, "gho_cold") {
		c.get(t).a.lastUsed.Store(1)
	}
	for _, t := range hot {
		c.get(t).a.lastUsed.Store(time.Now().UnixNano())
	}
	var seed, fresh atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(seed.Add(397))
		for pb.Next() {
			t := hot[i%len(hot)]
			if i%256 == 0 {
				t = "gho_new" + strconv.FormatInt(fresh.Add(1), 10)
			}
			ca := c.get(t)
			if ca == nil {
				b.Fatal("lookup")
			}
			ca.a.lastUsed.Store(time.Now().UnixNano())
			i++
		}
	})
	if n := c.count(); n > clientAcctMax {
		b.Fatalf("count %d", n)
	}
}
