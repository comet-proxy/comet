package main

// A failed request comet makes for a client (to Copilot, to GitHub) is
// answered with fixed words for the class of failure, never the error
// itself, which names comet's own address, the upstream's and a proxy's
// (clienterr.go); the log keeps the error.

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

// deadAddr is a local address nothing listens on: a refused port.
func deadAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func TestClientErrText(t *testing.T) {
	local := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 51234}
	remote := &net.TCPAddr{IP: net.IPv4(140, 82, 112, 3), Port: 443}
	proxy := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 3), Port: 3128}
	ue := func(err error) error {
		return &url.Error{Op: "Post", URL: "https://api.individual.githubcopilot.com/chat/completions", Err: err}
	}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"proxy", ue(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Net: "tcp", Addr: proxy, Err: syscall.ECONNREFUSED}}),
			"could not connect to Copilot through the proxy"},
		{"refused", ue(&net.OpError{Op: "dial", Net: "tcp", Addr: remote, Err: syscall.ECONNREFUSED}), "could not connect to Copilot"},
		{"reset", ue(&net.OpError{Op: "read", Net: "tcp", Source: local, Addr: remote, Err: syscall.ECONNRESET}), "connection to Copilot broke"},
		{"eof", ue(io.ErrUnexpectedEOF), "connection to Copilot broke"},
		{"dns", ue(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.github.com", Server: "127.0.0.53:53"}}),
			"could not resolve Copilot's host name"},
		{"timeout", ue(&net.OpError{Op: "dial", Net: "tcp", Addr: remote, Err: &net.DNSError{IsTimeout: true, Server: "10.0.0.2:53"}}), "timed out talking to Copilot"},
		{"deadline", ue(context.DeadlineExceeded), "timed out talking to Copilot"},
		{"tls", ue(x509.UnknownAuthorityError{}), "TLS handshake with Copilot failed"},
		{"github", &reachError{"GitHub", ue(&net.OpError{Op: "dial", Net: "tcp", Addr: remote, Err: syscall.ECONNREFUSED})}, "could not connect to GitHub"},
		{"lost", ue(errors.New("http2: client connection lost to 10.0.0.9:443")), "connection to Copilot broke"},
		{"other", ue(errors.New("http2: some other failure to 10.0.0.9:443")), "request to Copilot failed"},
		{"header timeout", errHeaderTimeout, "timed out waiting for Copilot's response headers"},
		{"github status", &statusError{who: "GitHub", path: "/copilot_internal/user", status: 500, body: "oops"},
			"GitHub answered HTTP 500 to /copilot_internal/user: oops"},
		{"empty token", publicMsg("token exchange: empty token"), "token exchange: empty token"},
		{"wrapped status", fmt.Errorf("%w: %w", errCredRejected, &statusError{who: "GitHub", path: "/p", status: 403, body: "no"}),
			"GitHub answered HTTP 403 to /p: no"},
	} {
		got := clientErrText(c.err)
		if got != c.want {
			t.Errorf("%s: %q, want %q (from %v)", c.name, got, c.want, c.err)
		}
		for _, leak := range []string{"10.0.0", "140.82", "127.0.0", ":443", "3128", "dial tcp", "githubcopilot.com"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: %q names %q", c.name, got, leak)
			}
		}
	}
	// the log keeps what it always had
	if got := (&statusError{who: "GitHub", path: "/p", status: 500, body: "b"}).Error(); got != "/p: HTTP 500: b" {
		t.Errorf("statusError.Error() = %q", got)
	}
	if got := (&statusError{who: "Copilot", status: 429, body: "b"}).Error(); got != "HTTP 429: b" {
		t.Errorf("statusError.Error() = %q", got)
	}
	if errHeaderTimeout.Error() != "upstream header timeout" {
		t.Errorf("errHeaderTimeout logs %q", errHeaderTimeout.Error())
	}
}

// accessLine is the access log line of the request with id.
func accessLine(t *testing.T, logs, id string) string {
	t.Helper()
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, " id="+id+" ") {
			return l
		}
	}
	t.Fatalf("no access line for %s in:\n%s", id, logs)
	return ""
}

func assertNoAddr(t *testing.T, body, addr string) {
	t.Helper()
	_, port, _ := net.SplitHostPort(addr)
	for _, leak := range []string{addr, port, "127.0.0.1", "dial tcp", "connection refused"} {
		if strings.Contains(body, leak) {
			t.Errorf("client was told %q (holds %q)", body, leak)
		}
	}
}

// Copilot cannot be reached: dispatch answers 502 in fixed words.
func TestUnreachableCopilotHidesAddress(t *testing.T) {
	dead := deadAddr(t)
	h := newHarness(t, []string{"gho_unreach"}, func(c *Config) { c.APIBase = "http://" + dead })
	resp, body := h.do(t, "/v1/chat/completions", `{"model":"gpt-x","messages":[]}`, map[string]string{"X-Request-Id": "req-dead-copilot"})
	if resp.StatusCode != 502 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Copilot request failed: could not connect to Copilot") {
		t.Errorf("body %s", body)
	}
	assertNoAddr(t, body, dead)
	line := accessLine(t, h.logs.String(), "req-dead-copilot")
	if !strings.Contains(line, "status=502") || !strings.Contains(line, dead) || !strings.Contains(line, "dial tcp") {
		t.Errorf("the log must keep the detail: %s", line)
	}
}

// GitHub cannot be reached for a token's first check: admit answers 502 in
// fixed words.
func TestUnreachableGitHubHidesAddress(t *testing.T) {
	dead := deadAddr(t)
	h := newHarness(t, []string{"gho_unreachgh"}, func(c *Config) { c.GitHubAPI = "http://" + dead })
	resp, body := h.do(t, "/v1/messages", `{"model":"claude-sonnet-4.5","max_tokens":5,"messages":[]}`,
		map[string]string{"X-Request-Id": "req-dead-github", "anthropic-version": "2023-06-01"})
	if resp.StatusCode != 502 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Copilot request failed: could not connect to GitHub") {
		t.Errorf("body %s", body)
	}
	assertNoAddr(t, body, dead)
	if n := len(h.f.requests("/v1/messages")); n != 0 {
		t.Errorf("%d requests reached Copilot", n)
	}
	line := accessLine(t, h.logs.String(), "req-dead-github")
	if !strings.Contains(line, "status=502") || !strings.Contains(line, dead) {
		t.Errorf("the log must keep the detail: %s", line)
	}

	// GET /copilot_internal/user: the same words, and the log has the error
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/copilot_internal/user", nil)
	req.Header.Set("Authorization", "token "+h.tok)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != 502 || !strings.Contains(string(b2), "GitHub: could not connect to GitHub") {
		t.Errorf("copilot_internal/user: %d %s", r2.StatusCode, b2)
	}
	assertNoAddr(t, string(b2), dead)
	if logs := h.logs.String(); !strings.Contains(logs, `copilot_internal/user failed`) || strings.Count(logs, dead) < 2 {
		t.Errorf("copilot_internal/user failure not logged with its detail:\n%s", logs)
	}
}

// What GitHub answered for the client's own token is the client's to see.
func TestGitHubStatusReachesClient(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "GitHub is having a moment", 503)
	}))
	t.Cleanup(gh.Close)
	h := newHarness(t, []string{"gho_gh503"}, func(c *Config) { c.GitHubAPI = gh.URL })
	resp, body := h.do(t, "/v1/chat/completions", `{"model":"gpt-x","messages":[]}`, map[string]string{"X-Request-Id": "req-gh-503"})
	if resp.StatusCode != 502 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "GitHub answered HTTP 503 to /copilot_internal/user: GitHub is having a moment") {
		t.Errorf("body %s", body)
	}
	if line := accessLine(t, h.logs.String(), "req-gh-503"); !strings.Contains(line, "/copilot_internal/user: HTTP 503") {
		t.Errorf("log: %s", line)
	}
}
