package main

// What a client is told when a request comet makes on its behalf fails.
//
// Go's network errors name addresses: comet's own IP and port, the upstream's
// address and, with HTTPS_PROXY, the proxy's ("proxyconnect tcp: dial tcp
// 10.0.0.3:3128: ...", "read tcp 10.0.0.5:51234->140.82.112.3:443: ...").
// File and subprocess errors name paths and command lines. comet serves many
// clients, each with its own GitHub token, so none of that goes to a client:
// the client gets fixed words for the class of failure, and the log keeps the
// error itself. Text comet composed that holds no address (a status GitHub or
// Copilot answered for the client's own token, a limit, a fixed reason) is
// marked as a publicError and passes as it is.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"strconv"
	"syscall"
)

// publicError is an error whose public text a client may see. Error() is
// the whole story, for the log.
type publicError interface {
	error
	publicText() string
}

// publicMsg is an error comet composed from fixed words and numbers.
type publicMsg string

func (e publicMsg) Error() string      { return string(e) }
func (e publicMsg) publicText() string { return string(e) }

// withPublic is an error that may hold an address, a path or a command
// line, with the words a client gets instead.
type withPublic struct {
	text string
	err  error
}

func (e *withPublic) Error() string      { return e.err.Error() }
func (e *withPublic) Unwrap() error      { return e.err }
func (e *withPublic) publicText() string { return e.text }

// statusError is an HTTP status GitHub or Copilot answered to a request made
// with the client's own token, with the start of the body: the client's own
// data. Error() keeps the text these errors always had in the log.
type statusError struct {
	who    string // "GitHub" or "Copilot"
	path   string // what was asked ("" when the caller says it)
	status int
	body   string // clipped
}

func (e *statusError) Error() string {
	s := "HTTP " + strconv.Itoa(e.status) + ": " + e.body
	if e.path != "" {
		s = e.path + ": " + s
	}
	return s
}

func (e *statusError) publicText() string {
	s := e.who + " answered HTTP " + strconv.Itoa(e.status)
	if e.path != "" {
		s += " to " + e.path
	}
	if e.body != "" {
		s += ": " + e.body
	}
	return s
}

// reachError is a request to who (GitHub) that got no usable answer. An
// error from the network stack that is not one is taken for Copilot's.
type reachError struct {
	who string
	err error
}

func (e *reachError) Error() string { return e.err.Error() }
func (e *reachError) Unwrap() error { return e.err }

// errHeaderTimeout: Copilot sent no response headers within
// COMET_HEADER_TIMEOUT (streaming) or COMET_REQUEST_TIMEOUT.
var errHeaderTimeout error = &withPublic{"timed out waiting for Copilot's response headers", errors.New("upstream header timeout")}

// clientErrText is what a client is told about err, an error from a request
// comet made to Copilot or GitHub for it.
func clientErrText(err error) string {
	var pe publicError
	if errors.As(err, &pe) {
		return pe.publicText()
	}
	who := "Copilot"
	var re *reachError
	if errors.As(err, &re) {
		who = re.who
	}
	return netWords(err, who)
}

// netWords names the class of a failed exchange with who in fixed words.
func netWords(err error, who string) string {
	var op *net.OpError
	var dns *net.DNSError
	var ne net.Error
	switch {
	case errors.As(err, &op) && op.Op == "proxyconnect":
		return "could not connect to " + who + " through the proxy"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timed out talking to " + who
	case errors.As(err, &dns):
		return "could not resolve " + who + "'s host name"
	case errors.As(err, &op) && op.Op == "dial":
		return "could not connect to " + who
	case isTLSError(err):
		return "TLS handshake with " + who + " failed"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EPIPE), errors.As(err, &op), connBroke(err):
		return "connection to " + who + " broke"
	}
	return "request to " + who + " failed"
}

func isTLSError(err error) bool {
	var cv *tls.CertificateVerificationError
	var rh tls.RecordHeaderError
	var al tls.AlertError
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	var ci x509.CertificateInvalidError
	return errors.As(err, &cv) || errors.As(err, &rh) || errors.As(err, &al) ||
		errors.As(err, &ua) || errors.As(err, &he) || errors.As(err, &ci)
}

// publicTextOr is err's public text, or fallback when it has none.
func publicTextOr(err error, fallback string) string {
	var pe publicError
	if errors.As(err, &pe) {
		return pe.publicText()
	}
	return fallback
}
