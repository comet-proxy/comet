package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GitHub OAuth app used by Copilot editor integrations for the device flow.
const copilotClientID = "Iv1.b507a08c87ecfe98"

type deviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

func postForm(ctx context.Context, hc *http.Client, u string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", ghUserAgent)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(body, 200))
	}
	return json.Unmarshal(body, out)
}

// deviceLogin runs the OAuth device flow and returns a gho_ token.
func deviceLogin(ctx context.Context, c *githubClient, out io.Writer, sleep func(time.Duration)) (string, error) {
	var dc deviceCode
	if err := postForm(ctx, c.hc, c.webBase+"/login/device/code",
		url.Values{"client_id": {copilotClientID}, "scope": {"read:user"}}, &dc); err != nil {
		return "", fmt.Errorf("device code: %w", err)
	}
	fmt.Fprintf(out, "Open %s and enter code: %s\n", dc.VerificationURI, dc.UserCode)
	interval := time.Duration(max(dc.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(max(dc.ExpiresIn, 60)) * time.Second)
	for time.Now().Before(deadline) {
		sleep(interval)
		var tr struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			Interval    int    `json:"interval"`
		}
		err := postForm(ctx, c.hc, c.webBase+"/login/oauth/access_token", url.Values{
			"client_id":   {copilotClientID},
			"device_code": {dc.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}, &tr)
		if err != nil {
			return "", err
		}
		switch tr.Error {
		case "":
			if tr.AccessToken != "" {
				return tr.AccessToken, nil
			}
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
			if tr.Interval > 0 {
				interval = time.Duration(tr.Interval) * time.Second
			}
		case "expired_token":
			return "", errors.New("the code expired; run comet login again")
		case "access_denied":
			return "", errors.New("authorization was denied")
		default:
			return "", fmt.Errorf("device flow: %s", tr.Error)
		}
	}
	return "", errors.New("the code expired; run comet login again")
}

// appendToken adds a token line to the tokens file (0600, dir 0700).
func appendToken(path, token, label string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if data, err := os.ReadFile(path); err == nil {
		for _, tl := range parseTokens(data) {
			if tl.token == token {
				return nil
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line := token
	if label != "" {
		line += "  " + label
	}
	_, err = f.WriteString(line + "\n")
	return err
}

func runLogin(cfg *Config, args []string) error {
	label := ""
	if len(args) > 0 {
		label = args[0]
	}
	tr := newUpstreamTransport()
	c := &githubClient{hc: &http.Client{Transport: tr, Timeout: 30 * time.Second}, apiBase: cfg.GitHubAPI, webBase: cfg.GitHubWeb, cfg: cfg, now: time.Now}
	ctx := context.Background()
	tok, err := deviceLogin(ctx, c, os.Stdout, time.Sleep)
	if err != nil {
		return err
	}
	if _, err := c.exchangeToken(ctx, tok); err != nil {
		return fmt.Errorf("logged in, but this account cannot use Copilot: %v", err)
	}
	if label == "" {
		if ur, err := c.userInfo(ctx, tok); err == nil {
			label = ur.Login
		}
	}
	if err := appendToken(cfg.TokensFile, tok, label); err != nil {
		return err
	}
	fmt.Printf("Saved to %s (account %s). A running comet picks it up automatically.\n", cfg.TokensFile, label)
	return nil
}

func runCheck(cfg *Config) error {
	var lines []tokenLine
	if data, err := os.ReadFile(cfg.TokensFile); err == nil {
		lines = parseTokens(data)
	} else if len(cfg.Tokens) == 0 {
		return err
	}
	for _, t := range cfg.Tokens {
		lines = append(lines, tokenLine{token: t})
	}
	tr := newUpstreamTransport()
	c := &githubClient{hc: &http.Client{Transport: tr, Timeout: 30 * time.Second}, apiBase: cfg.GitHubAPI, webBase: cfg.GitHubWeb, cfg: cfg, now: time.Now}
	bad := 0
	for _, tl := range lines {
		a, ok := newAccount(tl.token, tl.label)
		if !ok {
			fmt.Printf("%-10s %-12s unrecognised token prefix\n", "?", tl.label)
			bad++
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, cerr := a.credential(ctx, c, false)
		ur, uerr := c.userInfo(ctx, a.gh)
		cancel()
		if cerr != nil {
			fmt.Printf("%-10s %-12s %-5s FAIL %v\n", a.id, tl.label, a.kind, cerr)
			bad++
			continue
		}
		var q quotaSnapshot
		if uerr == nil {
			q.fill(&ur, time.Now())
		}
		prem := fmt.Sprintf("%.0f left (%.0f%%)", q.PremiumLeft, q.PremiumPct)
		if q.Unlimited {
			prem = "unlimited"
		}
		fmt.Printf("%-10s %-12s %-5s ok  plan=%s login=%s premium=%s reset=%s api=%s\n",
			a.id, tl.label, a.kind, q.Plan, q.Login, prem, q.ResetDate, a.cred.Load().apiBase)
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d accounts failed", bad, len(lines))
	}
	return nil
}
