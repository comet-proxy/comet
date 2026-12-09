package main

import (
	"sync"
	"testing"
)

// logSinks are the log captures of the harnesses alive now. The log hook is
// global (logEvent has no server to tell it whose line it is), so while
// any harness is alive the hook hands every line to all of them: a
// harness of a parallel test sees its own lines and those of the tests
// running beside it, and never loses a line to a harness created after it.
// A test that counts log lines or asserts that a line is absent must not be
// parallel; serial tests run alone and see only their own lines.
var logSinks struct {
	sync.Mutex
	m map[*logCapture]struct{}
}

func broadcastLog(b []byte) {
	logSinks.Lock()
	defer logSinks.Unlock()
	for lc := range logSinks.m {
		lc.mu.Lock()
		lc.buf.Write(b)
		lc.mu.Unlock()
	}
}

// addLogSink sends every line logged from now until the end of the test
// to lc as well.
// The hook is set and cleared while logSinks is held (always logSinks, then
// logHookMu), so a capture added while the last one goes cannot be left
// with no hook.
func addLogSink(t testing.TB, lc *logCapture) {
	logSinks.Lock()
	defer logSinks.Unlock()
	if logSinks.m == nil {
		logSinks.m = map[*logCapture]struct{}{}
	}
	logSinks.m[lc] = struct{}{}
	logHookMu.Lock()
	logHook = broadcastLog
	logHookMu.Unlock()
	t.Cleanup(func() {
		logSinks.Lock()
		defer logSinks.Unlock()
		delete(logSinks.m, lc)
		if len(logSinks.m) == 0 {
			logHookMu.Lock()
			logHook = nil
			logHookMu.Unlock()
		}
	})
}
