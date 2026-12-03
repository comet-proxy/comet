package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// rotFile is an append-only log file rotated by size: when a write would push
// it past max bytes, file -> file.1 -> file.2 ... and the oldest beyond keep
// is deleted, so the logs never take more than about (keep+1) * max bytes.
// Writes are serialised by the caller (logMu).
type rotFile struct {
	path string
	max  int64 // 0 = never rotate
	keep int   // rotated files kept
	f    *os.File
	size int64
}

func openRotFile(path string, max int64, keep int) (*rotFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	r := &rotFile{path: path, max: max, keep: keep}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *rotFile) open() error {
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

func (r *rotFile) Write(p []byte) (int, error) {
	if r.f == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.max > 0 && r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			fmt.Fprintln(os.Stderr, "comet: log rotation failed:", err)
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *rotFile) rotate() error {
	r.f.Close()
	r.f = nil
	_ = os.Remove(r.path + "." + strconv.Itoa(r.keep))
	for i := r.keep - 1; i >= 1; i-- {
		_ = os.Rename(r.path+"."+strconv.Itoa(i), r.path+"."+strconv.Itoa(i+1))
	}
	if err := os.Rename(r.path, r.path+".1"); err != nil && !os.IsNotExist(err) {
		_ = r.open()
		return err
	}
	return r.open()
}

// reopen closes and reopens the file (SIGHUP, for external logrotate).
func (r *rotFile) reopen() {
	logMu.Lock()
	defer logMu.Unlock()
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
	if err := r.open(); err != nil {
		fmt.Fprintln(os.Stderr, "comet: cannot reopen log file:", err)
	}
}

// setupLogFile sends all log lines to the file instead of stderr.
func setupLogFile(c *Config) (*rotFile, error) {
	if c.LogFile == "" {
		return nil, nil
	}
	r, err := openRotFile(c.LogFile, c.LogMaxSize, c.LogMaxFiles)
	if err != nil {
		return nil, err
	}
	logMu.Lock()
	logOut = r
	logMu.Unlock()
	return r, nil
}

var _ io.Writer = (*rotFile)(nil)
