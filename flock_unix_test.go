//go:build unix

package main

import (
	"errors"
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
// lock so that f can end.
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
		<-done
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

// A sibling stuck while holding the shared directory's lock: an update gives
// up after the wait and writes nothing; for the skip after that it does not
// wait at all, even once the lock is free; a refused credential is deleted
// all the same.
func TestSharedCacheLockBusy(t *testing.T) {
	dir := t.TempDir()
	const wait = 30 * time.Millisecond
	c := &sharedCache{dir: dir, lock: lockBound{wait: wait, skip: time.Hour}}
	c.update("gho_one", func(e *sharedEntry) { e.Bearer = "old" })
	c.update("gho_two", func(e *sharedEntry) { e.Bearer = "refused" })
	release := holdLock(t, filepath.Join(dir, ".lock"))
	timeouts, skips := sharedLockTimeouts.Load(), sharedLockSkips.Load()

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
	if sharedLockTimeouts.Load() == timeouts {
		t.Fatal("timeout not counted")
	}

	// within the skip: no wait, however long the wait allowed
	c.lock.wait = time.Hour
	within(t, 3*time.Second, release, func() { c.update("gho_one", set) })
	if called {
		t.Fatal("updated without the lock")
	}
	within(t, 3*time.Second, release, func() { c.remove("gho_two") })
	if _, ok := c.load("gho_two"); ok {
		t.Fatal("refused credential not removed")
	}
	if sharedLockSkips.Load()-skips < 2 {
		t.Fatal("skips not counted")
	}
	// the skip decides, not the lock: freed, it is still not tried
	release()
	c.update("gho_one", set)
	if e, _ := c.load("gho_one"); called || e.Bearer != "old" {
		t.Fatalf("written within the skip: %+v", e)
	}
	noTempFiles(t, dir)
}

// Once the holder lets go and the skip has passed, the shared file is
// written again.
func TestSharedCacheLockFreeAgain(t *testing.T) {
	dir := t.TempDir()
	c := &sharedCache{dir: dir, lock: lockBound{wait: 20 * time.Millisecond, skip: time.Millisecond}}
	release := holdLock(t, filepath.Join(dir, ".lock"))
	within(t, 3*time.Second, release, func() { c.update("gho_x", func(e *sharedEntry) { e.Bearer = "lost" }) })
	if _, ok := c.load("gho_x"); ok {
		t.Fatal("written without the lock")
	}
	release()
	time.Sleep(2 * time.Millisecond) // past the skip
	c.update("gho_x", func(e *sharedEntry) { e.Bearer = "kept" })
	if e, _ := c.load("gho_x"); e.Bearer != "kept" {
		t.Fatalf("not written once the lock is free: %+v", e)
	}
	noTempFiles(t, dir)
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
