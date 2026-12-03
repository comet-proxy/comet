package main

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type pool struct {
	accounts atomic.Pointer[[]*account]
	rr       atomic.Uint64
	now      func() time.Time
}

func newPool() *pool {
	p := &pool{now: time.Now}
	empty := []*account{}
	p.accounts.Store(&empty)
	return p
}

func (p *pool) list() []*account { return *p.accounts.Load() }

type tokenLine struct{ token, label string }

// parseTokens: one token per line, optional label after whitespace, '#' comments.
func parseTokens(data []byte) []tokenLine {
	var out []tokenLine
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) == 0 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		tl := tokenLine{token: f[0]}
		if len(f) > 1 {
			tl.label = strings.Join(f[1:], " ")
		}
		out = append(out, tl)
	}
	return out
}

// setTokens replaces the account list; accounts whose token is still present
// keep their credential, cooldowns and counters.
func (p *pool) setTokens(lines []tokenLine) (added, removed int) {
	old := map[string]*account{}
	for _, a := range p.list() {
		old[a.gh] = a
	}
	next := make([]*account, 0, len(lines))
	for _, tl := range lines {
		if a, ok := old[tl.token]; ok {
			label := tl.label
			a.label.Store(&label)
			next = append(next, a)
			delete(old, tl.token)
			continue
		}
		a, ok := newAccount(tl.token, tl.label)
		if !ok {
			logEvent("skipping unrecognised token (expected gho_, ghu_ or github_pat_)", "label", tl.label)
			continue
		}
		next = append(next, a)
		added++
	}
	p.accounts.Store(&next)
	return added, len(old)
}

// tokenSource loads tokens from the file plus inline tokens and watches the file.
type tokenSource struct {
	path    string
	inline  []tokenLine
	p       *pool
	lastMod time.Time
	lastSz  int64
	loaded  bool
}

func (ts *tokenSource) load(force bool) {
	var lines []tokenLine
	if ts.path != "" {
		st, err := os.Stat(ts.path)
		switch {
		case err == nil:
			if !force && ts.loaded && st.ModTime().Equal(ts.lastMod) && st.Size() == ts.lastSz {
				return
			}
			data, err := os.ReadFile(ts.path)
			if err != nil {
				logEvent("cannot read tokens file, keeping current accounts", "path", ts.path, "err", err.Error())
				return
			}
			if st.Mode().Perm()&0o004 != 0 {
				logEvent("warning: tokens file is world-readable", "path", ts.path)
			}
			ts.lastMod, ts.lastSz = st.ModTime(), st.Size()
			lines = parseTokens(data)
		case os.IsNotExist(err):
			if ts.loaded && !ts.lastMod.IsZero() {
				logEvent("tokens file disappeared, keeping current accounts", "path", ts.path)
				return
			}
			if ts.loaded && !force {
				return
			}
		default:
			logEvent("cannot stat tokens file", "path", ts.path, "err", err.Error())
			return
		}
	}
	lines = append(lines, ts.inline...)
	added, removed := ts.p.setTokens(lines)
	if !ts.loaded || added > 0 || removed > 0 {
		logEvent("accounts loaded", "total", itoa(len(ts.p.list())), "added", itoa(added), "removed", itoa(removed))
	}
	ts.loaded = true
}

func (ts *tokenSource) watch(ctx context.Context, every time.Duration) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	var tick <-chan time.Time
	if every > 0 {
		t := time.NewTicker(every)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			signal.Stop(hup)
			return
		case <-tick:
			ts.load(false)
		case <-hup:
			ts.load(true)
		}
	}
}

func mix64(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	return x
}

// pick returns up to maxTries accounts to try in order. With a session key,
// rendezvous hashing keeps a conversation on the same account (Copilot's
// prompt cache is per account) and only moves it while that account cools.
// Without one, the least-loaded account goes first.
func (p *pool) pick(sess uint64, model string, maxTries int) []*account {
	all := p.list()
	if len(all) == 0 || maxTries <= 0 {
		return nil
	}
	now := p.now()
	type cand struct {
		a     *account
		score uint64
	}
	var stack [16]cand
	cands := stack[:0]
	for _, a := range all {
		if !a.available(now, model) || !a.serves(model) {
			continue
		}
		cands = append(cands, cand{a: a})
	}
	if len(cands) == 0 {
		return nil
	}
	if sess != 0 {
		for i := range cands {
			cands[i].score = mix64(sess ^ cands[i].a.idHash)
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].score > cands[j].score })
	} else {
		start := int(p.rr.Add(1) % uint64(len(cands)))
		best := -1
		var bestLoad int32
		for k := 0; k < len(cands); k++ {
			i := (start + k) % len(cands)
			if l := cands[i].a.inflight.Load(); best < 0 || l < bestLoad {
				best, bestLoad = i, l
			}
		}
		// best first, then round-robin order from start
		rot := make([]cand, 0, len(cands))
		rot = append(rot, cands[best])
		for k := 0; k < len(cands); k++ {
			if i := (start + k) % len(cands); i != best {
				rot = append(rot, cands[i])
			}
		}
		cands = rot
	}
	n := min(maxTries, len(cands))
	out := make([]*account, n)
	for i := 0; i < n; i++ {
		out[i] = cands[i].a
	}
	return out
}

// soonest returns how long until any account could serve the model again.
func (p *pool) soonest(model string) time.Duration {
	now := p.now()
	best := time.Duration(-1)
	for _, a := range p.list() {
		if !a.serves(model) {
			continue
		}
		if d := a.coolRemaining(now, model); best < 0 || d < best {
			best = d
		}
	}
	if best < 0 {
		return 0
	}
	return best
}

func (p *pool) anyAvailable() bool {
	now := p.now()
	for _, a := range p.list() {
		if a.available(now, "") {
			return true
		}
	}
	return false
}
