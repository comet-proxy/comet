package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestConnBroke(t *testing.T) {
	wrap := func(err error) error { return &url.Error{Op: "Post", URL: "https://x", Err: err} }
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{wrap(errors.New("http2: client connection lost")), true},
		{wrap(errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR, debug=\"\"")), true},
		{wrap(io.EOF), true},
		{wrap(io.ErrUnexpectedEOF), true},
		{wrap(&net.OpError{Op: "read", Err: syscall.ECONNRESET}), true},
		{wrap(&net.OpError{Op: "write", Err: syscall.EPIPE}), true},
		{wrap(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), false},
		{wrap(&net.OpError{Op: "proxyconnect", Err: io.EOF}), false},
		{wrap(errors.New("stream error: stream ID 5; CANCEL; received from peer")), false},
		{wrap(context.Canceled), false},
		{errHeaderTimeout, false},
		{&reachError{who: "GitHub", err: wrap(io.EOF)}, false},
	} {
		if got := connBroke(c.err); got != c.want {
			t.Errorf("connBroke(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// dropFirst breaks the connection of the first n requests to path without an
// answer, and passes everything else to the fake.
func dropFirst(f *fake, path string, n int32) (http.HandlerFunc, *atomic.Int32) {
	var seen atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path && seen.Add(1) <= n {
			_, _ = io.Copy(io.Discard, r.Body)
			c, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				c.Close()
			}
			return
		}
		f.handle(w, r)
	}, &seen
}

func brokenHarness(t *testing.T, path string, n int32, mod func(*Config)) (*harness, *atomic.Int32) {
	f := initFake(t)
	h, seen := dropFirst(f, path, n)
	f.srv = httptest.NewServer(h)
	t.Cleanup(f.srv.Close)
	return newHarnessOn(t, f, []string{"gho_aaa"}, mod), seen
}

func postTest(t *testing.T, h *harness, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gho_aaa")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestResendAfterConnectionBroke(t *testing.T) {
	const body = `{"model":"chat-m","messages":[{"role":"user","content":"hi there"}]}`
	ok := reply{status: 200, body: `{"choices":[{"index":0,"message":{"role":"assistant","content":"yes"},"finish_reason":"stop"}]}`}
	t.Run("once", func(t *testing.T) {
		h, seen := brokenHarness(t, "/chat/completions", 1, nil)
		h.f.push("gho_aaa", ok)
		h.f.push("cop-gho_aaa", ok)
		st, b := postTest(t, h, "/v1/chat/completions", body)
		if st != 200 || !strings.Contains(b, "yes") || seen.Load() != 2 {
			t.Fatalf("status %d, %d upstream requests: %s", st, seen.Load(), b)
		}
		reqs := h.f.requests("/chat/completions")
		if len(reqs) != 1 || !strings.Contains(string(reqs[0].body), "hi there") {
			t.Fatalf("resent request: %+v", reqs)
		}
	})
	t.Run("twice fails", func(t *testing.T) {
		h, seen := brokenHarness(t, "/chat/completions", 9, nil)
		st, b := postTest(t, h, "/v1/chat/completions", body)
		if st != 502 || seen.Load() != 2 {
			t.Fatalf("status %d, %d upstream requests: %s", st, seen.Load(), b)
		}
		if got := budgetAfter(h.s.bud, 0, 2*time.Second); got != 0 {
			t.Fatalf("%d body bytes still reserved", got)
		}
	})
	t.Run("too late", func(t *testing.T) {
		if s := (&server{cfg: &Config{ReqTimeout: time.Minute}}); s.mayResend(&reqInfo{ep: epChat}, io.EOF, 31*time.Second) ||
			!s.mayResend(&reqInfo{ep: epChat}, io.EOF, 29*time.Second) || s.mayResend(&reqInfo{ep: epImages}, io.EOF, 0) {
			t.Fatal("mayResend limits")
		}
	})
}

// The requests in progress are spread evenly, one at a time stays on one
// connection, and a closed body gives its place back.
func TestConnSpread(t *testing.T) {
	var mu sync.Mutex
	conns := map[string]int{}
	hold := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		conns[r.RemoteAddr]++
		mu.Unlock()
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		if r.URL.Path == "/hold" {
			<-hold
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	cs := newUpstream(4).(*connSpread)
	for _, tr := range cs.trs {
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	defer cs.CloseIdleConnections()
	c := &http.Client{Transport: cs}
	get := func(path string) *http.Response {
		t.Helper()
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for range 5 {
		resp := get("/")
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		resp.Body.Close() // closing twice gives one place back
	}
	if len(conns) != 1 || fmt.Sprint(cs.active) != "[0 0 0 0]" {
		t.Fatalf("one at a time: conns %v active %v", conns, cs.active)
	}
	var held []*http.Response
	for range 12 {
		held = append(held, get("/hold"))
	}
	if len(conns) != 4 || fmt.Sprint(cs.active) != "[3 3 3 3]" {
		t.Fatalf("12 at once: conns %v active %v", conns, cs.active)
	}
	close(hold)
	for _, r := range held {
		r.Body.Close()
	}
	if _, err := c.Get("http://127.0.0.1:1/"); err == nil {
		t.Fatal("expected an error")
	}
	if fmt.Sprint(cs.active) != "[0 0 0 0]" {
		t.Fatalf("after: active %v", cs.active)
	}
}

func TestNewUpstreamConns(t *testing.T) {
	for n, want := range map[int]int{-1: 1, 0: 1, 1: 1, 4: 4, 1000: maxUpstreamConns} {
		got := 1
		if c, ok := newUpstream(n).(*connSpread); ok {
			got = len(c.trs)
		}
		if got != want {
			t.Errorf("newUpstream(%d): %d transports, want %d", n, got, want)
		}
	}
}
