package main

// Several connections to the upstream.
//
// Over HTTP/2 an http.Transport puts every request to a host on one
// connection, until the server's stream limit is reached. When that
// connection dies, everything on it fails together: 47 to 78 requests at a
// time were seen in production. So requests are spread over a few
// transports, each with connections of its own, the one with the fewest
// requests in progress first. A tie goes to the first in the list: a comet
// that serves one request at a time keeps using one warm connection.

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
)

// maxUpstreamConns bounds COMET_UPSTREAM_CONNS.
const maxUpstreamConns = 64

// newUpstream returns the round tripper for requests to Copilot: the plain
// transport for one connection, else a connSpread.
func newUpstream(conns int) http.RoundTripper {
	if conns <= 1 {
		return newUpstreamTransport()
	}
	c := &connSpread{active: make([]int, min(conns, maxUpstreamConns))}
	for range c.active {
		c.trs = append(c.trs, newUpstreamTransport())
	}
	return c
}

type connSpread struct {
	trs    []*http.Transport
	mu     sync.Mutex
	active []int // requests in progress per transport, until the response body is closed
}

func (c *connSpread) take() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	best := 0
	for i, n := range c.active {
		if n < c.active[best] {
			best = i
		}
	}
	c.active[best]++
	return best
}

func (c *connSpread) give(i int) {
	c.mu.Lock()
	c.active[i]--
	c.mu.Unlock()
}

func (c *connSpread) RoundTrip(r *http.Request) (*http.Response, error) {
	i := c.take()
	give := sync.OnceFunc(func() { c.give(i) })
	handed := false
	defer func() { // also when the transport panics
		if !handed {
			give()
		}
	}()
	resp, err := c.trs[i].RoundTrip(r)
	if err != nil {
		return nil, err
	}
	handed = true
	resp.Body = &spreadBody{ReadCloser: resp.Body, give: give}
	return resp, nil
}

// CloseIdleConnections is what http.Client.CloseIdleConnections calls.
func (c *connSpread) CloseIdleConnections() {
	for _, t := range c.trs {
		t.CloseIdleConnections()
	}
}

type spreadBody struct {
	io.ReadCloser
	give func()
}

func (b *spreadBody) Close() error {
	defer b.give()
	return b.ReadCloser.Close()
}

// connBroke reports whether err, from a request to Copilot that got no
// response headers, says that the connection it was on died: sending it once
// more can help. Not a failed dial or TLS handshake, a stream Copilot reset,
// a timeout of comet's own, or an error from GitHub (the token exchange).
func connBroke(err error) bool {
	var re *reachError
	if err == nil || errors.As(err, &re) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return op.Op == "read" || op.Op == "write"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return !isTLSError(err)
	}
	// net/http does not export these
	s := err.Error()
	return strings.Contains(s, "http2: client connection lost") ||
		strings.Contains(s, "http2: client connection force closed") ||
		strings.Contains(s, "http2: server sent GOAWAY and closed the connection")
}
