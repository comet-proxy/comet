//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// holdLock takes path's lock through an open file of its own, as a sibling
// instance stuck while holding it would; release (also run at cleanup) lets
// it go.
func holdLock(t *testing.T, path string) (release func()) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { f.Close() }) }
	t.Cleanup(release)
	return release
}

// within runs f and returns how long it took; it fails the test when f has
// not returned after d (a wait for the lock without bound), releasing the
// lock so that f can end (and not waiting for f past another d).
func within(t *testing.T, d time.Duration, release func(), f func()) time.Duration {
	t.Helper()
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
		return time.Since(start)
	case <-time.After(d):
		release()
		select {
		case <-done:
		case <-time.After(d):
		}
		t.Fatalf("still waiting for the lock after %v", d)
		return 0
	}
}

func noTempFiles(t *testing.T, dir string) {
	t.Helper()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
}

// counts reads the two lock counters; the tests that use it are serial.
func counts() (timeouts, skips uint64) { return sharedLockTimeouts.Load(), sharedLockSkips.Load() }

func wantCounts(t *testing.T, t0, s0 uint64, timeouts, skips uint64) {
	t.Helper()
	if t1, s1 := counts(); t1-t0 != timeouts || s1-s0 != skips {
		t.Fatalf("%d timeouts, %d skips; want %d, %d", t1-t0, s1-s0, timeouts, skips)
	}
}

// A sibling stuck while holding the shared directory's lock: an update gives
// up after the wait and writes nothing; within the skip after that it tries
// once and does not wait, however long the wait allowed; a refused
// credential is deleted all the same.
func TestSharedCacheLockBusy(t *testing.T) {
	dir := t.TempDir()
	const wait = 30 * time.Millisecond
	c := &sharedCache{dir: dir, lock: lockBound{wait: wait, skip: time.Hour}}
	c.update("gho_one", func(e *sharedEntry) { e.Bearer = "old" })
	c.update("gho_two", func(e *sharedEntry) { e.Bearer = "refused" })
	release := holdLock(t, filepath.Join(dir, ".lock"))
	t0, s0 := counts()

	called := false
	set := func(e *sharedEntry) { called = true; e.Bearer = "new" }
	if d := within(t, 3*time.Second, release, func() { c.update("gho_one", set) }); d < wait {
		t.Fatalf("gave up after %v, before the wait (%v)", d, wait)
	}
	if called {
		t.Fatal("updated without the lock")
	}
	if e, _ := c.load("gho_one"); e.Bearer != "old" {
		t.Fatalf("entry %+v", e)
	}
	wantCounts(t, t0, s0, 1, 0)

	c.lock.wait = time.Hour
	within(t, 3*time.Second, release, func() { c.update("gho_one", set) })
	if called {
		t.Fatal("updated without the lock")
	}
	within(t, 3*time.Second, release, func() { c.remove("gho_two") })
	if _, ok := c.load("gho_two"); ok {
		t.Fatal("refused credential not removed")
	}
	wantCounts(t, t0, s0, 1, 2)
	noTempFiles(t, dir)
}

// The skip ends with its time: with the lock still held, the next update
// waits again.
func TestSharedCacheLockSkipEnds(t *testing.T) {
	dir := t.TempDir()
	const wait = 20 * time.Millisecond
	c := &sharedCache{dir: dir, lock: lockBound{wait: wait, skip: time.Millisecond}}
	release := holdLock(t, filepath.Join(dir, ".lock"))
	t0, s0 := counts()
	within(t, 3*time.Second, release, func() { c.update("gho_x", func(e *sharedEntry) {}) })
	time.Sleep(2 * time.Millisecond) // past the skip
	if d := within(t, 3*time.Second, release, func() { c.update("gho_x", func(e *sharedEntry) {}) }); d < wait {
		t.Fatalf("did not wait (%v): the skip went on", d)
	}
	wantCounts(t, t0, s0, 2, 0)
}

// The holder lets go while an update waits: the update takes the lock and
// writes, and nothing is counted.
func TestSharedCacheLockReleased(t *testing.T) {
	dir := t.TempDir()
	c := &sharedCache{dir: dir, lock: lockBound{wait: time.Hour, skip: time.Hour}}
	release := holdLock(t, filepath.Join(dir, ".lock"))
	t0, s0 := counts()
	const held = 30 * time.Millisecond
	time.AfterFunc(held, release)
	called := false
	d := within(t, 3*time.Second, release, func() {
		c.update("gho_x", func(e *sharedEntry) { called = true; e.Bearer = "written" })
	})
	if e, _ := c.load("gho_x"); !called || e.Bearer != "written" {
		t.Fatalf("not written once the holder let go: %+v", e)
	}
	if d < held*3/4 {
		t.Fatalf("took the lock after %v, while it was held for %v", d, held)
	}
	wantCounts(t, t0, s0, 0, 0)
}

// Within the skip, a lock that is free again is taken: the update writes, and
// the skip is over (the next wait is waited out again).
func TestSharedCacheLockFreeAgain(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".lock")
	c := &sharedCache{dir: dir, lock: lockBound{wait: 20 * time.Millisecond, skip: time.Hour}}
	release := holdLock(t, lockPath)
	t0, s0 := counts()
	within(t, 3*time.Second, release, func() { c.update("gho_x", func(e *sharedEntry) { e.Bearer = "lost" }) })
	if _, ok := c.load("gho_x"); ok {
		t.Fatal("written without the lock")
	}
	release()
	c.update("gho_x", func(e *sharedEntry) { e.Bearer = "kept" })
	if e, _ := c.load("gho_x"); e.Bearer != "kept" {
		t.Fatalf("not written once the lock is free: %+v", e)
	}
	wantCounts(t, t0, s0, 1, 0)
	release = holdLock(t, lockPath)
	c.lock.wait = 40 * time.Millisecond
	if d := within(t, 3*time.Second, release, func() { c.update("gho_x", func(e *sharedEntry) { e.Bearer = "lost" }) }); d < c.lock.wait {
		t.Fatalf("did not wait (%v): the skip went on", d)
	}
	wantCounts(t, t0, s0, 2, 0)
	noTempFiles(t, dir)
}

// A caller queued in this process behind one whose wait runs out does not
// wait out a wait of its own: it tries once and goes on.
func TestSharedLockQueued(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".lock")
	first := &sharedCache{dir: dir, lock: lockBound{wait: 50 * time.Millisecond, skip: time.Hour}}
	queued := &sharedCache{dir: dir, lock: lockBound{wait: time.Hour, skip: time.Hour}}
	release := holdLock(t, lockPath)
	t0, s0 := counts()
	done := make(chan struct{})
	go func() { defer close(done); first.update("gho_a", func(e *sharedEntry) { e.Bearer = "a" }) }()
	for giveUp := time.After(3 * time.Second); ; { // until first has its turn and waits for the file
		if v, ok := lockStates.Load(lockPath); ok && len(v.(*lockState).turn) == 1 {
			break
		}
		select {
		case <-done:
			t.Fatal("first was done before the second came")
		case <-giveUp:
			release()
			t.Fatal("first never had its turn")
		case <-time.After(time.Millisecond):
		}
	}
	called := false
	within(t, 3*time.Second, release, func() {
		queued.update("gho_b", func(e *sharedEntry) { called = true; e.Bearer = "b" })
	})
	<-done
	if called {
		t.Fatal("updated without the lock")
	}
	wantCounts(t, t0, s0, 1, 1)
}

// Many updates of this process at once, no sibling: every one is written,
// none waits out the wait.
func TestSharedLockBurst(t *testing.T) {
	dir := t.TempDir()
	c := &sharedCache{dir: dir}
	t0, s0 := counts()
	n, per := rounds(256), 4
	var wg sync.WaitGroup
	for g := range n {
		wg.Go(func() {
			gh := fmt.Sprintf("gho_burst%d", g)
			for range per {
				c.update(gh, func(e *sharedEntry) { e.RefreshAt++ })
			}
		})
	}
	wg.Wait()
	for g := range n {
		if e, _ := c.load(fmt.Sprintf("gho_burst%d", g)); e.RefreshAt != int64(per) {
			t.Fatalf("goroutine %d: %d of %d updates written", g, e.RefreshAt, per)
		}
	}
	wantCounts(t, t0, s0, 0, 0)
}

// unlock releases once however often it is called: a second call does not
// release a lock another caller holds since, nor its turn.
func TestLockFileUnlockTwice(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".lock")
	b := lockBound{wait: 50 * time.Millisecond, skip: time.Millisecond}
	nop := func() {}
	u0, ok := lockFile(lockPath, b)
	if !ok {
		t.Fatal("not taken")
	}
	within(t, 3*time.Second, nop, func() { u0(); u0() })
	u1, ok := lockFile(lockPath, b)
	if !ok {
		t.Fatal("not taken after unlock")
	}
	within(t, 3*time.Second, nop, u0)
	probe, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("lock released by a stale unlock: %v", err)
	}
	within(t, 3*time.Second, nop, u1)
	within(t, 3*time.Second, nop, func() {
		if u2, ok := lockFile(lockPath, b); ok {
			u2()
		} else {
			t.Error("not taken after the holder let go")
		}
	})
}

// The client identity is not stored without the lock either.
func TestClientIdentLockBusy(t *testing.T) {
	dir := t.TempDir()
	c := newClientIdent(autoCfg("http://127.0.0.1:1", dir))
	c.lock = lockBound{wait: 20 * time.Millisecond, skip: time.Hour}
	release := holdLock(t, filepath.Join(dir, ".lock"))
	within(t, 3*time.Second, release, func() {
		c.storeShared(sharedIdent{CLIVersion: "1.0.200", Source: sharedFromNPM})
	})
	if _, err := os.Stat(c.sharedFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stored without the lock: %v", err)
	}
	noTempFiles(t, dir)
}

// Requests of a token seen for the first time, while a sibling is stuck
// holding the shared lock: the credential and the catalog are fetched and
// kept in memory, the request is answered without waiting on the lock beyond
// its bound, and nothing is written to the shared directory.
func TestSharedLockBusyRequest(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, []string{"gho_busy"}, func(c *Config) { c.SharedDir = dir })
	h.s.gh.shared.lock = lockBound{wait: 50 * time.Millisecond, skip: time.Hour}
	release := holdLock(t, filepath.Join(dir, ".lock"))
	send := func() (int, string) {
		var st int
		var body string
		within(t, 5*time.Second, release, func() {
			req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/chat/completions", strings.NewReader(`{"model":"chat-m","messages":[]}`))
			req.Header.Set("Authorization", "Bearer gho_busy")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				body = err.Error()
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			st, body = resp.StatusCode, string(b)
		})
		return st, body
	}
	if st, out := send(); st != 200 {
		t.Fatalf("first request: %d %s", st, out)
	}
	asked := h.f.userCalls.Load() + h.f.exchanges.Load() + h.f.modelGets.Load()
	if st, out := send(); st != 200 {
		t.Fatalf("second request: %d %s", st, out)
	}
	if n := h.f.userCalls.Load() + h.f.exchanges.Load() + h.f.modelGets.Load(); n != asked {
		t.Fatalf("credential or catalog not kept in memory: %d upstream calls, then %d", asked, n)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !e.IsDir() && e.Name() != ".lock" { // img/ is the shared image cache's
			t.Fatalf("written without the lock: %s", e.Name())
		}
	}
}
