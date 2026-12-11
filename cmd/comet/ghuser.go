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
// the client's own token: the plan, quota snapshots and endpoints that
// Copilot's own tools read. The token comes as Copilot's tools send it
// (Authorization: token gho_…) or as an API key; the answer is GitHub's,
// status and body unchanged.
//
// GitHub's status is its word on the token (noteVerdict): a 200 verifies it,
// so the account takes no first-time check slot from then on and is evicted
// with the verified ones, though no model list was fetched; a 401, 403 or 404
// demotes it, and the token is not sent again for catalogRetry, so a client
// looping on a bad token cannot get this host rate-limited by GitHub.
//
// For a token not verified the call is a first-time check: one at a time per
// token, under a slot (see firstCheck). The other calls for the token wait on
// userMu holding no slot, and then find the token refused (401, as above),
// verified (they make their own call, as for any verified token: GitHub's
// answer is not shared, each client gets its own), or neither, and check in
// turn, each until its own deadline for a slot.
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
	start := time.Now()
	ca.a.lastUsed.Store(start.UnixNano()) // keeps the account, and its backoff, past the idle sweep
	const refused = "GitHub rejected the token, or the account has no Copilot access"
	if ca.rejectedLately() {
		s.writeError(w, epChat, 401, "authentication_error", refused)
		return
	}
	held := false
	if !ca.verified() {
		ca.userMu.Lock()
		switch {
		case ca.rejectedLately(): // refused by the call waited for
			ca.userMu.Unlock()
			s.writeError(w, epChat, 401, "authentication_error", refused)
			return
		case ca.verified(): // verified meanwhile: no longer a first-time check
			ca.userMu.Unlock()
		case !s.checks.begin(r.Context(), ca.a, time.Until(start.Add(s.checkWait))):
			ca.userMu.Unlock()
			le := logEntry{ep: "copilot_user", acct: ca.a.id}
			if le.id = r.Header.Get("X-Request-Id"); le.id == "" {
				le.id = newUUID()
			}
			s.writeCheckBusy(w, epChat, &le, start)
			return
		default:
			held = true
		}
	}
	st, ct, body, err := s.askCopilotUser(r.Context(), ca, gh, held)
	if err != nil {
		// the error may name comet's or a proxy's address: the log has it,
		// the client gets its class
		if r.Context().Err() == nil {
			logEvent("copilot_internal/user failed", "acct", ca.a.id, "status", strconv.Itoa(st), "err", err.Error())
		}
		msg := "cannot build the request to GitHub"
		if st == 502 {
			msg = "GitHub: " + clientErrText(err)
		}
		s.writeError(w, epChat, st, "api_error", msg)
		return
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(st)
	_, _ = io.Copy(w, bytes.NewReader(body))
}

// askCopilotUser calls GitHub's copilot_internal/user with the token and
// records what the status says about it. With held it then gives back the
// slot and userMu, before the answer goes to the client: a slot is held only
// while GitHub answers. With err, status is comet's own: 500 when the request
// could not be made, 502 when GitHub could not be reached or read.
func (s *server) askCopilotUser(ctx context.Context, ca *clientAcct, gh string, held bool) (status int, ctype string, body []byte, err error) {
	if held {
		defer ca.userMu.Unlock()
		defer s.checks.end(ca.a)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.gh.apiBase+"/copilot_internal/user", nil)
	if err != nil {
		return 500, "", nil, err
	}
	setGitHubHeaders(req.Header, gh, s.cfg)
	resp, err := s.gh.hc.Do(req)
	if err != nil {
		return 502, "", nil, &reachError{"GitHub", err}
	}
	defer resp.Body.Close()
	if body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err != nil {
		return 502, "", nil, &reachError{"GitHub", err}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		ca.noteVerdict(nil)
	case 401, 403, 404:
		ca.noteVerdict(errCredRejected)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), body, nil
}
