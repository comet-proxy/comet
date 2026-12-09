package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// serveCopilotUser passes GET /copilot_internal/user through to GitHub with
// the client's own token (refused tokens are backed off like elsewhere): the plan, quota snapshots and endpoints that
// Copilot's own tools read. The token comes as Copilot's tools send it
// (Authorization: token gho_…) or as an API key; the answer is GitHub's,
// status and body unchanged.
func (s *server) serveCopilotUser(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	keys := presentedKeys(r, false)
	if a := r.Header.Get("Authorization"); len(a) > 6 && strings.EqualFold(a[:6], "token ") {
		keys = append([]string{strings.TrimSpace(a[6:])}, keys...)
	}
	gh, ca := "", (*clientAcct)(nil)
	for _, k := range keys {
		if ca = s.clients.get(k); ca != nil {
			gh = k
			break
		}
	}
	if ca == nil {
		s.writeError(w, epChat, 401, "authentication_error", "send your GitHub token (gho_, ghu_ or github_pat_) as the API key")
		return
	}
	ca.a.lastUsed.Store(time.Now().UnixNano()) // keeps the account, and its backoff, past the idle sweep
	// a token GitHub refused a moment ago is not sent again yet, so a client
	// looping on a bad token cannot get this host rate-limited by GitHub
	if ca.reject.Load() && time.Now().UnixNano()-ca.catAt.Load() < int64(catalogRetry) {
		s.writeError(w, epChat, 401, "authentication_error", "GitHub rejected the token, or the account has no Copilot access")
		return
	}
	// for a token never verified this call is a first-time check, bounded
	// with the others (see ensureCatalog); verified tokens do not wait
	if ca.catGood.Load() == 0 {
		start := time.Now()
		if !s.beginCheck(r.Context(), ca.a, s.checkWait) {
			s.writeCheckBusy(w, r, epChat, &logEntry{ep: "copilot_user", acct: ca.a.id}, start)
			return
		}
		defer s.endCheck(ca.a)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.gh.apiBase+"/copilot_internal/user", nil)
	if err != nil {
		s.writeError(w, epChat, 500, "api_error", err.Error())
		return
	}
	setGitHubHeaders(req.Header, gh)
	resp, err := s.gh.hc.Do(req)
	if err != nil {
		s.writeError(w, epChat, 502, "api_error", "GitHub: "+err.Error())
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		s.writeError(w, epChat, 502, "api_error", "GitHub: "+err.Error())
		return
	}
	switch resp.StatusCode {
	case 401, 403, 404:
		ca.catAt.Store(time.Now().UnixNano())
		ca.reject.Store(true)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, bytes.NewReader(body))
}
