package main

// The Copilot CLI identity comet presents: the CLI version in the User-Agent
// and the X-GitHub-Api-Version the CLI sends. Copilot may judge a client by
// them, and the built-in ones age between comet releases, so by default comet
// follows the CLI.
//
// No public API reports the API version: it is inside the CLI's native module.
// A scheduled workflow in comet's repository (.github/workflows/
// client-identity.yml) extracts it from each stable CLI release, smoke-tests
// the pair against Copilot and publishes it as client-identity.json; comet
// reads that file daily. When the file cannot be had, the npm dist-tag
// "latest" of @github/copilot still moves the UA's version (never the API
// version, which npm cannot tell). Only forward, only within the built-in
// major, and only the version token of the UA changes.
//
// COMET_USER_AGENT pins the UA and COMET_API_VERSION the API version, each on
// its own; COMET_CLIENT_AUTOUPDATE=0 pins both to the built-in ones.
//
// What is learned is kept in COMET_SHARED_DIR, so a restarted instance and its
// sibling start with it, and each daily check reads it first, so values
// another instance learned are taken up too.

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
	clientCheckMax   = 64 << 10 // dist-tags and the identity file are a few hundred bytes
	clientIdentFile  = "client-identity.json"
	clientFileMax    = 4 << 10
	// an API version dated further ahead than this is a bad file, not a
	// release (the margin covers time zones and the workflow's clock)
	apiVerAhead = 48 * time.Hour
)

// Sources of the client identity, as /stats shows them.
const (
	clientSrcDefault  = "default"  // built in
	clientSrcEnv      = "env"      // COMET_USER_AGENT / COMET_API_VERSION
	clientSrcIdentity = "identity" // the published identity file, fetched by this instance
	clientSrcAuto     = "auto"     // npm dist-tags, fetched by this instance (fallback)
	clientSrcShared   = "shared"   // learned by an instance, read from COMET_SHARED_DIR
)

// clientUA is the identity in use. It is swapped whole, so a request never
// pairs a UA with the API version of another identity.
type clientUA struct {
	ua, version, source string
	apiVer, apiSource   string
}

type clientIdent struct {
	cur             atomic.Pointer[clientUA] // read on every upstream request
	auto            bool                     // anything may change; false: no checks at all
	autoUA, autoAPI bool

	prefix, suffix string // the UA around its version token
	base           string // built-in version: the floor and the major
	integration    string // Copilot-Integration-Id in use
	registry       string
	identURL       string // "" = no identity file
	dir            string // shared dir; "" = none
	hc             *http.Client
	now            func() time.Time

	mu sync.Mutex // one check at a time (tests call tick directly)
}

// newClientIdent sets up the identity from cfg and takes up what an instance
// stored before, so serving starts with it.
func newClientIdent(cfg *Config) *clientIdent {
	c := &clientIdent{registry: strings.TrimRight(cfg.NPMRegistry, "/"), identURL: cfg.IdentityURL,
		dir: cfg.SharedDir, integration: cfg.IntegrationID, now: time.Now}
	if c.registry == "" {
		c.registry = defNPMRegistry
	}
	_, c.base, _, _ = splitUA(defUserAgent)
	pre, ver, suf, ok := splitUA(cfg.UserAgent)
	cur := &clientUA{ua: cfg.UserAgent, version: ver, source: clientSrcDefault, apiVer: cfg.APIVersion, apiSource: clientSrcDefault}
	if cfg.UserAgentSet {
		cur.source = clientSrcEnv
	}
	if cfg.APIVersionSet {
		cur.apiSource = clientSrcEnv
	}
	c.cur.Store(cur)
	if !cfg.ClientAutoUpdate {
		return c
	}
	_, apiOK := parseAPIVersion(cfg.APIVersion)
	c.autoUA = ok && !cfg.UserAgentSet
	c.autoAPI = apiOK && !cfg.APIVersionSet && c.identURL != "" // only the identity file has it
	c.auto = c.autoUA || c.autoAPI
	if !c.auto {
		return c
	}
	c.prefix, c.suffix = pre, suf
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
	if !plainVersion(ver) {
		return "", "", "", false
	}
	return p, ver, suffix, true
}

func plainVersion(v string) bool {
	_, ok := parseVersion(v)
	return ok && !strings.HasPrefix(v, "v")
}

// acceptClientVersion: a plain stable X.Y.Z of the same major as cur, newer
// than it. Pre-releases, other majors (a CLI comet has not seen) and anything
// older are refused: a mirror or a bad registry answer can never take the
// version back or somewhere unknown.
func acceptClientVersion(v, cur string) bool {
	if !plainVersion(v) {
		return false
	}
	pv, _ := parseVersion(v)
	pc, okc := parseVersion(cur)
	return okc && pv[0] == pc[0] && newerVersion(v, cur)
}

// parseAPIVersion takes exactly YYYY-MM-DD, a real date.
func parseAPIVersion(v string) (time.Time, bool) {
	if len(v) != 10 {
		return time.Time{}, false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (i == 4 || i == 7) != (c == '-') || c != '-' && (c < '0' || c > '9') {
			return time.Time{}, false
		}
	}
	t, err := time.Parse(time.DateOnly, v)
	return t, err == nil
}

// acceptAPIVersion: a valid date not ahead of now (with apiVerAhead's margin),
// later than cur. ISO dates order as strings.
func acceptAPIVersion(v, cur string, now time.Time) bool {
	t, ok := parseAPIVersion(v)
	_, okc := parseAPIVersion(cur)
	return ok && okc && !t.After(now.Add(apiVerAhead)) && v > cur
}

func (c *clientIdent) userAgent() string { return c.cur.Load().ua }

// apply moves to ver and api where each is acceptable and not pinned ("" =
// none offered); it reports whether anything changed. Both change in one
// store.
func (c *clientIdent) apply(ver, api, source string) bool {
	old := c.cur.Load()
	nu := *old
	if c.autoUA && acceptClientVersion(ver, old.version) && acceptClientVersion(ver, c.base) {
		nu.ua, nu.version, nu.source = c.prefix+ver+c.suffix, ver, source
	}
	if c.autoAPI && acceptAPIVersion(api, old.apiVer, c.now()) {
		nu.apiVer, nu.apiSource = api, source
	}
	if nu == *old {
		return false
	}
	c.cur.Store(&nu)
	if nu.version != old.version {
		logEvent("client version", "old", old.version, "new", nu.version, "source", source)
	}
	if nu.apiVer != old.apiVer {
		logEvent("api version", "old", old.apiVer, "new", nu.apiVer, "source", source)
	}
	return true
}

// sharedIdent is the file in COMET_SHARED_DIR. Each field moves forward on
// its own.
type sharedIdent struct {
	CLIVersion string `json:"cli_version,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
}

func (c *clientIdent) sharedFile() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, clientIdentFile)
}

// readShared returns the stored identity; a missing, oversized or garbled
// file reads as empty.
func readShared(file string) sharedIdent {
	var s sharedIdent
	b, err := os.ReadFile(file)
	if err != nil || len(b) > clientFileMax || json.Unmarshal(b, &s) != nil {
		return sharedIdent{}
	}
	return s
}

func (c *clientIdent) loadShared() {
	if f := c.sharedFile(); f != "" {
		s := readShared(f)
		c.apply(s.CLIVersion, s.APIVersion, clientSrcShared)
	}
}

// storeLearned stores what this instance learned itself (not pins, not what
// it read from the shared file).
func (c *clientIdent) storeLearned() {
	cur := c.cur.Load()
	var s sharedIdent
	if cur.source == clientSrcIdentity || cur.source == clientSrcAuto {
		s.CLIVersion = cur.version
	}
	if cur.apiSource == clientSrcIdentity {
		s.APIVersion = cur.apiVer
	}
	c.storeShared(s)
}

// storeShared merges s into the file under the shared cache's lock: each
// field only ever moves forward, and an invalid one (on either side) loses.
func (c *clientIdent) storeShared(s sharedIdent) {
	f := c.sharedFile()
	if f == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	defer lockFile(filepath.Join(c.dir, ".lock"))()
	have := readShared(f)
	out := have
	if plainVersion(s.CLIVersion) && (!plainVersion(have.CLIVersion) || newerVersion(s.CLIVersion, have.CLIVersion)) {
		out.CLIVersion = s.CLIVersion
	}
	_, okHave := parseAPIVersion(have.APIVersion)
	if _, ok := parseAPIVersion(s.APIVersion); ok && (!okHave || s.APIVersion > have.APIVersion) {
		out.APIVersion = s.APIVersion
	}
	if out == have {
		return
	}
	b, _ := json.Marshal(out)
	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return
	}
	_, err = tmp.Write(append(b, '\n'))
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

// errOtherIntegration: the published identity is for another integration id.
// The id is not learned (a new one means the CLI changed how it identifies,
// which needs a comet release), and nothing else from that file is applied.
var errOtherIntegration = errors.New("integration id differs")

// tick takes up what another instance stored, then reads the identity file,
// and the npm dist-tags only when the file cannot be had. Failures are logged
// and change nothing.
func (c *clientIdent) tick(ctx context.Context) {
	if !c.auto {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadShared()
	fail := func(what string, err error) {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logEvent(what, "error", err.Error())
		}
	}
	if c.identURL != "" {
		d, err := c.identity(ctx)
		switch {
		case err == nil:
			if c.apply(d.CLIVersion, d.APIVersion, clientSrcIdentity) {
				c.storeLearned()
			}
			return
		case errors.Is(err, errOtherIntegration):
			logEvent("client identity not applied: its integration id needs a comet release",
				"integration_id", d.IntegrationID, "in_use", c.integration)
			return
		case errors.Is(ctx.Err(), context.Canceled):
			return
		}
		fail("client identity check failed", err)
	}
	if !c.autoUA {
		return
	}
	v, err := c.latest(ctx)
	if err != nil {
		fail("client version check failed", err)
		return
	}
	if c.apply(v, "", clientSrcAuto) {
		c.storeLearned()
	}
}

type identityDoc struct {
	CLIVersion    string `json:"cli_version"`
	APIVersion    string `json:"api_version"`
	IntegrationID string `json:"integration_id"`
}

// identity fetches and checks the published identity file. A file that is
// malformed, dated ahead, or for another major is an error (the npm check
// takes over); one that is merely not newer is not.
func (c *clientIdent) identity(ctx context.Context) (identityDoc, error) {
	var d identityDoc
	if err := c.getJSON(ctx, c.identURL, &d); err != nil {
		return d, err
	}
	if !plainVersion(d.CLIVersion) {
		return d, fmt.Errorf("%s: bad cli_version %q", c.identURL, clip([]byte(d.CLIVersion), 40))
	}
	if pv, _ := parseVersion(d.CLIVersion); pv[0] != mustMajor(c.base) {
		return d, fmt.Errorf("%s: cli_version %s is another major", c.identURL, d.CLIVersion)
	}
	t, ok := parseAPIVersion(d.APIVersion)
	if !ok {
		return d, fmt.Errorf("%s: bad api_version %q", c.identURL, clip([]byte(d.APIVersion), 40))
	}
	if t.After(c.now().Add(apiVerAhead)) {
		return d, fmt.Errorf("%s: api_version %s is in the future", c.identURL, d.APIVersion)
	}
	if d.IntegrationID == "" {
		return d, fmt.Errorf("%s: no integration_id", c.identURL)
	}
	if d.IntegrationID != c.integration {
		return d, errOtherIntegration
	}
	return d, nil
}

func mustMajor(v string) int {
	p, _ := parseVersion(v)
	return p[0]
}

// latest reads the "latest" dist-tag of @github/copilot.
func (c *clientIdent) latest(ctx context.Context) (string, error) {
	u := c.registry + "/-/package/@github/copilot/dist-tags"
	var tags struct {
		Latest string `json:"latest"`
	}
	if err := c.getJSON(ctx, u, &tags); err != nil {
		return "", err
	}
	if tags.Latest == "" {
		return "", fmt.Errorf("%s: no latest tag", u)
	}
	return tags.Latest, nil
}

func (c *clientIdent) getJSON(ctx context.Context, u string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, clientCheckMax+1))
	if err == nil && len(b) > clientCheckMax {
		err = errors.New("response too large")
	}
	if err != nil {
		return fmt.Errorf("%s: %w", u, err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: not JSON", u)
	}
	return nil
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
	return map[string]any{"user_agent": cur.ua, "version": cur.version, "source": cur.source,
		"api_version": cur.apiVer, "api_source": cur.apiSource, "auto_update": c.auto}
}
