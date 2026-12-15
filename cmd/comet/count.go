package main

import (
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"
)

// Copilot has no count_tokens endpoint. We estimate locally so Claude Code's
// context management keeps working: every JSON string value (not keys) is
// counted at ~4 ASCII bytes per token or 1 token per non-ASCII rune, plus 4
// per message; large base64-looking strings count as one image.
func estimateTokens(b []byte) int {
	return estimateTokensWith(b, stringTokens)
}

// estimateTokensLow is estimateTokens on the low side (tokensLow per
// string, a long base64 string one small image): a prompt count comet makes
// up for the client's usage (gemini_cont.go).
func estimateTokensLow(b []byte) int {
	return estimateTokensWith(b, func(s []byte) int {
		if len(s) > 8192 && looksBase64(s[:512]) {
			return 85
		}
		return int(tokensLow(string(s)))
	})
}

func estimateTokensWith(b []byte, strTokens func([]byte) int) int {
	tokens := 0
	messages := 0
	i := 0
	depth := 0
	for i < len(b) {
		c := b[i]
		switch c {
		case '"':
			end, ok := skipString(b, i)
			if !ok {
				return tokens
			}
			j := skipWS(b, end)
			if j < len(b) && b[j] == ':' {
				// a key
				if depth == 3 && end-i == 6 && string(b[i+1:end-1]) == "role" {
					messages++
				}
				i = end
				continue
			}
			tokens += strTokens(b[i+1 : end-1])
			i = end
			continue
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
		i++
	}
	return tokens + 4*messages + 3
}

const imageTokens = 1600

func stringTokens(s []byte) int {
	if len(s) > 8192 && looksBase64(s[:512]) {
		return imageTokens
	}
	ascii, other := 0, 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			ascii++
			i++
			continue
		}
		_, n := utf8.DecodeRune(s[i:])
		other++
		i += n
	}
	return (ascii+3)/4 + other
}

func looksBase64(s []byte) bool {
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}

func (s *server) handleCount(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	le := logEntry{ep: epCount.String(), id: newUUID()}
	defer func() {
		le.dur = time.Since(start)
		s.stats.observe(epCount, &le)
		s.logAccess(&le)
	}()
	bb, err := s.readRequest(r.Context(), w, r)
	if err != nil {
		le.status = s.writeReadError(w, epCount, err)
		return
	}
	defer bb.release()
	le.in = int64(len(bb.b))
	n := estimateTokens(bb.b)
	le.status, le.inTok = 200, int64(n)
	body := []byte(`{"input_tokens":` + strconv.Itoa(n) + `}`)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// writeReadError answers a request body that could not be read, as
// handleGenerate and handleGemini do, in the entry protocol's shape, and
// returns the status for the access log.
func (s *server) writeReadError(w http.ResponseWriter, ep endpoint, err error) int {
	switch {
	case errors.Is(err, errTooLarge):
		s.writeError(w, ep, 413, "invalid_request_error", "request body too large")
		return 413
	case errors.Is(err, errBudget):
		w.Header().Set("Retry-After", "5")
		s.writeError(w, ep, 503, "overloaded_error", "server busy, retry later")
		return 503
	}
	s.writeError(w, ep, 400, "invalid_request_error", "cannot read request body")
	return 400
}

// estimateGeminiTokens: like estimateTokens for Gemini bodies; signatures are
// not counted, inline data counts as one image (258), +4 per content.
func estimateGeminiTokens(b []byte) int {
	tokens, contents := 0, 0
	var lastKey []byte // a slice of b: a string here allocated once per key
	for i := 0; i < len(b); {
		if b[i] != '"' {
			i++
			continue
		}
		end, ok := skipString(b, i)
		if !ok {
			break
		}
		j := skipWS(b, end)
		if j < len(b) && b[j] == ':' {
			lastKey = b[i+1 : end-1]
			if string(lastKey) == "parts" {
				contents++
			}
			i = end
			continue
		}
		switch string(lastKey) {
		case "thoughtSignature", "thought_signature", "mimeType", "mime_type", "role":
		case "data":
			tokens += 258
		default:
			tokens += stringTokens(b[i+1 : end-1])
		}
		i = end
	}
	return tokens + 4*contents
}
