// Command comet is a GitHub Copilot reverse proxy: it exposes Copilot
// subscriptions as OpenAI- and Anthropic-compatible APIs.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const usage = `comet - GitHub Copilot reverse proxy

Usage:
  comet [serve] [-listen addr] [-tokens file] [-keys k1,k2]
  comet login [label]   sign in with GitHub (device flow) and save the token
  comet check           verify every account in the tokens file
  comet swap            zero-downtime restart of comet@a / comet@b (systemd)
  comet update [-version tag] [-no-swap]
                        install a release from GitHub, then swap it in
  comet version

Configuration is by environment variables (COMET_*); see README.md.
`

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "login":
		var cfg *Config
		if cfg, err = loadConfig(nil); err == nil {
			err = runLogin(cfg, args)
		}
	case "check":
		var cfg *Config
		if cfg, err = loadConfig(args); err == nil {
			err = runCheck(cfg)
		}
	case "swap":
		err = runSwap(args)
	case "update":
		err = runUpdate(args)
	case "version", "-v", "--version":
		fmt.Printf("comet %s %s/%s %s\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "comet:", err)
		os.Exit(1)
	}
}

// listen takes over a systemd-activated socket (LISTEN_PID/LISTEN_FDS, fd 3)
// when present, otherwise binds addr.
func listen(addr string) (net.Listener, bool, error) {
	if pid, _ := strconv.Atoi(os.Getenv("LISTEN_PID")); pid == os.Getpid() {
		if n, _ := strconv.Atoi(os.Getenv("LISTEN_FDS")); n >= 1 {
			os.Unsetenv("LISTEN_PID")
			os.Unsetenv("LISTEN_FDS")
			os.Unsetenv("LISTEN_FDNAMES")
			ln, err := newSDListener(3) // not net.FileListener: see sdlisten_linux.go
			if err != nil {
				return nil, true, err
			}
			return ln, true, nil
		}
	}
	ln, err := net.Listen("tcp", addr)
	return ln, false, err
}

func runServe(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	logMode.Store(cfg.Log)
	lf, err := setupLogFile(cfg)
	if err != nil {
		return fmt.Errorf("COMET_LOG_FILE: %w", err)
	}
	if lf != nil {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			for range hup {
				lf.reopen()
			}
		}()
	}

	ln, activated, err := listen(cfg.Listen)
	if err != nil {
		return err
	}
	addr := ln.Addr().String()

	p := newPool()
	s := newServer(cfg, p)
	s.loadKeysFile()
	if !s.hasKeys() {
		switch {
		case cfg.NoAuth:
			s.noAuth = true
		case !activated && isLoopback(addr):
			s.noAuth = true
		default:
			ln.Close()
			return errors.New("refusing to serve on a non-loopback address without COMET_API_KEYS (set COMET_NO_AUTH=1 to override)")
		}
	}

	var inline []tokenLine
	for _, t := range cfg.Tokens {
		inline = append(inline, tokenLine{token: t, label: "env"})
	}
	tokensPath := cfg.TokensFile
	if _, err := os.Stat(tokensPath); err != nil && len(inline) > 0 {
		tokensPath = "" // COMET_TOKEN only
	}
	ts := &tokenSource{path: tokensPath, inline: inline, p: p}
	ts.load(true)
	if len(p.list()) == 0 {
		logEvent("no accounts yet: run `comet login` or set COMET_TOKEN; the tokens file is watched", "path", cfg.TokensFile)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go ts.watch(ctx, cfg.Reload)
	go s.watchKeysFile(ctx, cfg.Reload)
	go s.maintain(ctx)

	hs := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          nil,
	}
	ct := &connTracker{}
	hs.ConnState = ct.track
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	hs.Protocols = &protos

	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	auth := "api keys"
	if s.noAuth {
		auth = "none (loopback)"
		if cfg.NoAuth {
			auth = "none (COMET_NO_AUTH)"
		}
	}
	logEvent("comet listening", "addr", addr, "version", version, "accounts", itoa(len(p.list())), "auth", auth, "features", cfg.features())
	sdNotify("READY=1")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		return err
	case <-sig:
	}
	drain(s, hs, ln, ct, cfg, activated)
	stop()
	return nil
}

// drain shuts down without losing requests:
//  1. stop accepting. Under socket activation the listening socket stays with
//     systemd (and with the other instance of comet@a / comet@b), so new
//     connections are queued or served elsewhere, never refused;
//  2. for up to COMET_DRAIN_IDLE, answer requests on open keep-alive
//     connections with "Connection: close", so clients retire those
//     connections themselves. Closing an idle connection from the server side
//     races with a client that is just reusing it ("server closed idle
//     connection"). The wait ends early once no connection is idle;
//  3. Shutdown closes what is still idle and waits up to COMET_DRAIN_TIMEOUT
//     for in-flight requests (long streams) to finish.
func drain(s *server, hs *http.Server, ln net.Listener, ct *connTracker, cfg *Config, activated bool) {
	logEvent("shutting down", "drain_idle", cfg.DrainIdle.String(), "drain", cfg.Drain.String(),
		"inflight", strconv.FormatInt(s.stats.inflight.Load(), 10), "conns", strconv.Itoa(ct.open()))
	sdNotify("STOPPING=1")
	s.draining.Store(true)
	_ = ln.Close()
	if !activated {
		// we owned the port: new connections are refused from here on, so
		// waiting for idle clients only lengthens the outage
		cfg.DrainIdle = min(cfg.DrainIdle, time.Second)
	}
	for end := time.Now().Add(cfg.DrainIdle); time.Now().Before(end) && ct.idle() > 0; {
		time.Sleep(50 * time.Millisecond)
	}
	sctx, cancel := context.WithTimeout(context.Background(), cfg.Drain)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		logEvent("drain timeout: closing streams still running", "inflight", strconv.FormatInt(s.stats.inflight.Load(), 10))
		hs.Close()
	}
}

// connTracker counts connections by state for the drain.
type connTracker struct {
	mu sync.Mutex
	m  map[net.Conn]http.ConnState
}

func (t *connTracker) track(c net.Conn, st http.ConnState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[net.Conn]http.ConnState{}
	}
	switch st {
	case http.StateClosed, http.StateHijacked:
		delete(t.m, c)
	default:
		t.m[c] = st
	}
}

func (t *connTracker) open() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}

// idle counts connections with no request in progress (idle keep-alive, or
// accepted with no request read yet).
func (t *connTracker) idle() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, st := range t.m {
		if st == http.StateIdle || st == http.StateNew {
			n++
		}
	}
	return n
}

// sdNotify tells systemd about readiness and shutdown (Type=notify). A no-op
// outside systemd. Go maps a leading '@' to the abstract namespace itself.
func sdNotify(state string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	_, _ = c.Write([]byte(state))
	c.Close()
}
