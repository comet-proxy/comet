package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// bigSearchResp is a search answer whose summary makes every follow-up round
// at least 40 KB larger than the one before.
var bigSearchResp = `{"output":[{"type":"message","content":[{"type":"output_text","text":"` + strings.Repeat("s", 40<<10) +
	`","annotations":[{"type":"url_citation","url":"https://example.com/a","title":"A"}]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

func searchCall(id, q string) reply {
	return sse(`{"id":"c1","model":"gemini-x","choices":[{"index":0,"delta":{"content":"Looking. "}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"`+id+`","function":{"name":"web_search","arguments":"{\"query\":\"`+q+`\"}"}}]}}]}`,
		`{"choices":[{"index":0,"finish_reason":"tool_calls","delta":{}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
}

const searchBudgetBody = `{"contents":[{"role":"user","parts":[{"text":"latest Go?"}]}],"tools":[{"googleSearch":{}}]}`

func searchPath(stream bool) string {
	if stream {
		return "/v1beta/models/gemini-x:streamGenerateContent?alt=sse"
	}
	return "/v1beta/models/gemini-x:generateContent"
}

// gdoCtx is gdo with a context; the error is returned, not fatal.
func gdoCtx(ctx context.Context, h *harness, path, body string) (*http.Response, string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("x-goog-api-key", "gho_aaa")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b), err
}

func shortSearchWait(t *testing.T, d time.Duration) {
	old := searchBudgetWait
	searchBudgetWait = d
	t.Cleanup(func() { searchBudgetWait = old })
}

// Every follow-up round's body is charged while it is sent, and the search
// requests too; afterwards the budget is back where it started.
func TestSearchRoundsCharged(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{true, false} {
		t.Run(map[bool]string{true: "stream", false: "collect"}[stream], func(t *testing.T) {
			h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.SearchRounds = 3 })
			sp := spyOn(h)
			start := h.s.bud.inUse()
			h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp},
				searchCall("call_s2", "b"), reply{status: 200, body: bigSearchResp}, searchRound2())
			resp, out := gdo(t, h, searchPath(stream), searchBudgetBody, nil)
			if resp.StatusCode != 200 || !strings.Contains(out, "It is Go 1.27.") {
				t.Fatalf("%d %.300s", resp.StatusCode, out)
			}
			seen := sp.attempts()
			if len(seen) != 5 {
				t.Fatalf("%d upstream requests, want 5", len(seen))
			}
			for i, s := range seen {
				if s.inUse-start < s.length {
					t.Errorf("request %d: budget in use %d while sending a %d-byte body", i, s.inUse-start, s.length)
				}
			}
			if seen[4].length <= seen[2].length || seen[2].length <= seen[0].length+40<<10 {
				t.Fatalf("rounds did not grow: %d %d %d", seen[0].length, seen[2].length, seen[4].length)
			}
			waitBudget(t, h.s.bud, start)
		})
	}
}

// An upstream failure of a later round and a client that goes away mid-round
// both leave the budget where it started.
func TestSearchBudgetReturned(t *testing.T) {
	t.Run("upstream error in round 2", func(t *testing.T) {
		for _, stream := range []bool{true, false} {
			h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
			start := h.s.bud.inUse()
			h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp},
				reply{status: 500, body: `{"error":{"message":"boom"}}`})
			resp, out := gdo(t, h, searchPath(stream), searchBudgetBody, nil)
			if !strings.Contains(out, "follow-up request after web search failed") {
				t.Fatalf("stream=%v: %d %.300s", stream, resp.StatusCode, out)
			}
			waitBudget(t, h.s.bud, start)
		}
	})
	t.Run("client cancel mid-round", func(t *testing.T) {
		for _, stream := range []bool{true, false} {
			h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
			sp := spyOn(h)
			start := h.s.bud.inUse()
			ctx, cancel := context.WithCancel(context.Background())
			sp.fn = func(n int, req *http.Request) *http.Response {
				if n == 2 { // round 2 is on its way: the client gives up
					time.AfterFunc(50*time.Millisecond, cancel)
				}
				return nil
			}
			h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp},
				reply{status: 200, delay: 5 * time.Second, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{"data: [DONE]\n\n"}})
			_, _, _ = gdoCtx(ctx, h, searchPath(stream), searchBudgetBody)
			cancel()
			if n := len(sp.attempts()); n != 3 {
				t.Fatalf("stream=%v: %d upstream requests, want 3", stream, n)
			}
			waitBudget(t, h.s.bud, start)
		}
	})
	t.Run("client cancel while waiting for budget", func(t *testing.T) {
		shortSearchWait(t, 5*time.Second)
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.BodyBudget = 1 << 20 })
		sp := spyOn(h)
		ctx, cancel := context.WithCancel(context.Background())
		var occupied atomic.Int64
		sp.fn = func(n int, req *http.Request) *http.Response {
			if n == 1 { // the search: fill the budget, then give up while round 2 waits
				fillBudget(t, h.s.bud, &occupied)
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			return nil
		}
		h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp}, searchRound2())
		begin := time.Now()
		_, _, _ = gdoCtx(ctx, h, searchPath(true), searchBudgetBody)
		cancel()
		if d := time.Since(begin); d > 3*time.Second {
			t.Fatalf("request took %v: the wait did not end with the client", d)
		}
		if n := len(sp.attempts()); n != 2 {
			t.Fatalf("%d upstream requests, want 2 (no round 2)", n)
		}
		waitBudget(t, h.s.bud, occupied.Load())
		h.s.bud.release(occupied.Load())
	})
}

// fillBudget takes all but 1000 bytes of what is left of bud, as other
// requests would, and records how much it took in occupied.
func fillBudget(t *testing.T, bud *budget, occupied *atomic.Int64) {
	n := bud.max - bud.inUse() - 1000
	if err := bud.acquire(context.Background(), n, 0); err != nil {
		t.Error(err)
		return
	}
	occupied.Store(n)
}

// Without budget for the next round's body the request ends as an ordinary
// one would be refused: 503 + Retry-After for a client whose response has not
// begun, the loop's in-stream error for a started stream.
func TestSearchRoundBudgetRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		stream bool
		busy   bool // budget taken by others (wait, then refuse) rather than too small for the body
	}{
		{"collect, too small", false, false},
		{"collect, busy", false, true},
		{"stream, too small", true, false},
		{"stream, busy", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			shortSearchWait(t, 50*time.Millisecond)
			max := int64(8 << 10) // round 1 fits; round 2 carries 40 KB of results
			if c.busy {
				max = 1 << 20
			}
			h := newHarness(t, []string{"gho_aaa"}, func(cfg *Config) { cfg.WebSearch = true; cfg.BodyBudget = max })
			sp := spyOn(h)
			var occupied atomic.Int64
			if c.busy {
				sp.fn = func(n int, req *http.Request) *http.Response {
					if n == 1 {
						fillBudget(t, h.s.bud, &occupied)
					}
					return nil
				}
			}
			h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp}, searchRound2())
			resp, out := gdo(t, h, searchPath(c.stream), searchBudgetBody, nil)
			if n := len(h.f.requests("/chat/completions")); n != 1 {
				t.Fatalf("%d chat requests, want 1", n)
			}
			if c.stream {
				if resp.StatusCode != 200 {
					t.Fatalf("stream status %d", resp.StatusCode)
				}
				evs := sseEvents(t, out)
				last, _ := evs[len(evs)-1]["error"].(map[string]any)
				if last == nil || last["code"] != 503.0 || last["message"] != "server busy, retry later" || last["status"] != "UNAVAILABLE" {
					t.Fatalf("no in-stream error: %s", out)
				}
				if !strings.Contains(out, "Looking. ") {
					t.Fatalf("round 1 text missing: %s", out)
				}
			} else {
				if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "5" {
					t.Fatalf("%d Retry-After=%q %s", resp.StatusCode, resp.Header.Get("Retry-After"), out)
				}
				var m struct {
					Error struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
						Status  string `json:"status"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(out), &m); err != nil || m.Error.Code != 503 || m.Error.Message != "server busy, retry later" || m.Error.Status != "UNAVAILABLE" {
					t.Fatalf("not Gemini's error shape: %s", out)
				}
			}
			if !strings.Contains(h.logs.String(), "budget") {
				t.Errorf("refusal not logged: %s", h.logs.String())
			}
			waitBudget(t, h.s.bud, occupied.Load())
			h.s.bud.release(occupied.Load())
		})
	}
}

// A round that has to wait for budget goes ahead once another request gives
// its reservation back within the wait.
func TestSearchRoundWaitsForBudget(t *testing.T) {
	shortSearchWait(t, 3*time.Second)
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.BodyBudget = 1 << 20 })
	sp := spyOn(h)
	sp.fn = func(n int, req *http.Request) *http.Response {
		if n == 1 {
			var occupied atomic.Int64
			fillBudget(t, h.s.bud, &occupied)
			time.AfterFunc(200*time.Millisecond, func() { h.s.bud.release(occupied.Load()) })
		}
		return nil
	}
	h.f.push("gho_aaa", searchCall("call_s1", "a"), reply{status: 200, body: bigSearchResp}, searchRound2())
	resp, out := gdo(t, h, searchPath(true), searchBudgetBody, nil)
	if resp.StatusCode != 200 || !strings.Contains(out, "It is Go 1.27.") {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	seen := sp.attempts()
	if len(seen) != 3 || seen[2].inUse < seen[2].length {
		t.Fatalf("round 2: %+v", seen)
	}
	waitBudgetZero(t, h.s.bud)
}
