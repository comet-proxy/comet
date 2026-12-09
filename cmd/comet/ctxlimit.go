package main

// Context-window errors (COMET_CONTEXT_ERRORS, default on). Copilot counts
// tokens itself and answers an over-long prompt with
//   400 {"error":{"message":"prompt token count of N exceeds the limit of M","code":"model_max_prompt_tokens_exceeded"}}
// which no client recognises, so none of them compacts its history. comet
// rewrites it into each protocol's own "context too long" error.
//
// COMET_CONTEXT_CHECK (default off) also rejects locally when the estimated
// prompt exceeds the catalog's max_prompt_tokens. Off by default: the estimate
// is approximate and the catalog limit is not strict for every model (Claude
// models accepted 180k tokens against a listed 128k, 2026-12-03).

import (
	"bytes"
	"net/http"
	"regexp"
	"strconv"
)

var reCtxExceeded = regexp.MustCompile(`prompt token count of (\d+) exceeds the limit of (\d+)`)

// parseCtxExceeded extracts (count, limit) from Copilot's error body.
// bodyscan: bounded: an upstream error body, at most 64 KiB
func parseCtxExceeded(body []byte) (count, limit int64, ok bool) {
	if !bytes.Contains(body, []byte("model_max_prompt_tokens_exceeded")) && !bytes.Contains(body, []byte("exceeds the limit of")) {
		return 0, 0, false
	}
	m := reCtxExceeded.FindSubmatch(body)
	if m == nil {
		return 0, 0, false
	}
	count, _ = strconv.ParseInt(string(m[1]), 10, 64)
	limit, _ = strconv.ParseInt(string(m[2]), 10, 64)
	return count, limit, true
}

// ctxErrorBody renders the native context error for an entry endpoint.
func ctxErrorBody(ep endpoint, count, limit int64, estimated bool) []byte {
	n, l := strconv.FormatInt(count, 10), strconv.FormatInt(limit, 10)
	about := ""
	if estimated {
		about = "about "
	}
	switch ep {
	case epMessages, epCount:
		// Claude Code and the Anthropic SDKs look for "prompt is too long"
		return []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"` +
			string(appendQuoted(nil, []byte("prompt is too long: "+about+n+" tokens > "+l+" maximum"))) + `"}}`)
	case epGemini, epGeminiCount:
		return appendGeminiError(nil, 400, "The input token count ("+about+n+") exceeds the maximum number of tokens allowed ("+l+").")
	}
	// OpenAI shape: Codex and the OpenAI SDKs key on code context_length_exceeded
	return []byte(`{"error":{"message":` +
		string(quoteJSON("This model's maximum context length is "+l+" tokens. However, your messages resulted in "+about+n+" tokens. Please reduce the length of the messages.")) +
		`,"type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`)
}

// contextFailure returns the native error for an upstream over-limit failure, or nil.
func (s *server) contextFailure(ep endpoint, f *failure) []byte {
	if !s.cfg.ContextErrors || f.status != 400 {
		return nil
	}
	count, limit, ok := parseCtxExceeded(f.body)
	if !ok {
		return nil
	}
	s.stats.contextErrors.Add(1)
	return ctxErrorBody(ep, count, limit, false)
}

func writeJSON(w http.ResponseWriter, status int, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// precheckContext: COMET_CONTEXT_CHECK. Returns the error body to send, or nil.
func (s *server) precheckContext(cat *catalog, ep endpoint, model string, body []byte) []byte {
	if !s.cfg.ContextCheck {
		return nil
	}
	limit := cat.promptLimit(model)
	if limit <= 0 {
		return nil
	}
	var est int64
	if ep == epGemini {
		est = int64(estimateGeminiTokens(body))
	} else {
		est = int64(estimateTokens(body))
	}
	if est <= limit {
		return nil
	}
	s.stats.contextRejected.Add(1)
	return ctxErrorBody(ep, est, limit, true)
}
