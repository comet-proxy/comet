package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// sendCompacted sends body through the real handler and checks what reached
// the upstream: exactly want, with the budget in use while sending equal to
// its length, and everything given back afterwards.
func sendCompacted(t *testing.T, h *harness, path, body string, want []byte) {
	t.Helper()
	sp := spyOn(h)
	resp, out := h.do(t, path, body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	seen := sp.attempts()
	if len(seen) != 1 {
		t.Fatalf("%d attempts", len(seen))
	}
	reqs := h.f.requests("")
	up := reqs[len(reqs)-1].body
	if !bytes.Equal(up, want) {
		t.Fatalf("upstream body differs from applyEdits' (%d vs %d bytes):\n%.300s\n%.300s", len(up), len(want), up, want)
	}
	if string(up) == body {
		t.Fatal("body was not edited")
	}
	if seen[0].length != int64(len(up)) || seen[0].inUse != seen[0].length {
		t.Fatalf("budget in use %d while sending a %d-byte body (content length %d, client sent %d)", seen[0].inUse, len(up), seen[0].length, len(body))
	}
	waitBudgetZero(t, h.s.bud)
}

// A chat request over Copilot's body limit: its oldest images are replaced by
// a note. The body is compacted in place; upstream gets what the copy gave.
func TestCompactTrimmedImages(t *testing.T) {
	var imgs [][]byte
	for i := 0; i < 7; i++ {
		imgs = append(imgs, noisePNG(t, 40, 40, int64(100+i))) // too small to shrink: trimmed
	}
	body := chatImageBody(imgs...)
	limit := int64(len(body) - 1)
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ChatUpstreamMax = limit })
	es := h.s.fitImagesIf(context.Background(), epChat, []byte(body), true)
	if es == nil {
		t.Fatal("nothing to trim")
	}
	want := applyEdits([]byte(body), es, nil) // what fitImagesIf returned before
	sendCompacted(t, h, "/v1/chat/completions", body, want)
	if !strings.Contains(string(want), imgTrimmedNote) || int64(len(want)) > limit {
		t.Fatalf("not trimmed: %d bytes", len(want))
	}
}

// /v1/messages: an image over Claude's side limit is shrunk to JPEG. Its
// media_type comes before its data, so the edits grow the body (+1) before
// they cut it: that growth uses the headroom.
func TestCompactShrunkImageGrowthFirst(t *testing.T) {
	wide := base64.StdEncoding.EncodeToString(noisePNG(t, 8200, 20, 77))
	body := `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":[` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + wide + `"}},{"type":"text","text":"hi"}]}]}`
	h := newHarness(t, []string{"gho_aaa"}, nil)
	es := h.s.fitImagesIf(context.Background(), epMessages, []byte(body), true)
	if len(es) != 2 {
		t.Fatalf("%d edits", len(es))
	}
	sorted := cloneEdits(es)
	want := applyEdits([]byte(body), sorted, nil)
	if d := len(sorted[0].rep) - (sorted[0].end - sorted[0].start); d != 1 || len(want) >= len(body) {
		t.Fatalf("first edit grows by %d, body %d -> %d", d, len(body), len(want))
	}
	sendCompacted(t, h, "/v1/messages", body, want)
}

// stripChatParts dropping a part larger than maxInPlacePad: compacted, not
// padded, so upstream gets exactly what the copy gave; the string stop in
// front of it grows the body first.
func TestCompactStrippedPart(t *testing.T) {
	t.Parallel()
	audio := strings.Repeat("UklGRg", 2000)
	body := `{"model":"chat-m","stop":"x","messages":[{"role":"user","content":[{"type":"text","text":"listen"},` +
		`{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`
	b := []byte(body)
	ri := reqInfo{ep: epChat}
	if err := scanRequest(b, &ri, ""); err != nil {
		t.Fatal(err)
	}
	var m [1]member
	if !scanTop(b, m[:], "messages") || !m[0].found() {
		t.Fatal("no messages")
	}
	rep := stripChatParts(b, m[0].value)
	if rep == nil || m[0].value.end-m[0].value.start-len(rep) <= maxInPlacePad {
		t.Fatal("the strip does not exceed the pad limit")
	}
	edits := append(cloneEdits(ri.edits), edit{span: m[0].value, rep: rep})
	want := applyEdits(b, edits, nil) // the old copy
	if !strings.Contains(string(want), `"stop":["x"]`) || strings.Contains(string(want), "input_audio") {
		t.Fatalf("unexpected reference: %s", want)
	}
	h := newHarness(t, []string{"gho_aaa"}, nil)
	sendCompacted(t, h, "/v1/chat/completions", body, want)
}

// A 2 MB chat request over the body limit whose image is trimmed allocates
// about the body once (readBody's buffer, unpooled above 1 MB), not twice:
// the trimmed body is not copied.
func TestTrimAllocatesNoCopy(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop buffers at random")
	}
	img := base64.StdEncoding.EncodeToString(noisePNG(t, 40, 40, 5))
	body := `{"model":"chat-m","messages":[` + budgetTurns(2<<20, false) +
		`,{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + img + `"}}]}]}`
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ChatUpstreamMax = int64(len(body) - 1) })
	h.f.discard = true
	got := measureRequestAllocs(t, h, "/chat/completions", body)
	t.Logf("body %d B, allocated %d B (%d%%)", len(body), got, got*100/uint64(len(body)))
	if got > uint64(len(body))*5/4 {
		t.Fatalf("serving a %d-byte request with a trimmed image allocated %d bytes: the body is copied", len(body), got)
	}
	if n := h.s.stats.imagesTrimmed.Load(); n == 0 {
		t.Fatal("the image was not trimmed")
	}
}

// A Gemini request with web search whose images are trimmed: the search
// round appends its turn at msgsEnd, an offset into the translated body that
// must follow the edits in front of it.
func TestGeminiTrimKeepsMsgsEnd(t *testing.T) {
	var parts []string
	for i := 0; i < 7; i++ {
		parts = append(parts, `{"inlineData":{"mimeType":"image/png","data":"`+base64.StdEncoding.EncodeToString(noisePNG(t, 40, 40, int64(200+i)))+`"}}`)
	}
	body := `{"contents":[{"role":"user","parts":[` + strings.Join(parts, ",") + `,{"text":"latest Go?"}]}],"tools":[{"googleSearch":{}}]}`
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.ChatUpstreamMax = 40 << 10 })
	h.f.push("gho_aaa", searchRound1("web_search"), reply{status: 200, body: searchResp}, searchRound2())
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:streamGenerateContent?alt=sse", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	chats := h.f.requests("/chat/completions")
	if len(chats) != 2 {
		t.Fatalf("chat requests: %d\n%s", len(chats), h.logs.String())
	}
	if !strings.Contains(string(chats[0].body), imgTrimmedNote) || len(chats[0].body) > 40<<10 {
		t.Fatalf("round 1 not trimmed: %d bytes", len(chats[0].body))
	}
	var r2 struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(chats[1].body, &r2); err != nil {
		t.Fatalf("round 2 body is not JSON (%v): %.400s", err, chats[1].body)
	}
	last := r2.Messages[len(r2.Messages)-1]
	if len(r2.Messages) < 3 || last.Role != "tool" || last.ToolCallID != "call_s1" || !bytes.Contains(chats[1].body, []byte(imgTrimmedNote)) {
		t.Fatalf("round 2 messages: %+v", r2.Messages)
	}
}
