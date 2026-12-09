//go:build unix

package main

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// lockState is what this process knows of one lock file.
type lockState struct {
	skipUntil atomic.Int64 // unix nanos: not tried before then (a wait ran out)
	logged    atomic.Bool  // the timeout was logged; cleared when the lock is had again
}

var lockStates sync.Map // lock path → *lockState; one per shared directory

// lockFile takes an exclusive lock on path (created if missing), shared with
// other processes; the returned function releases it. It waits at most b's
// wait, polling: a blocking flock cannot be given up. When the wait runs out
// it reports false, and so does every call for b's skip after that without
// trying: the caller goes on without the shared file and writes nothing there,
// and a stuck holder costs one wait, not one per request. A file that cannot
// be opened or locked at all (no flock on its file system) is no lock to wait
// for: it reports true without one, as where flock is missing.
func lockFile(path string, b lockBound) (unlock func(), ok bool) {
	wait, skip := b.wait, b.skip
	if wait <= 0 {
		wait = sharedLockWait
	}
	if skip <= 0 {
		skip = sharedLockSkip
	}
	v, known := lockStates.Load(path)
	if !known {
		v, _ = lockStates.LoadOrStore(path, new(lockState))
	}
	st := v.(*lockState)
	start := time.Now()
	if start.UnixNano() < st.skipUntil.Load() {
		sharedLockSkips.Add(1)
		return nil, false
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return func() {}, true
	}
	fd := int(f.Fd())
	for pause := time.Millisecond; ; pause = min(2*pause, 20*time.Millisecond) {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if st.logged.Swap(false) {
				logEvent("shared lock taken again", "lock", path)
			}
			return func() {
				_ = syscall.Flock(fd, syscall.LOCK_UN)
				f.Close()
			}, true
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return func() {}, true
		}
		now := time.Now()
		if now.UnixNano() < st.skipUntil.Load() { // another wait here ran out meanwhile
			f.Close()
			sharedLockSkips.Add(1)
			return nil, false
		}
		left := wait - now.Sub(start)
		if left <= 0 {
			break
		}
		time.Sleep(min(pause, left))
	}
	f.Close()
	st.skipUntil.Store(time.Now().Add(skip).UnixNano())
	sharedLockTimeouts.Add(1)
	if !st.logged.Swap(true) {
		logEvent("shared lock timed out, going on without the shared files", "lock", path,
			"wait", wait.String(), "skip", skip.String())
	}
	return nil, false
}
