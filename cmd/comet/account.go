package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type credKind uint8

const (
	credOAuth credKind = iota // gho_ / ghu_: used as Bearer; exchanged for a Copilot token when that is refused
	credPAT                   // github_pat_: used directly as Bearer
)

func classifyToken(t string) (credKind, bool) {
	switch {
	case strings.HasPrefix(t, "gho_"), strings.HasPrefix(t, "ghu_"):
		return credOAuth, true
	case strings.HasPrefix(t, "github_pat_"):
		return credPAT, true
	}
	return 0, false
}

type upstreamCred struct {
	bearer    string
	apiBase   string
	refreshAt time.Time
}

type account struct {
	id   string // first 8 hex of sha256(token): the only identifier ever logged
	kind credKind
	gh   string // never logged

	exch      sync.Mutex
	cred      atomic.Pointer[upstreamCred]
	exchanged atomic.Bool // OAuth token Copilot refused as Bearer: exchanged for a short-lived Copilot token

	// owner is the cache entry holding the account (clients.go): credential
	// asks it whether the token is verified, and tells it what GitHub said.
	// nil for an account made outside the cache, which has no first-time
	// checks.
	owner *clientAcct

	lastUsed atomic.Int64
	inflight atomic.Int32
}

func newAccount(token string) (*account, bool) {
	kind, ok := classifyToken(token)
	if !ok {
		return nil, false
	}
	h := sha256.Sum256([]byte(token))
	return &account{id: hex.EncodeToString(h[:4]), kind: kind, gh: token}, true
}

func (a *account) dropCred() { a.cred.Store(nil) }

// githubClient talks to api.github.com / github.com.
type githubClient struct {
	hc      *http.Client
	shared  *sharedCache // nil: nothing shared
	apiBase string
	cfg     *Config
	now     func() time.Time

	// first-time check slots, the server's (clients.go); nil: no limit
	checks    checkSlots
	checkWait time.Duration
}

var errCredRejected = errors.New("github credential rejected")

type tokenResp struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
	RefreshIn int64  `json:"refresh_in"`
	Endpoints struct {
		API string `json:"api"`
	} `json:"endpoints"`
}

type userResp struct {
	Endpoints struct {
		API string `json:"api"`
	} `json:"endpoints"`
}

func (c *githubClient) get(ctx context.Context, path, gh string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+path, nil)
	if err != nil {
		return err
	}
	setGitHubHeaders(req.Header, gh, c.cfg)
	resp, err := c.hc.Do(req)
	if err != nil {
		return &reachError{"GitHub", err}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		// what GitHub said about the client's own token: the client may see it
		err := &statusError{who: "GitHub", path: path, status: resp.StatusCode, body: clip(bytes.TrimSpace(body), 200)}
		switch resp.StatusCode {
		case 401, 403, 404:
			return fmt.Errorf("%w: %w", errCredRejected, err)
		}
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		// the body may hold a credential (the token endpoint): never echo it
		return publicMsg(fmt.Sprintf("%s: unexpected response from GitHub (%d bytes): %v", path, len(body), err))
	}
	return nil
}

// ghDefaults is the GitHub-side identity for a client built without a Config.
var ghDefaults = Config{EditorVersion: ghEditorVersion, EditorPluginVersion: ghPluginVersion,
	GitHubUserAgent: ghUserAgent, GitHubAPIVersion: ghAPIVersion}

// setGitHubHeaders identifies requests to api.github.com as Copilot's.
func setGitHubHeaders(h http.Header, gh string, cfg *Config) {
	if cfg == nil {
		cfg = &ghDefaults
	}
	h.Set("Authorization", "token "+gh)
	h.Set("Accept", "application/json")
	h.Set("Editor-Version", cfg.EditorVersion)
	h.Set("Editor-Plugin-Version", cfg.EditorPluginVersion)
	h.Set("User-Agent", cfg.GitHubUserAgent)
	h.Set("X-GitHub-Api-Version", cfg.GitHubAPIVersion)
}

func (c *githubClient) exchangeToken(ctx context.Context, gh string) (tokenResp, error) {
	var tr tokenResp
	err := c.get(ctx, "/copilot_internal/v2/token", gh, &tr)
	if err == nil && tr.Token == "" {
		err = publicMsg("token exchange: empty token")
	}
	return tr, err
}

func (c *githubClient) userInfo(ctx context.Context, gh string) (userResp, error) {
	var ur userResp
	err := c.get(ctx, "/copilot_internal/user", gh, &ur)
	return ur, err
}

// validAPIBase accepts only https hosts under githubcopilot.com or *.ghe.com,
// so a malformed response can never send a bearer token elsewhere.
func validAPIBase(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "githubcopilot.com" || strings.HasSuffix(h, ".githubcopilot.com") || strings.HasSuffix(h, ".ghe.com")
}

func (c *githubClient) pickAPIBase(a *account, got string) string {
	if c.cfg != nil && c.cfg.APIBase != "" {
		return c.cfg.APIBase
	}
	got = strings.TrimRight(got, "/")
	if got == "" {
		return defCopilotAPI
	}
	if !validAPIBase(got) {
		logEvent("rejected endpoints.api", "acct", a.id, "host", clip([]byte(got), 80))
		return defCopilotAPI
	}
	return got
}

// credential returns a usable credential, exchanging (single-flight) when the
// cached one is missing, due for refresh, or force is set. Another instance's
// credential in the shared cache is used when still fresh (not with force:
// that follows a 401 on it).
//
// Asking GitHub for a token that is not verified is a first-time check
// (firstCheck, clients.go): the slot is taken after exch, so the requests for
// the same token wait on exch holding none, and it is held only while GitHub
// answers. The answer is recorded on the owner: a credential verifies the
// token, a rejection demotes it.
func (a *account) credential(ctx context.Context, c *githubClient, force bool) (*upstreamCred, error) {
	now := c.now()
	if cr := a.cred.Load(); cr != nil && !force && now.Before(cr.refreshAt) {
		return cr, nil
	}
	slotBy := time.Now().Add(c.checkWait) // the wait for exch counts against the wait for a slot
	old := a.cred.Load()
	a.exch.Lock()
	defer a.exch.Unlock()
	if cr := a.cred.Load(); cr != nil && cr != old && c.now().Before(cr.refreshAt) {
		return cr, nil // someone refreshed while we waited
	}
	if cr := a.cred.Load(); cr != nil && !force && c.now().Before(cr.refreshAt) {
		return cr, nil
	}
	now = c.now()
	if !force {
		if e, ok := c.shared.load(a.gh); ok && e.Bearer != "" && now.Before(time.Unix(0, e.RefreshAt)) {
			cr := &upstreamCred{bearer: e.Bearer, apiBase: c.pickAPIBase(a, e.APIBase), refreshAt: time.Unix(0, e.RefreshAt)}
			if e.Exchanged {
				a.exchanged.Store(true) // never back to direct from here: reauth decided that
			}
			a.cred.Store(cr)
			a.owner.noteVerdict(nil) // GitHub issued it to another instance
			return cr, nil
		}
	}
	held, err := c.firstCheck(ctx, a, slotBy)
	if err != nil {
		return nil, err // errCheckBusy: GitHub was not asked
	}
	cr, exchanged, err := a.fetchHeld(ctx, c, held)
	a.owner.noteVerdict(err)
	if err != nil {
		if errors.Is(err, errCredRejected) {
			c.shared.remove(a.gh)
		}
		return nil, err
	}
	a.exchanged.Store(exchanged)
	c.shared.update(a.gh, func(e *sharedEntry) {
		e.Bearer, e.APIBase, e.RefreshAt, e.Exchanged = cr.bearer, cr.apiBase, cr.refreshAt.UnixNano(), exchanged
	})
	a.cred.Store(cr)
	return cr, nil
}

// fetchHeld is fetchCredential, giving back the first-time check slot
// firstCheck took (held) as soon as GitHub has answered.
func (a *account) fetchHeld(ctx context.Context, c *githubClient, held bool) (*upstreamCred, bool, error) {
	if held {
		defer c.checks.end(a)
	}
	return a.fetchCredential(ctx, c, c.now())
}

// fetchCredential asks GitHub for a credential and reports whether it came
// from the token exchange. Every token is first used as is, as Copilot's own
// CLI does: copilot_internal/user confirms the subscription and names
// endpoints.api. An OAuth token Copilot then refuses (401, see reauth) is
// exchanged for a short-lived Copilot token instead; one the exchange refuses
// (the GitHub CLI's) goes back to direct use.
func (a *account) fetchCredential(ctx context.Context, c *githubClient, now time.Time) (*upstreamCred, bool, error) {
	direct := func() (*upstreamCred, bool, error) {
		ur, err := c.userInfo(ctx, a.gh)
		if err != nil {
			return nil, false, err
		}
		return &upstreamCred{bearer: a.gh, apiBase: c.pickAPIBase(a, ur.Endpoints.API), refreshAt: now.Add(time.Hour)}, false, nil
	}
	if a.kind == credPAT {
		return direct()
	}
	triedDirect := false
	if !a.exchanged.Load() {
		cr, _, err := direct()
		if err == nil || !errors.Is(err, errCredRejected) {
			return cr, false, err
		}
		triedDirect = true // not taken directly: try the exchange
	}
	tr, err := c.exchangeToken(ctx, a.gh)
	if errors.Is(err, errCredRejected) {
		if triedDirect {
			return nil, false, err // refused both ways
		}
		return direct()
	}
	if err != nil {
		return nil, false, err
	}
	refresh := now.Add(25 * time.Minute)
	if tr.RefreshIn > 0 {
		refresh = now.Add(time.Duration(tr.RefreshIn) * time.Second)
	}
	if tr.ExpiresAt > 0 {
		if exp := time.Unix(tr.ExpiresAt, 0).Add(-5 * time.Minute); exp.Before(refresh) {
			refresh = exp
		}
	}
	return &upstreamCred{bearer: tr.Token, apiBase: c.pickAPIBase(a, tr.Endpoints.API), refreshAt: refresh}, true, nil
}

// reauth handles a 401 from Copilot: it drops the credential, here and in
// the shared cache, and reports whether one retry may help. An OAuth token
// used directly switches to the exchange; an exchanged Copilot token may just
// have expired. Call it once per request: a second 401 only needs dropCred.
// It waits for a credential fetch in flight, so that fetch cannot store a
// direct credential after the switch.
func (a *account) reauth(c *githubClient) bool {
	a.exch.Lock()
	defer a.exch.Unlock()
	a.dropCred()
	c.shared.remove(a.gh)
	if a.kind != credOAuth {
		return false
	}
	if !a.exchanged.Load() {
		logEvent("Copilot refused the token as Bearer, exchanging it", "acct", a.id)
		a.exchanged.Store(true)
	}
	return true
}

func clip(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}
