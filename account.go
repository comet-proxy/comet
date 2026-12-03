package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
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

func (k credKind) String() string {
	if k == credPAT {
		return "pat"
	}
	return "oauth"
}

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

type quotaSnapshot struct {
	Plan        string  `json:"plan,omitempty"`
	Login       string  `json:"login,omitempty"`
	PremiumLeft float64 `json:"premium_remaining"`
	PremiumPct  float64 `json:"premium_percent_remaining"`
	Unlimited   bool    `json:"premium_unlimited,omitempty"`
	ResetDate   string  `json:"reset_date,omitempty"`
	Updated     int64   `json:"updated_unix,omitempty"`
}

type account struct {
	id     string // first 8 hex of sha256(token): the only identifier ever logged
	idHash uint64
	label  atomic.Pointer[string] // rewritten on tokens reload while /stats reads it
	kind   credKind
	gh     string // never logged

	exch sync.Mutex
	cred atomic.Pointer[upstreamCred]

	coolUntil atomic.Int64 // account-wide cooldown, unix nanos
	lastUsed  atomic.Int64

	mu         sync.Mutex
	coolReason string
	modelCool  map[string]int64
	quota      quotaSnapshot

	models atomic.Pointer[map[string]uint8] // model id -> endpoint mask; nil = unknown

	inflight   atomic.Int32
	ok, failed atomic.Uint64
}

func newAccount(token, label string) (*account, bool) {
	kind, ok := classifyToken(token)
	if !ok {
		return nil, false
	}
	h := sha256.Sum256([]byte(token))
	a := &account{id: hex.EncodeToString(h[:4]), idHash: binary.BigEndian.Uint64(h[8:16]), kind: kind, gh: token}
	a.label.Store(&label)
	return a, true
}

func (a *account) cool(now time.Time, d time.Duration, reason, model string) {
	until := now.Add(d).UnixNano()
	if model == "" {
		for {
			cur := a.coolUntil.Load()
			if cur >= until {
				return
			}
			if a.coolUntil.CompareAndSwap(cur, until) {
				break
			}
		}
		a.mu.Lock()
		a.coolReason = reason
		a.mu.Unlock()
		logEvent("account cooled", "acct", a.id, "for", d.Round(time.Second).String(), "reason", reason)
		return
	}
	a.mu.Lock()
	if a.modelCool == nil {
		a.modelCool = map[string]int64{}
	}
	if a.modelCool[model] < until {
		a.modelCool[model] = until
	}
	a.mu.Unlock()
	logEvent("model cooled", "acct", a.id, "model", model, "for", d.Round(time.Second).String(), "reason", reason)
}

func (a *account) available(now time.Time, model string) bool {
	n := now.UnixNano()
	if a.coolUntil.Load() > n {
		return false
	}
	if model == "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.modelCool) == 0 {
		return true
	}
	u, ok := a.modelCool[model]
	if !ok {
		return true
	}
	if u <= n {
		delete(a.modelCool, model)
		return true
	}
	return false
}

// coolRemaining returns when the account (or model) becomes available again.
func (a *account) coolRemaining(now time.Time, model string) time.Duration {
	n := now.UnixNano()
	d := a.coolUntil.Load() - n
	if model != "" {
		a.mu.Lock()
		if u := a.modelCool[model] - n; u > d {
			d = u
		}
		a.mu.Unlock()
	}
	if d < 0 {
		return 0
	}
	return time.Duration(d)
}

// serves reports whether the account's catalog lists the model (unknown catalog = yes).
func (a *account) serves(model string) bool {
	m := a.models.Load()
	if m == nil || model == "" {
		return true
	}
	_, ok := (*m)[model]
	return ok
}

func (a *account) dropCred() { a.cred.Store(nil) }

// githubClient talks to api.github.com / github.com.
type githubClient struct {
	hc      *http.Client
	apiBase string
	webBase string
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
	SKU string `json:"sku"`
}

type quotaDetail struct {
	Remaining        float64 `json:"remaining"`
	PercentRemaining float64 `json:"percent_remaining"`
	Unlimited        bool    `json:"unlimited"`
	Entitlement      float64 `json:"entitlement"`
}

type userResp struct {
	Login       string `json:"login"`
	CopilotPlan string `json:"copilot_plan"`
	Endpoints   struct {
		API string `json:"api"`
	} `json:"endpoints"`
	QuotaResetDate string                  `json:"quota_reset_date"`
	QuotaSnapshots map[string]*quotaDetail `json:"quota_snapshots"`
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

func (q *quotaSnapshot) fill(ur *userResp, now time.Time) {
	q.Plan, q.Login, q.ResetDate, q.Updated = ur.CopilotPlan, ur.Login, ur.QuotaResetDate, now.Unix()
	if p := ur.QuotaSnapshots["premium_interactions"]; p != nil {
		q.PremiumLeft, q.PremiumPct, q.Unlimited = p.Remaining, p.PercentRemaining, p.Unlimited
	} else if p := ur.QuotaSnapshots["premium_models"]; p != nil {
		q.PremiumLeft, q.PremiumPct, q.Unlimited = p.Remaining, p.PercentRemaining, p.Unlimited
	}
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
	var cr *upstreamCred
	if a.kind == credPAT {
		ur, err := c.userInfo(ctx, a.gh)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.quota.fill(&ur, now)
		a.mu.Unlock()
		cr = &upstreamCred{bearer: a.gh, apiBase: c.pickAPIBase(a, ur.Endpoints.API), refreshAt: now.Add(time.Hour)}
	} else {
		tr, err := c.exchangeToken(ctx, a.gh)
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
		a.mu.Lock()
		if a.quota.Plan == "" {
			a.quota.Plan = tr.SKU
		}
		a.mu.Unlock()
	}
	a.cred.Store(cr)
	return cr, nil
}

// refreshQuota updates the quota snapshot (used after a 402) and returns the reset time if known.
func (a *account) refreshQuota(ctx context.Context, c *githubClient) (time.Time, error) {
	ur, err := c.userInfo(ctx, a.gh)
	if err != nil {
		return time.Time{}, err
	}
	a.mu.Lock()
	a.quota.fill(&ur, c.now())
	a.mu.Unlock()
	if ur.QuotaResetDate == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if t, err := time.Parse(layout, ur.QuotaResetDate); err == nil {
			return t, nil
		}
	}
	return time.Time{}, nil
}

func clip(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}
