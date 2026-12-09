package main

import (
	"bytes"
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

// stripChatParts dropping a part larger than maxInPlacePad: compacted, not
// padded, so upstream gets exactly what the copy gave; the string stop in
// front of it grows the body first.
func TestCompactStrippedPart(t *testing.T) {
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
