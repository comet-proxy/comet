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
// reads that file daily. The file is authoritative: its values are taken even
// when lower than the ones in use (a rollback), never below the built-in
// ones. Only when the file has failed on clientNPMAfter consecutive checks
// does the npm dist-tag "latest" of @github/copilot move the UA's version
// (never the API version, which npm cannot tell); what npm gives only moves
// forward, within the built-in major. Only the version token of the UA
// changes.
//
// COMET_USER_AGENT pins the UA and COMET_API_VERSION the API version, each on
// its own; COMET_CLIENT_AUTOUPDATE=0 pins both to the built-in ones, and so
// does a custom COMET_INTEGRATION_ID (the published identity is the default
// integration's).
//
// What is learned is kept in COMET_SHARED_DIR with where it came from, so a
// restarted instance and its sibling start with it, and each daily check reads
// it first. Values from the identity file are followed there as from the file
// itself (a rollback included), when they change there; an instance falling
// back to npm may be moved forward by npm again in the same check. Values from
// npm are taken only by an instance that would ask npm itself (identity file
// off, or failing clientNPMAfter checks in a row), and only forward.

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
	// the identity file's failed checks in a row (daily) before npm is asked:
	// npm's version has not been smoke-tested, so it is a last resort
	clientNPMAfter = 7
	// a file verified longer ago than this means the workflow has stopped
	identStaleAfter = 21 * 24 * time.Hour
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
	baseAPI        string // built-in API version: the floor
	registry       string
	identURL       string // "" = no identity file
	dir            string // shared dir; "" = none
	hc             *http.Client
	now            func() time.Time
	lock           lockBound // the shared dir's lock (zero: the defaults)

	mu          sync.Mutex // one check at a time (tests call tick directly); guards the fields below
	identFails  int        // failed identity file checks in a row
	warnedInteg bool       // the other-integration warning was logged
	warnedStale bool       // the stale-file line was logged (until a fresh file)
	// the identity file's values last applied, from the shared file or from
	// the file itself: the shared file is followed only when it holds others
	// (a sibling's update or rollback), so an unchanged one does not undo
	// what npm moved since, nor turn a source of identity into shared
	identApplied sharedIdent
}

// newClientIdent sets up the identity from cfg and takes up what an instance
// stored before, so serving starts with it.
func newClientIdent(cfg *Config) *clientIdent {
	c := &clientIdent{registry: strings.TrimRight(cfg.NPMRegistry, "/"), identURL: cfg.IdentityURL,
		dir: cfg.SharedDir, baseAPI: cfg.APIVersion, now: time.Now}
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
	// a custom integration id is another client: the published identity
	// (the CLI's, tested with the default id) is not for it
	if !cfg.ClientAutoUpdate || cfg.IntegrationID != defIntegrationID {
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
	c.update(c.loadShared)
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

// plainVersion: X.Y.Z, decimal, no "v", no leading zeros (1.0.0130 is not a
// version npm would publish; parseVersion, for comet's own tags, is laxer).
func plainVersion(v string) bool {
	if _, ok := parseVersion(v); !ok || strings.HasPrefix(v, "v") {
		return false
	}
	for _, f := range strings.Split(v, ".") {
		if len(f) > 1 && f[0] == '0' {
			return false
		}
	}
	return true
}

// acceptClientVersion: a plain stable X.Y.Z of the same major as cur, newer
// than it. Pre-releases, other majors (a CLI comet has not seen) and anything
// older are refused: a mirror or a bad registry answer can never take the
// version back or somewhere unknown.
func acceptClientVersion(v, cur string) bool {
	if !plainVersion(v) || !plainVersion(cur) {
		return false
	}
	pv, _ := parseVersion(v)
	pc, _ := parseVersion(cur)
	return pv[0] == pc[0] && newerVersion(v, cur)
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

func (c *clientIdent) userAgent() string { return c.cur.Load().ua }

// update changes a copy of the identity in use with f and stores it in one
// swap; it reports whether anything changed.
func (c *clientIdent) update(f func(nu *clientUA)) bool {
	old := c.cur.Load()
	nu := *old
	f(&nu)
	return c.swap(old, nu)
}

// advance moves nu's version forward to ver where it is acceptable and not
// pinned; it reports whether it moved. For npm and what npm gave another
// instance (npm has no API version).
func (c *clientIdent) advance(nu *clientUA, ver, source string) bool {
	if !c.autoUA || !acceptClientVersion(ver, nu.version) || !acceptClientVersion(ver, c.base) {
		return false
	}
	nu.ua, nu.version, nu.source = c.prefix+ver+c.suffix, ver, source
	return true
}

// follow sets nu to an identity file's values (checked by checkIdent) whatever
// the ones in use, older included: the file can roll an identity back. Never
// below the built-in values (the source is then default), and never over a
// pin.
func (c *clientIdent) follow(nu *clientUA, ver, api, source string) {
	if c.autoUA {
		v, src := ver, source
		if newerVersion(c.base, v) {
			v, src = c.base, clientSrcDefault
		}
		nu.ua, nu.version, nu.source = c.prefix+v+c.suffix, v, src
	}
	if c.autoAPI {
		a, src := api, source
		if a < c.baseAPI {
			a, src = c.baseAPI, clientSrcDefault
		}
		nu.apiVer, nu.apiSource = a, src
	}
}

// swap stores nu in place of old and logs what changed, with the source
// /stats shows.
func (c *clientIdent) swap(old *clientUA, nu clientUA) bool {
	if nu == *old {
		return false
	}
	c.cur.Store(&nu)
	if nu.version != old.version {
		logEvent("client version", "old", old.version, "new", nu.version, "source", nu.source)
	}
	if nu.apiVer != old.apiVer {
		logEvent("api version", "old", old.apiVer, "new", nu.apiVer, "source", nu.apiSource)
	}
	return true
}

// sharedIdent is the file in COMET_SHARED_DIR: the identity file's values as
// they were (source identity), or the version npm gave (source npm, forward
// only, never over the identity file's values). A file without a source reads
// as npm's.
type sharedIdent struct {
	CLIVersion string `json:"cli_version,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
	Source     string `json:"source,omitempty"` // sharedFromIdentity or sharedFromNPM
}

const (
	sharedFromIdentity = "identity"
	sharedFromNPM      = "npm"
)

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

// loadShared takes up into nu what an instance stored. The identity file's
// values are followed as the file itself would be (checked again, a rollback
// included), once each: values already applied are not applied again (see
// identApplied); npm's only by an instance that would ask npm itself now, and
// only forward.
func (c *clientIdent) loadShared(nu *clientUA) {
	f := c.sharedFile()
	if f == "" {
		return
	}
	s := readShared(f)
	switch {
	case s.Source == sharedFromIdentity:
		if s != c.identApplied && c.checkIdent(s.CLIVersion, s.APIVersion) == nil {
			c.follow(nu, s.CLIVersion, s.APIVersion, clientSrcShared)
			c.identApplied = s
		}
	case c.identURL == "" || c.identFails >= clientNPMAfter:
		c.advance(nu, s.CLIVersion, clientSrcShared)
	}
}

// storeShared writes s to the file under the shared cache's lock. The
// identity file's values (already checked) are written as they are, so
// siblings follow a rollback. npm's version is written only over an older
// one from npm (or an unreadable file), never over the identity file's.
// When the wait for the lock runs out nothing is written: the siblings check
// for themselves.
func (c *clientIdent) storeShared(s sharedIdent) {
	f := c.sharedFile()
	if f == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	unlock, ok := lockFile(filepath.Join(c.dir, ".lock"), c.lock)
	if !ok {
		return
	}
	defer unlock()
	have := readShared(f)
	if s == have || s.Source == sharedFromNPM && (!plainVersion(s.CLIVersion) || have.Source == sharedFromIdentity ||
		plainVersion(have.CLIVersion) && !newerVersion(s.CLIVersion, have.CLIVersion)) {
		return
	}
	b, _ := json.Marshal(s)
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

// errOtherIntegration: the published identity is for another integration id
// than comet's built-in one. The id is not learned (a new one means the CLI
// changed how it identifies, which needs a comet release), and nothing else
// from that file is applied.
var errOtherIntegration = errors.New("integration id differs")

// tick takes up what another instance stored, then follows the identity
// file. npm is asked only when the identity file is off, or has failed on
// clientNPMAfter checks in a row: what npm gives has not been smoke-tested.
// Failures are logged and change nothing. The result is stored in one swap.
func (c *clientIdent) tick(ctx context.Context) {
	if !c.auto {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.update(func(nu *clientUA) { c.check(ctx, nu) })
}

func (c *clientIdent) check(ctx context.Context, nu *clientUA) {
	c.loadShared(nu)
	fail := func(what string, err error, kv ...string) {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logEvent(what, append([]string{"error", err.Error()}, kv...)...)
		}
	}
	if c.identURL != "" {
		d, err := c.identity(ctx)
		switch {
		case err == nil:
			c.identFails = 0
			c.checkFresh(d.VerifiedAt)
			c.follow(nu, d.CLIVersion, d.APIVersion, clientSrcIdentity)
			c.identApplied = sharedIdent{d.CLIVersion, d.APIVersion, sharedFromIdentity}
			c.storeShared(c.identApplied)
			return
		case errors.Is(err, errOtherIntegration):
			c.identFails = 0 // the file is there; it is comet that is behind
			if !c.warnedInteg {
				c.warnedInteg = true
				logEvent("client identity not applied: its integration id needs a comet release",
					"integration_id", clip([]byte(d.IntegrationID), 60), "cli_version", clip([]byte(d.CLIVersion), 40),
					"api_version", clip([]byte(d.APIVersion), 40), "built_in", defIntegrationID)
			}
			return
		case errors.Is(ctx.Err(), context.Canceled):
			return
		}
		c.identFails++
		if c.identFails < clientNPMAfter || !c.autoUA {
			fail("client identity check failed", err, "failures", fmt.Sprint(c.identFails))
			return
		}
		fail("client identity check failed", err, "failures", fmt.Sprint(c.identFails), "fallback", "npm")
	}
	if !c.autoUA {
		return
	}
	v, err := c.latest(ctx)
	if err != nil {
		fail("client version check failed", err)
		return
	}
	if c.advance(nu, v, clientSrcAuto) {
		c.storeShared(sharedIdent{CLIVersion: v, Source: sharedFromNPM})
	}
}

// checkFresh logs, once until a fresh file comes, that the identity file was
// verified long ago: the publishing workflow has likely stopped. The file is
// still followed.
func (c *clientIdent) checkFresh(verifiedAt string) {
	t, err := time.Parse(time.RFC3339, verifiedAt)
	if err == nil && c.now().Sub(t) <= identStaleAfter {
		c.warnedStale = false
		return
	}
	if !c.warnedStale {
		c.warnedStale = true
		logEvent("client identity is stale: its publishing workflow may have stopped",
			"verified_at", clip([]byte(verifiedAt), 40), "url", c.identURL)
	}
}

type identityDoc struct {
	CLIVersion    string `json:"cli_version"`
	APIVersion    string `json:"api_version"`
	IntegrationID string `json:"integration_id"`
	VerifiedAt    string `json:"verified_at"`
}

// identity fetches and checks the published identity file. A file for
// another integration id gives errOtherIntegration, whatever else it holds;
// one that is malformed, dated ahead, or for another major is an error.
func (c *clientIdent) identity(ctx context.Context) (identityDoc, error) {
	var d identityDoc
	if err := c.getJSON(ctx, c.identURL, &d); err != nil {
		return d, err
	}
	if d.IntegrationID == "" {
		return d, fmt.Errorf("%s: no integration_id", c.identURL)
	}
	if d.IntegrationID != defIntegrationID {
		return d, errOtherIntegration
	}
	if err := c.checkIdent(d.CLIVersion, d.APIVersion); err != nil {
		return d, fmt.Errorf("%s: %w", c.identURL, err)
	}
	return d, nil
}

// checkIdent checks an identity's values, as published or as stored: a plain
// version of the built-in major, a valid API version not dated ahead.
func (c *clientIdent) checkIdent(ver, api string) error {
	if !plainVersion(ver) {
		return fmt.Errorf("bad cli_version %q", clip([]byte(ver), 40))
	}
	if pv, _ := parseVersion(ver); pv[0] != mustMajor(c.base) {
		return fmt.Errorf("cli_version %s is another major", ver)
	}
	t, ok := parseAPIVersion(api)
	if !ok {
		return fmt.Errorf("bad api_version %q", clip([]byte(api), 40))
	}
	if t.After(c.now().Add(apiVerAhead)) {
		return fmt.Errorf("api_version %s is in the future", api)
	}
	return nil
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
