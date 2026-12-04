package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"strings"
	"testing"
)

func noisePNG(t *testing.T, w, h int, seed int64) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	r := rand.New(rand.NewSource(seed))
	r.Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func plainPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func chatImageBody(imgs ...[]byte) string {
	var parts []string
	for _, im := range imgs {
		parts = append(parts, `{"type":"image_url","image_url":{"url":"data:image/png;base64,`+base64.StdEncoding.EncodeToString(im)+`"}}`)
	}
	return `{"model":"chat-m","messages":[{"role":"system","content":"sys"},{"role":"user","content":[{"type":"text","text":"look"},` + strings.Join(parts, ",") + `]}]}`
}

func upstreamParts(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	var parts []map[string]any
	_ = json.Unmarshal(doc.Messages[len(doc.Messages)-1].Content, &parts)
	return parts
}

func TestImageShrinkOverChatLimit(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := chatImageBody(noisePNG(t, 900, 900, 1), noisePNG(t, 900, 900, 2), noisePNG(t, 900, 900, 3))
	if len(body) < 5<<20 {
		t.Fatalf("test body only %d bytes", len(body))
	}
	for round := 0; round < 2; round++ {
		if resp, out := h.do(t, "/v1/chat/completions", body, nil); resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
	}
	reqs := h.f.requests("/chat/completions")
	up := reqs[0].body
	if len(up) > 5<<20 {
		t.Fatalf("upstream body still %d bytes", len(up))
	}
	if !bytes.Equal(up, reqs[1].body) {
		t.Fatal("shrinking is not deterministic across turns")
	}
	parts := upstreamParts(t, up)
	if len(parts) != 4 {
		t.Fatalf("parts: %d", len(parts))
	}
	for _, p := range parts[1:] {
		u := p["image_url"].(map[string]any)["url"].(string)
		if !strings.HasPrefix(u, "data:image/jpeg;base64,") {
			t.Fatalf("not shrunk: %.40s", u)
		}
		raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(u, "data:image/jpeg;base64,"))
		if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if h.s.stats.imagesShrunk.Load() != 6 { // 3 images x 2 turns
		t.Fatalf("stats: %d", h.s.stats.imagesShrunk.Load())
	}
	// a body under the limit is forwarded untouched
	small := chatImageBody(noisePNG(t, 300, 300, 4))
	h.do(t, "/v1/chat/completions", small, nil)
	if got := h.f.requests("/chat/completions")[2].body; string(got) != small {
		t.Fatal("small body changed")
	}
}

func TestImageTrimOldestInBatches(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ChatUpstreamMax = 40 << 10 })
	var imgs [][]byte
	for i := 0; i < 12; i++ {
		imgs = append(imgs, noisePNG(t, 40, 40, int64(i))) // ~6.5 KB each, too small to shrink
	}
	body := chatImageBody(imgs...)
	if resp, out := h.do(t, "/v1/chat/completions", body, nil); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := h.f.requests("/chat/completions")[0].body
	parts := upstreamParts(t, up)[1:]
	trimmed := 0
	for i, p := range parts {
		if p["type"] == "text" {
			if i != trimmed {
				t.Fatalf("part %d trimmed out of order", i)
			}
			trimmed++
		}
	}
	if trimmed == 0 || trimmed%imgTrimBatch != 0 || len(up) > 40<<10 || !strings.Contains(string(up), "earlier image omitted") {
		t.Fatalf("trimmed %d, %d bytes", trimmed, len(up))
	}
	if !strings.Contains(string(up), `"content":"sys"`) {
		t.Fatal("system message changed")
	}

	off := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ChatUpstreamMax = 40 << 10; c.ImageTrim = false; c.ImageShrink = false })
	off.do(t, "/v1/chat/completions", body, nil)
	if string(off.f.requests("/chat/completions")[0].body) != body {
		t.Fatal("changed while disabled")
	}
}

func TestImageMessagesHardLimits(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	wide := base64.StdEncoding.EncodeToString(plainPNG(t, 8200, 20))
	ok := base64.StdEncoding.EncodeToString(plainPNG(t, 100, 100))
	body := `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":[` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + wide + `"}},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + ok + `"}},{"type":"text","text":"hi"}]}]}`
	if resp, out := h.do(t, "/v1/messages", body, nil); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := string(h.f.requests("/v1/messages")[0].body)
	if strings.Contains(up, wide) || !strings.Contains(up, ok) || strings.Count(up, `"media_type":"image/jpeg"`) != 1 {
		t.Fatalf("messages body: %.300s", up)
	}
}

func TestImageCleanRetry(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	good := plainPNG(t, 50, 50)
	broken := good[:len(good)-30]
	body := chatImageBody(good, broken)
	h.f.push("cop-gho_aaa", reply{status: 400, body: `Bad Request`})
	if resp, out := h.do(t, "/v1/chat/completions", body, nil); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	reqs := h.f.requests("/chat/completions")
	if len(reqs) != 2 {
		t.Fatalf("%d upstream requests", len(reqs))
	}
	parts := upstreamParts(t, reqs[1].body)
	if parts[1]["type"] != "image_url" || parts[2]["type"] != "text" || !strings.Contains(parts[2]["text"].(string), "could not be decoded") {
		t.Fatalf("cleaned parts: %v", parts)
	}
	// a 400 with nothing to clean is passed through after one attempt
	h.f.push("cop-gho_aaa", reply{status: 400, body: `{"error":{"message":"bad field"}}`})
	if resp, _ := h.do(t, "/v1/chat/completions", chatImageBody(good), nil); resp.StatusCode != 400 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if n := len(h.f.requests("/chat/completions")); n != 3 {
		t.Fatalf("%d upstream requests", n)
	}
}

func TestStripJPEGICC(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = 99
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, nil)
	plain := b.Bytes()
	seg := append([]byte{0xFF, 0xE2, 0, 0}, []byte("ICC_PROFILE\x00\x01\x01fakeprofile")...)
	seg[2], seg[3] = byte((len(seg)-2)>>8), byte(len(seg)-2)
	withICC := append(append(append([]byte{}, plain[:2]...), seg...), plain[2:]...)
	out, ok := stripJPEGICC(withICC)
	if !ok || !bytes.Equal(out, plain) {
		t.Fatal("ICC segment not stripped")
	}
	if _, ok := stripJPEGICC(plain); ok {
		t.Fatal("stripped a JPEG without ICC")
	}
	if !decodes(plain) || decodes(plain[:len(plain)/2]) {
		t.Fatal("decodes")
	}
	_ = color.White
}

func TestUnknownModel404(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.loadCatalog(t)
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"no-such","messages":[]}`, nil)
	if m := mustJSON(t, []byte(out)); resp.StatusCode != 404 || m["error"].(map[string]any)["code"] != "model_not_found" {
		t.Fatalf("chat: %d %s", resp.StatusCode, out)
	}
	resp, out = h.do(t, "/v1/messages", `{"model":"no-such","max_tokens":5,"messages":[]}`, nil)
	if m := mustJSON(t, []byte(out)); resp.StatusCode != 404 || m["error"].(map[string]any)["type"] != "not_found_error" {
		t.Fatalf("messages: %d %s", resp.StatusCode, out)
	}
	resp, out = h.do(t, "/v1beta/models/no-such:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, map[string]string{"x-goog-api-key": "sk-test"})
	if resp.StatusCode != 404 || !strings.Contains(string(out), "NOT_FOUND") {
		t.Fatalf("gemini: %d %s", resp.StatusCode, out)
	}
}

func TestImageHardLimitOnChat(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := chatImageBody(plainPNG(t, 20, 8100))
	h.do(t, "/v1/chat/completions", body, nil)
	parts := upstreamParts(t, h.f.requests("/chat/completions")[0].body)
	if u := parts[1]["image_url"].(map[string]any)["url"].(string); !strings.HasPrefix(u, "data:image/jpeg;base64,") {
		t.Fatal("8100 px image not downscaled on chat")
	}
}

// palettedPNGWithText: a paletted PNG with a large tEXt chunk between IHDR and
// PLTE, so the size is in the first bytes but PLTE is not.
func palettedPNGWithText(t *testing.T, w, h, textLen int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	chunk := append([]byte("tEXt"), append([]byte("Comment\x00"), bytes.Repeat([]byte("x"), textLen)...)...)
	var c bytes.Buffer
	_ = binary.Write(&c, binary.BigEndian, uint32(len(chunk)-4))
	c.Write(chunk)
	_ = binary.Write(&c, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	ihdrEnd := 8 + 25
	out := append(append(append([]byte{}, raw[:ihdrEnd]...), c.Bytes()...), raw[ihdrEnd:]...)
	if _, _, err := image.DecodeConfig(bytes.NewReader(out)); err != nil {
		t.Fatal("test image does not decode:", err)
	}
	return out
}

func TestSidePalettedPNG(t *testing.T) {
	raw := palettedPNGWithText(t, 9000, 10, 8<<10)
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` +
		base64.StdEncoding.EncodeToString(raw) + `"}}]}]}`)
	imgs := findImages(body)
	if len(imgs) != 1 {
		t.Fatal(len(imgs))
	}
	if s := imgs[0].side(body); s != 9000 {
		t.Fatalf("side %d, want 9000", s)
	}
}
