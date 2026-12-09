package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// spyRT sits in front of the upstream transport. For every request to the
// generation endpoints it records the body budget in use and the body length,
// then calls fn, which may answer the request itself (and keep its body).
type spyRT struct {
	base http.RoundTripper
	bud  *budget
	mu   sync.Mutex
	seen []spySeen
	fn   func(n int, req *http.Request) *http.Response
}

type spySeen struct {
	inUse, length int64
}

func (s *spyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Path {
	case "/chat/completions", "/responses", "/v1/messages":
	default:
		return s.base.RoundTrip(req)
	}
	s.mu.Lock()
	n := len(s.seen)
	s.seen = append(s.seen, spySeen{s.bud.inUse(), req.ContentLength})
	s.mu.Unlock()
	if s.fn != nil {
		if resp := s.fn(n, req); resp != nil {
			return resp, nil
		}
	}
	return s.base.RoundTrip(req)
}

func (s *spyRT) attempts() []spySeen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]spySeen(nil), s.seen...)
}

func spyOn(h *harness) *spyRT {
	sp := &spyRT{base: h.s.upstream.Transport, bud: h.s.bud}
	h.s.upstream.Transport = sp
	return sp
}

// waitBudget waits for the transport to close the last reader (it does so
// asynchronously) and checks the budget then.
func waitBudget(t *testing.T, bud *budget, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for bud.inUse() != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if n := bud.inUse(); n != want {
		t.Fatalf("budget in use %d, want %d", n, want)
	}
}

func waitBudgetZero(t *testing.T, bud *budget) { t.Helper(); waitBudget(t, bud, 0) }

// The reservation of an edited body is the edited body's size, not the
// original's, and nothing else is held: the original went back at once.
func TestEditBudgetFollowsBody(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("x", 100<<10)
	for _, c := range []struct{ name, path, body string }{
		{"rename", "/v1/messages", `{"model":"claude-sonnet-4-5-20250929","max_tokens":10,"messages":[{"role":"user","content":"` + pad + `"}]}`},
		{"cache key", "/responses", `{"model":"gpt-x","input":"` + pad + `"}`},
		{"rename, small", "/v1/messages", `{"model":"claude-sonnet-4-5-20250929","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, []string{"gho_aaa"}, nil)
			sp := spyOn(h)
			resp, out := h.do(t, c.path, c.body, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, out)
			}
			seen := sp.attempts()
			if len(seen) != 1 {
				t.Fatalf("%d attempts", len(seen))
			}
			up := h.f.requests("")[0].body
			if int64(len(up)) != seen[0].length {
				t.Fatalf("content length %d, body %d", seen[0].length, len(up))
			}
			if string(up) == c.body {
				t.Fatal("body was not edited")
			}
			if seen[0].inUse != seen[0].length {
				t.Fatalf("budget in use %d while sending a %d-byte body (client sent %d)", seen[0].inUse, seen[0].length, len(c.body))
			}
			waitBudgetZero(t, h.s.bud)
		})
	}
}

// heldBody is a request body the "transport" has not finished with.
type heldBody struct {
	rc   io.ReadCloser
	want []byte
}

// scribble takes pooled buffers of every tier and overwrites them, so a
// buffer that went back to the pool while still referenced gets clobbered.
func scribble() {
	var got [][]byte
	for _, sz := range tiers {
		for i := 0; i < 8; i++ {
			b := getBuf(sz)[:sz]
			for j := range b {
				b[j] = '#'
			}
			got = append(got, b)
		}
	}
	for _, b := range got {
		putBuf(b)
	}
}

// retryHolding answers the first attempt itself with st / errBody and keeps
// that attempt's body open and unread, as an HTTP/2 transport may after an
// early answer. Later attempts go to the fake.
func retryHolding(h *harness, sp *spyRT, st int, errBody string, held *heldBody, orig []byte) {
	sp.fn = func(n int, req *http.Request) *http.Response {
		if n != 0 {
			return nil
		}
		held.rc, held.want = req.Body, orig
		return &http.Response{
			StatusCode: st,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(errBody)),
			Request:    req,
		}
	}
}

func checkHeld(t *testing.T, h *harness, held *heldBody, seen []spySeen) {
	t.Helper()
	if len(seen) != 2 {
		t.Fatalf("%d attempts", len(seen))
	}
	if seen[0].inUse != seen[0].length {
		t.Fatalf("first attempt: budget %d, body %d", seen[0].inUse, seen[0].length)
	}
	// the first body is still held by its reader: both are charged
	if want := seen[0].length + seen[1].length; seen[1].inUse != want {
		t.Fatalf("retry: budget %d, want %d (%d + %d)", seen[1].inUse, want, seen[0].length, seen[1].length)
	}
	if held.rc == nil {
		t.Fatal("first attempt's body not captured")
	}
	// the request is over; the first body must still be intact and charged
	waitBudget(t, h.s.bud, seen[0].length)
	scribble()
	got, err := io.ReadAll(held.rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, held.want) {
		t.Fatalf("first attempt's body changed while its reader was open (pooled buffer reused): %.80q...", got)
	}
	held.rc.Close()
	waitBudgetZero(t, h.s.bud)
}

func TestStaleReasoningRetryBudget(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	sp := spyOn(h)
	var held heldBody
	body := `{"model":"gpt-x","prompt_cache_key":"k","input":[{"role":"user","content":"` + strings.Repeat("y", 100<<10) +
		`"},{"type":"reasoning","id":"r1","encrypted_content":"AAAA","summary":[]}]}`
	retryHolding(h, sp, 401, `{"error":{"message":"encrypted content does not belong to this connection"}}`, &held, []byte(body))
	resp, out := h.do(t, "/v1/responses", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if up := h.f.requests("/responses"); len(up) != 1 || bytes.Contains(up[0].body, []byte("encrypted_content")) {
		t.Fatalf("retry not stripped: %d requests", len(up))
	}
	checkHeld(t, h, &held, sp.attempts())
}

func TestImageCleanRetryBudget(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	sp := spyOn(h)
	var held heldBody
	body := `{"model":"chat-m","messages":[{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("z", 100<<10) +
		`"},{"type":"image_url","image_url":{"url":"data:image/png;base64,@@@@not-base64@@@@"}}]}]}`
	retryHolding(h, sp, 400, `{"error":{"message":"invalid image"}}`, &held, []byte(body))
	resp, out := h.do(t, "/chat/completions", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if up := h.f.requests("/chat/completions"); len(up) != 1 || !bytes.Contains(up[0].body, []byte(imgCorruptNote)) {
		t.Fatalf("retry not cleaned: %d requests", len(up))
	}
	checkHeld(t, h, &held, sp.attempts())
}

// When the transport has closed the first attempt's body before the retry,
// the first body is freed at the retry: only the new one stays charged.
func TestRetryFreesClosedBody(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	sp := spyOn(h)
	body := `{"model":"gpt-x","prompt_cache_key":"k","input":[{"role":"user","content":"` + strings.Repeat("y", 100<<10) +
		`"},{"type":"reasoning","id":"r1","encrypted_content":"AAAA","summary":[]}]}`
	sp.fn = func(n int, req *http.Request) *http.Response {
		if n != 0 {
			return nil
		}
		_, _ = io.Copy(io.Discard, req.Body)
		req.Body.Close()
		return &http.Response{StatusCode: 401, Header: http.Header{}, Request: req,
			Body: io.NopCloser(strings.NewReader(`{"error":{"message":"encrypted content does not belong to this connection"}}`))}
	}
	resp, out := h.do(t, "/v1/responses", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	seen := sp.attempts()
	if len(seen) != 2 {
		t.Fatalf("%d attempts", len(seen))
	}
	if seen[1].inUse != seen[1].length {
		t.Fatalf("retry: budget %d, want only the new body's %d", seen[1].inUse, seen[1].length)
	}
	waitBudgetZero(t, h.s.bud)
}
