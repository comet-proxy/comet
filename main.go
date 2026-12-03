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
	"syscall"
	"time"
)

const usage = `comet - GitHub Copilot reverse proxy

Usage:
  comet [serve] [-listen addr] [-tokens file] [-keys k1,k2]
  comet login [label]   sign in with GitHub (device flow) and save the token
  comet check           verify every account in the tokens file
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
			f := os.NewFile(3, "systemd-socket")
			ln, err := net.FileListener(f)
			f.Close()
			return ln, true, err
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

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		return err
	case <-sig:
	}
	logEvent("shutting down", "drain", cfg.Drain.String())
	sctx, cancel := context.WithTimeout(context.Background(), cfg.Drain)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		hs.Close()
	}
	stop()
	return nil
}
