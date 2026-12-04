//go:build linux

package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"
)

// TestSDListener: accepting and closing keep working when another process
// switches the shared socket to blocking mode (systemd spawning the other
// instance does that unless NonBlocking=yes).
func TestSDListener(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	f, err := base.(*net.TCPListener).File() // a dup: same open file description
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(f.Fd()))
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := newSDListener(fd)
	if err != nil {
		t.Fatal(err)
	}
	if ln.Addr().String() != base.Addr().String() {
		t.Fatalf("addr %v want %v", ln.Addr(), base.Addr())
	}
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	get := func() {
		t.Helper()
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "ok" {
			t.Fatal(string(b))
		}
	}
	get()
	// what a systemd spawn does to the shared description
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	get() // accepted; the listener makes the socket non-blocking again first
	get()
	closed := make(chan struct{})
	go func() { _ = ln.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung: accept is blocking in the kernel")
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after Close")
	}
}
