package main

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"time"
)

// Self-healing under systemd: with WatchdogSec= set, systemd expects
// WATCHDOG=1 at least that often and otherwise kills the process (SIGABRT,
// so the Go runtime writes every goroutine's stack to the journal) and
// Restart= starts a new one. comet sends it only after a probe passes: the
// account table's lock is free and the handler answers /healthz. A process
// that deadlocks or stalls is replaced; a crash is replaced by Restart=
// anyway. With two instances on one socket the other keeps serving meanwhile.

// watchdogInterval returns how often to ping, or 0 when systemd does not watch us.
func watchdogInterval() time.Duration {
	usec, err := strconv.ParseInt(os.Getenv("WATCHDOG_USEC"), 10, 64)
	if err != nil || usec <= 0 {
		return 0
	}
	if pid, err := strconv.Atoi(os.Getenv("WATCHDOG_PID")); err == nil && pid != os.Getpid() {
		return 0
	}
	return time.Duration(usec) * time.Microsecond / 3
}

func (s *server) watchdog(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if s.probe(every) {
			sdNotify("WATCHDOG=1")
		} else {
			logEvent("watchdog probe failed: not telling systemd we are alive")
		}
	}
}

// probe runs the checks with a deadline; a probe still stuck when the next
// one starts is a hang, and both report false.
func (s *server) probe(timeout time.Duration) bool {
	done := make(chan bool, 1)
	go func() {
		s.clients.mu.Lock()
		//lint:ignore SA2001 only checks the lock can be taken
		s.clients.mu.Unlock()
		w := &probeWriter{h: http.Header{}}
		r, _ := http.NewRequest(http.MethodGet, "/healthz", nil)
		s.ServeHTTP(w, r)
		done <- w.code == 0 || w.code == 200 || (w.code == 503 && s.draining.Load())
	}()
	select {
	case ok := <-done:
		return ok
	case <-time.After(timeout):
		return false
	}
}

type probeWriter struct {
	h    http.Header
	code int
}

func (w *probeWriter) Header() http.Header         { return w.h }
func (w *probeWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *probeWriter) WriteHeader(code int)        { w.code = code }
