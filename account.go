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
	credOAuth credKind = iota // gho_ / ghu_: exchanged for a short-lived Copilot token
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

	exch   sync.Mutex
	cred   atomic.Pointer[upstreamCred]
	direct atomic.Bool // OAuth token the exchange refuses (e.g. GitHub CLI's): used as Bearer like a PAT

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
	apiBase string
	cfg     *Config
	now     func() time.Time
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
	req.Header.Set("Authorization", "token "+gh)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Editor-Version", ghEditorVersion)
	req.Header.Set("Editor-Plugin-Version", ghPluginVersion)
	req.Header.Set("User-Agent", ghUserAgent)
	req.Header.Set("X-GitHub-Api-Version", ghAPIVersion)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("%s: HTTP %d: %s", path, resp.StatusCode, clip(bytes.TrimSpace(body), 200))
		switch resp.StatusCode {
		case 401, 403, 404:
			return fmt.Errorf("%w: %v", errCredRejected, err)
		}
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		// the body may hold a credential (the token endpoint): never echo it
		return fmt.Errorf("%s: unexpected response (%d bytes): %v", path, len(body), err)
	}
	return nil
}

func (c *githubClient) exchangeToken(ctx context.Context, gh string) (tokenResp, error) {
	var tr tokenResp
	err := c.get(ctx, "/copilot_internal/v2/token", gh, &tr)
	if err == nil && tr.Token == "" {
		err = errors.New("token exchange: empty token")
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
// cached one is missing, due for refresh, or force is set.
func (a *account) credential(ctx context.Context, c *githubClient, force bool) (*upstreamCred, error) {
	now := c.now()
	if cr := a.cred.Load(); cr != nil && !force && now.Before(cr.refreshAt) {
		return cr, nil
	}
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
	direct := func() (*upstreamCred, error) {
		ur, err := c.userInfo(ctx, a.gh)
		if err != nil {
			return nil, err
		}
		return &upstreamCred{bearer: a.gh, apiBase: c.pickAPIBase(a, ur.Endpoints.API), refreshAt: now.Add(time.Hour)}, nil
	}
	var cr *upstreamCred
	if a.kind == credPAT || a.direct.Load() {
		var err error
		if cr, err = direct(); err != nil {
			return nil, err
		}
	} else {
		tr, err := c.exchangeToken(ctx, a.gh)
		if errors.Is(err, errCredRejected) {
			// The exchange only takes tokens of Copilot's own OAuth apps; others
			// (the GitHub CLI's, for one) work as Bearer when the account has Copilot.
			if cr, derr := direct(); derr == nil {
				a.direct.Store(true)
				logEvent("token exchange refused, using the token directly", "acct", a.id)
				a.cred.Store(cr)
				return cr, nil
			}
			return nil, err
		}
		if err != nil {
			return nil, err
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
		cr = &upstreamCred{bearer: tr.Token, apiBase: c.pickAPIBase(a, tr.Endpoints.API), refreshAt: refresh}
	}
	a.cred.Store(cr)
	return cr, nil
}

func clip(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}
