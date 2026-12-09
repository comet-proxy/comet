package main

// The Copilot CLI version comet presents in its User-Agent. Copilot may judge
// a client by it, and the built-in one ages between comet releases, so by
// default comet follows the CLI's stable releases on npm (@github/copilot
// dist-tag "latest"): only forward, only within the built-in major, and only
// the version token of the UA changes. An explicit COMET_USER_AGENT pins the
// whole UA; COMET_CLIENT_AUTOUPDATE=0 pins the built-in one.
//
// The version learned is kept in COMET_SHARED_DIR, so a restarted instance
// and its sibling start with it, and each daily check reads it first, so a
// version another instance learned is taken up too.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	clientCheckFirst = 30 * time.Second // after start: no request at boot
	clientCheckEvery = 24 * time.Hour
	clientCheckMax   = 64 << 10 // dist-tags is a few hundred bytes
	clientVerFile    = "client-version"
)

// Sources of the client identity, as /stats shows them.
const (
	clientSrcDefault = "default" // built in
	clientSrcEnv     = "env"     // COMET_USER_AGENT
	clientSrcAuto    = "auto"    // learned from the registry by this instance
	clientSrcShared  = "shared"  // learned by an instance, read from COMET_SHARED_DIR
)

type clientUA struct {
	ua, version, source string
}

type clientIdent struct {
	cur  atomic.Pointer[clientUA] // read on every upstream request
	auto bool

	prefix, suffix string // the UA around its version token
	base           string // built-in version: the floor and the major
	registry       string
	dir            string // shared dir; "" = none
	hc             *http.Client

	mu sync.Mutex // one check at a time (tests call tick directly)
}

// newClientIdent sets up the identity from cfg and takes up a version an
// instance stored before, so serving starts with it.
func newClientIdent(cfg *Config) *clientIdent {
	c := &clientIdent{registry: strings.TrimRight(cfg.NPMRegistry, "/"), dir: cfg.SharedDir}
	if c.registry == "" {
		c.registry = defNPMRegistry
	}
	pre, ver, suf, ok := splitUA(cfg.UserAgent)
	src := clientSrcDefault
	if cfg.UserAgentSet {
		src = clientSrcEnv
	}
	c.cur.Store(&clientUA{ua: cfg.UserAgent, version: ver, source: src})
	if !ok || cfg.UserAgentSet || !cfg.ClientAutoUpdate {
		return c
	}
	c.auto, c.prefix, c.suffix, c.base = true, pre, suf, ver
	c.hc = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true}}
	c.loadShared()
	return c
}

// splitUA cuts a Copilot CLI UA ("copilot/1.0.123 (...) term/...") around
// its version token.
func splitUA(ua string) (prefix, ver, suffix string, ok bool) {
	const p = "copilot/"
	if !strings.HasPrefix(ua, p) {
		return "", "", "", false
	}
	ver, suffix = ua[len(p):], ""
	if i := strings.IndexByte(ver, ' '); i >= 0 {
		ver, suffix = ver[:i], ver[i:]
	}
	if _, ok := parseVersion(ver); !ok || strings.HasPrefix(ver, "v") {
		return "", "", "", false
	}
	return p, ver, suffix, true
}

// acceptClientVersion: a plain stable X.Y.Z of the same major as cur, newer
// than it. Pre-releases, other majors (a CLI comet has not seen) and anything
// older are refused: a mirror or a bad registry answer can never take the
// version back or somewhere unknown.
func acceptClientVersion(v, cur string) bool {
	if strings.HasPrefix(v, "v") {
		return false
	}
	pv, ok := parseVersion(v)
	pc, okc := parseVersion(cur)
	return ok && okc && pv[0] == pc[0] && newerVersion(v, cur)
}

func (c *clientIdent) userAgent() string { return c.cur.Load().ua }

// apply moves to v if it is acceptable; it reports whether it did.
func (c *clientIdent) apply(v, source string) bool {
	old := c.cur.Load()
	if !c.auto || !acceptClientVersion(v, old.version) || !acceptClientVersion(v, c.base) {
		return false
	}
	c.cur.Store(&clientUA{ua: c.prefix + v + c.suffix, version: v, source: source})
	logEvent("client version", "old", old.version, "new", v, "source", source)
	return true
}

func (c *clientIdent) sharedFile() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, clientVerFile)
}

func readClientVersion(file string) string {
	b, err := os.ReadFile(file)
	if err != nil || len(b) > 64 {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (c *clientIdent) loadShared() {
	if f := c.sharedFile(); f != "" {
		c.apply(readClientVersion(f), clientSrcShared)
	}
}

// storeShared writes v unless the file already holds it or a later one,
// under the shared cache's lock: instances only ever move it forward.
func (c *clientIdent) storeShared(v string) {
	f := c.sharedFile()
	if f == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	defer lockFile(filepath.Join(c.dir, ".lock"))()
	if have := readClientVersion(f); !newerVersion(v, have) {
		if _, ok := parseVersion(have); ok {
			return // a garbled file is replaced
		}
	}
	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return
	}
	_, err = tmp.WriteString(v + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), f)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}

// tick takes up a version another instance stored, then asks the registry.
// Failures are logged and change nothing.
func (c *clientIdent) tick(ctx context.Context) {
	if !c.auto {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadShared()
	v, err := c.latest(ctx)
	if err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logEvent("client version check failed", "error", err.Error())
		}
		return
	}
	if c.apply(v, clientSrcAuto) {
		c.storeShared(v)
	}
}

// latest reads the "latest" dist-tag of @github/copilot.
func (c *clientIdent) latest(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u := c.registry + "/-/package/@github/copilot/dist-tags"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, clientCheckMax+1))
	if err == nil && len(b) > clientCheckMax {
		err = errors.New("response too large")
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", u, err)
	}
	var tags struct {
		Latest string `json:"latest"`
	}
	if err := json.Unmarshal(b, &tags); err != nil || tags.Latest == "" {
		return "", fmt.Errorf("%s: no latest tag", u)
	}
	return tags.Latest, nil
}

// run checks soon after start and then daily, with jitter so that instances
// started together do not ask together.
func (c *clientIdent) run(ctx context.Context, first, every time.Duration) {
	if !c.auto {
		return
	}
	t := time.NewTimer(first + rand.N(first/2+1))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.tick(ctx)
		t.Reset(every + rand.N(every/24+1))
	}
}

// stats is the identity for /stats.
func (c *clientIdent) stats() map[string]any {
	cur := c.cur.Load()
	return map[string]any{"user_agent": cur.ua, "version": cur.version, "source": cur.source, "auto_update": c.auto}
}
