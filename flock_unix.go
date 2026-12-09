//go:build unix

package main

import (
	"errors"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// lockState is what this process knows of one lock file.
type lockState struct {
	// turn lets one caller of this process at a time at the file; the others
	// queue for it in arrival order, instead of all polling the file
	turn      chan struct{}
	skipUntil atomic.Int64 // lockClock: until then the lock is tried once, not waited for
	logged    atomic.Bool  // the timeout was logged; cleared when the lock is had again
}

var (
	lockStates sync.Map     // lock path → *lockState; one per shared directory
	lockEpoch  = time.Now() // lockClock's zero
)

// lockClock is a monotonic time in nanoseconds, for skipUntil.
func lockClock() int64 { return int64(time.Since(lockEpoch)) }

// lockFile takes an exclusive lock on path (created if missing), shared with
// other processes; the returned function releases it, once however often it
// is called. It waits at most b's wait: the callers of this process take
// turns in arrival order, and the one whose turn it is polls the file (a
// blocking flock cannot be given up), at jittered intervals. When the wait
// runs out it reports false, and for b's skip after that the lock is tried
// once and not waited for: a stuck holder costs one wait per skip, not one per
// request, and a holder that resumed (or was killed) ends the skip at the
// next try. On false the caller goes on without the shared file. A wait that
// runs out queued behind another caller of this process reports false too,
// without starting a skip: that caller's wait decides. A file that cannot be
// opened or locked at all (no flock on its file system) is no lock to wait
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
		v, _ = lockStates.LoadOrStore(path, &lockState{turn: make(chan struct{}, 1)})
	}
	st := v.(*lockState)
	deadline := time.Now().Add(wait)
	select {
	case st.turn <- struct{}{}:
	default:
		t := time.NewTimer(wait)
		select {
		case st.turn <- struct{}{}:
			t.Stop()
		case <-t.C:
			sharedLockTimeouts.Add(1)
			return nil, false
		}
	}
	var f *os.File
	var once sync.Once
	unlock = func() {
		once.Do(func() {
			if f != nil {
				// before Close: a child forked meanwhile holds the file until it execs
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}
			<-st.turn
		})
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return unlock, true
	}
	skipping := lockClock() < st.skipUntil.Load()
	for pause := time.Millisecond; ; pause = min(2*pause, 20*time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			st.skipUntil.Store(0)
			if st.logged.Swap(false) {
				logEvent("shared lock taken again", "lock", path)
			}
			return unlock, true
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			f = nil
			return unlock, true
		}
		if skipping {
			f.Close()
			f = nil
			unlock()
			sharedLockSkips.Add(1)
			return nil, false
		}
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		// jittered, so that the instances' polls do not keep meeting
		time.Sleep(min(pause/2+rand.N(pause), left))
	}
	// the skip starts before the turn passes on: the callers queued behind
	// this one each try once and go on
	st.skipUntil.Store(lockClock() + int64(skip))
	f.Close()
	f = nil
	unlock()
	sharedLockTimeouts.Add(1)
	if !st.logged.Swap(true) {
		logEvent("shared lock timed out, going on without the shared files", "lock", path,
			"wait", wait.String(), "skip", skip.String())
	}
	return nil, false
}
