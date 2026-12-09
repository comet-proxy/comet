package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const svgSmall = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 100"><rect x="10" y="10" width="80" height="80" fill="red"/></svg>`

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// svgPadded is svgSmall grown past svgTextMax with a comment, so it is not sent as text.
func svgPadded(inner string) string {
	return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 100"><!--` + strings.Repeat("x", svgTextMax) + `-->` + inner + `</svg>`
}

func TestSVGRenderSize(t *testing.T) {
	for _, c := range []struct {
		svg  string
		w, h int
	}{
		{`<svg viewBox="0 0 200 100"/>`, 1024, 512},
		{`<svg viewBox="0,0,100,200" width="10" height="10"/>`, 512, 1024}, // viewBox wins
		{`<?xml version="1.0"?><!DOCTYPE svg><!-- c --><svg width="300px" height="150px"/>`, 1024, 512},
		{`<svg width="2in" height="96pt"/>`, 1024, 683},
		{`<svg width="10mm" height="1cm"/>`, 1024, 1024},
		{`<svg width="100%" height="50%"/>`, 1024, 1024},
		{`<svg width="10em" height="5em"/>`, 1024, 1024},
		{`<svg width="10" height="1000"/>`, 16, 1024},
		{`<svg viewBox="0 0 100000 1"/>`, 1024, 16},
		{`<svg viewBox="0 0 0 10" width="10" height="20"/>`, 512, 1024},
		{`<svg>`, 1024, 1024},
		{`<svg:svg xmlns:svg="http://www.w3.org/2000/svg" viewBox="0 0 4 3"/>`, 1024, 768},
		{`<svg width="1" height="1" viewBox="0 0 30 10" aria-label="a&nbsp;b"/>`, 1024, 341},
	} {
		vw, vh, ok := svgRoot([]byte(c.svg))
		if !ok {
			t.Fatalf("%s: not svg", c.svg)
		}
		if w, h := svgRenderSize(vw, vh); w != c.w || h != c.h {
			t.Errorf("%s: %dx%d, want %dx%d", c.svg, w, h, c.w, c.h)
		}
	}
	for _, s := range []string{`<html><svg/></html>`, `not xml`, ``, `<?xml version="1.0"?>`} {
		if isSVG([]byte(s)) {
			t.Errorf("%q taken as svg", s)
		}
	}
}

func TestSVGTextEligibility(t *testing.T) {
	path := ` d="` + strings.Repeat("M0 0L1 1", 1000) + `"`
	for _, c := range []struct {
		name string
		svg  string
		ok   bool
	}{
		{"small", svgSmall, true},
		{"not svg", `<html>hi</html>`, false},
		{"not utf8", "<svg>\xff</svg>", false},
		{"too large", svgPadded(""), false},
		{"data url", `<svg><image href="data:image/png;base64,AAAA"/></svg>`, false},
		{"image", `<svg><IMAGE href="x.png"/></svg>`, false},
		{"feImage", `<svg><filter><feImage href="#a"/></filter></svg>`, false},
		{"xlink image", `<svg><use xlink:image="x"/></svg>`, false},
		{"path heavy", `<svg><path` + path + `/></svg>`, false},
		{"small path", `<svg><path d="M0 0L10 10"/></svg>`, true},
		{"paths under half", `<svg><path` + path + `/><desc>` + strings.Repeat("words ", 2000) + `</desc></svg>`, true},
	} {
		text, ok := svgText([]byte(c.svg))
		if ok != c.ok {
			t.Errorf("%s: ok=%v", c.name, ok)
		}
		if ok && !strings.HasPrefix(string(text), `[image/svg+xml]\n<svg`) {
			t.Errorf("%s: %s", c.name, text)
		}
	}
}

func TestSVGInlineAsText(t *testing.T) {
	for _, key := range []string{`"inlineData":{"mimeType"`, `"inline_data":{"mime_type"`} {
		body := `{"contents":[{"parts":[{"text":"what is this?"},{` + key + `:"image/svg+xml","data":"` + b64(svgSmall) + `"}}]}]}`
		m, res := tr(t, body, gemOpts{})
		parts := msgs(m)[0]["content"].([]any)
		if len(parts) != 2 || res.vision {
			t.Fatalf("%s: %v", key, parts)
		}
		if got := parts[1].(map[string]any)["text"]; got != "[image/svg+xml]\n"+svgSmall {
			t.Fatalf("%s: %v", key, got)
		}
	}
	// in a tool result's parts
	body := `{"contents":[{"parts":[{"functionResponse":{"name":"draw","response":{"output":"ok"},"parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"` + b64(svgSmall) + `"}}]}}]}]}`
	m, _ := tr(t, body, gemOpts{})
	if out, _ := json.Marshal(m); !strings.Contains(string(out), `[image/svg+xml]\n`) || strings.Contains(string(out), "data:image/svg") {
		t.Fatalf("tool result: %s", out)
	}
	// not text and not rendered: unsupported, never an svg image_url
	body = `{"contents":[{"parts":[{"text":"x"},{"inlineData":{"mimeType":"image/svg+xml","data":"` + b64(svgPadded("")) + `"}}]}]}`
	m, _ = tr(t, body, gemOpts{stripParts: true})
	if out, _ := json.Marshal(m); !strings.Contains(string(out), textUnsupported+"image/svg+xml]") || strings.Contains(string(out), "image_url") {
		t.Fatalf("large: %s", out)
	}
	if e := trErr(t, body, gemOpts{}); e.status != 400 || !strings.Contains(e.msg, "image/svg+xml") {
		t.Fatalf("%+v", e)
	}
}

func TestSVGDownloaded(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := context.Background()
	for _, svg := range []string{svgSmall, `<?xml version="1.0"?>` + svgSmall} {
		mt := sniffMime([]byte(svg), "image/svg+xml", "", "https://x/a.svg") // text/plain or text/xml
		p := h.s.downloadedParts(ctx, ctx, []byte(svg), mt, "a.svg")
		if len(p) != 1 || p[0].img || !strings.HasPrefix(string(p[0].text), `[file a.svg]\n`) {
			t.Fatalf("%s: %+v", mt, p)
		}
	}
	big := svgPadded(`<rect x="10" y="10" width="80" height="80" fill="red"/>`)
	p := h.s.downloadedParts(ctx, ctx, []byte(big), "text/plain", "b.svg")
	if len(p) != 1 || p[0].img || !strings.Contains(string(p[0].text), "(image/svg+xml) was downloaded but this type is not supported") {
		t.Fatalf("%+v", p)
	}
}

// --- rendering (ffmpeg with librsvg) ---

func needRSVG(t *testing.T) {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-decoders").Output()
	if err != nil || !bytes.Contains(out, []byte("librsvg")) {
		t.Skip("ffmpeg with librsvg not installed")
	}
}

// mediaServer is a server with the default config (changed by mod), for
// tests that call renderSVG or videoSheets directly: those read only s.cfg.
// Unlike newHarness it installs no log hook, so a parallel test may use it.
func mediaServer(t *testing.T, mod func(*Config)) *server {
	t.Helper()
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if mod != nil {
		mod(cfg)
	}
	return &server{cfg: cfg}
}

func decodePNG(t *testing.T, raw []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func isColor(c color.Color, r, g, b uint32) bool {
	cr, cg, cb, _ := c.RGBA()
	near := func(x, y uint32) bool { return x>>8+8 >= y && y+8 >= x>>8 }
	return near(cr, r) && near(cg, g) && near(cb, b)
}

func TestSVGRenderEndToEnd(t *testing.T) {
	needRSVG(t)
	h := newHarness(t, nil, func(c *Config) { c.SVGRender = true })
	svg := svgPadded(`<rect x="10" y="10" width="80" height="80" fill="red"/>`)
	body := `{"contents":[{"parts":[{"text":"what is this?"},{"inlineData":{"mimeType":"image/svg+xml","data":"` + b64(svg) + `"}},` +
		`{"functionResponse":{"name":"draw","response":{"output":"ok"},"parts":[{"inline_data":{"mime_type":"image/svg+xml","data":"` + b64(svg) + `"}}]}}]}]}`
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := string(h.f.requests("/chat/completions")[0].body)
	if strings.Count(up, "data:image/png;base64,") != 2 || strings.Contains(up, "svg+xml") {
		t.Fatalf("upstream: %s", clip([]byte(up), 400))
	}
	if h.s.stats.svgRendered.Load() != 2 {
		t.Fatal("stats")
	}
	if p := h.s.downloadedParts(context.Background(), context.Background(), []byte(svg), "text/plain", "b.svg"); len(p) != 1 || !p[0].img || p[0].mime != "image/png" {
		t.Fatalf("downloaded: %+v", p)
	}
	raw, err := h.s.renderSVG(context.Background(), []byte(svg))
	if err != nil {
		t.Fatal(err)
	}
	img := decodePNG(t, raw)
	if b := img.Bounds(); b.Dx() != 1024 || b.Dy() != 512 {
		t.Fatalf("size %v", b)
	}
	if !isColor(img.At(1000, 500), 255, 255, 255) || !isColor(img.At(250, 250), 255, 0, 0) {
		t.Fatalf("corner %v, shape %v", img.At(1000, 500), img.At(250, 250))
	}
}

func TestSVGRenderTallBounded(t *testing.T) {
	t.Parallel()
	needRSVG(t)
	s := mediaServer(t, nil)
	raw, err := s.renderSVG(context.Background(), []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="1000"><rect width="10" height="1000" fill="blue"/></svg>`))
	if err != nil {
		t.Fatal(err)
	}
	if b := decodePNG(t, raw).Bounds(); b.Dx() != 16 || b.Dy() != 1024 {
		t.Fatalf("size %v", b)
	}
}

func TestSVGRenderFailurePassesThrough(t *testing.T) {
	needRSVG(t)
	h := newHarness(t, nil, func(c *Config) { c.SVGRender = true })
	if _, err := h.s.renderSVG(context.Background(), []byte("<svg><g><rect")); err == nil {
		t.Fatal("broken svg rendered")
	}
	if _, err := h.s.renderSVG(context.Background(), []byte("<html/>")); err == nil {
		t.Fatal("non-svg rendered")
	}
	for _, ff := range []string{"ffmpeg", filepath.Join(t.TempDir(), "no-ffmpeg")} {
		h.s.cfg.FFmpeg = ff
		bad := svgPadded("<rect") // unterminated
		body := `{"contents":[{"parts":[{"text":"x"},{"inlineData":{"mimeType":"image/svg+xml","data":"` + b64(bad) + `"}}]}]}`
		resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", ff, resp.StatusCode, out)
		}
		reqs := h.f.requests("/chat/completions")
		up := string(reqs[len(reqs)-1].body)
		if !strings.Contains(up, textUnsupported+"image/svg+xml]") || strings.Contains(up, "image_url") {
			t.Fatalf("%s: upstream: %s", ff, clip([]byte(up), 400))
		}
	}
	if h.s.stats.svgFailed.Load() != 2 {
		t.Fatalf("failed %d", h.s.stats.svgFailed.Load())
	}
}

// External references are not loaded: ffmpeg hands librsvg the SVG from
// memory with no base file. The data: URL control shows images do render.
func TestSVGRenderNoExternalResources(t *testing.T) {
	t.Parallel()
	needRSVG(t)
	dir := t.TempDir()
	red := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := range red.Pix {
		if i%4 == 0 || i%4 == 3 {
			red.Pix[i] = 255
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, red)
	pngPath := filepath.Join(dir, "red.png")
	if err := os.WriteFile(pngPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	s := mediaServer(t, nil)
	for _, c := range []struct {
		href string
		red  bool
	}{
		{"file://" + pngPath, false},
		{pngPath, false},
		{"red.png", false},
		{"data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), true},
	} {
		svg := `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 100 100">` +
			`<image x="0" y="0" width="100" height="100" href="` + c.href + `" xlink:href="` + c.href + `"/></svg>`
		raw, err := s.renderSVG(context.Background(), []byte(svg))
		if err != nil {
			t.Fatalf("%s: %v", c.href[:min(len(c.href), 40)], err)
		}
		px := decodePNG(t, raw).At(512, 512)
		if c.red != isColor(px, 255, 0, 0) || (!c.red && !isColor(px, 255, 255, 255)) {
			t.Fatalf("%s: pixel %v", c.href[:min(len(c.href), 40)], px)
		}
	}
}

// A filter chain that would allocate gigabytes fails fast under the memory limit.
func TestSVGRenderMemoryBounded(t *testing.T) {
	needRSVG(t)
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1000 1000"><filter id="f" x="0" y="0" width="1" height="1">`)
	for i := 0; i < 3000; i++ {
		b.WriteString(`<feFlood flood-color="#` + fmt.Sprintf("%02x0000", i%256) + `" result="r` + strconv.Itoa(i) + `"/>`)
	}
	b.WriteString(`</filter><rect width="1000" height="1000" filter="url(#f)"/></svg>`)
	s := mediaServer(t, nil)
	start := time.Now()
	_, err := s.renderSVG(context.Background(), []byte(b.String()))
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v (err %v)", d, err)
	}
	if err == nil {
		t.Fatal("filter bomb rendered")
	}
}

// Mime variants (parameters, case, image/svg) are SVG too: never an image_url.
func TestSVGMimeVariants(t *testing.T) {
	for _, mt := range []string{"image/svg+xml; charset=utf-8", "image/svg+xml;charset=utf-8", "IMAGE/SVG+XML", "image/svg"} {
		body := `{"contents":[{"parts":[{"text":"x"},{"inlineData":{"mimeType":"` + mt + `","data":"` + b64(svgSmall) + `"}}]}]}`
		m, res := tr(t, body, gemOpts{})
		out, _ := json.Marshal(m)
		if res.vision || strings.Contains(string(out), "image_url") || !strings.Contains(string(out), `[image/svg+xml]\n`) {
			t.Fatalf("%s: %s", mt, out)
		}
		body = `{"contents":[{"parts":[{"text":"x"},{"inlineData":{"mimeType":"` + mt + `","data":"` + b64(svgPadded("")) + `"}}]}]}`
		m, _ = tr(t, body, gemOpts{stripParts: true})
		if out, _ := json.Marshal(m); strings.Contains(string(out), "image_url") {
			t.Fatalf("%s large: %s", mt, out)
		}
	}
	srv := &server{cfg: &Config{SVGRender: true}}
	if !srv.needsMedia([]byte(`{"mimeType":"IMAGE/SVG+XML"}`)) {
		t.Fatal("needsMedia misses an upper-case svg mime")
	}
}

// Filters make librsvg start one rayon thread per core; the render must pin it
// to one itself or a many-core host exceeds the memory cap. Simulates 64 cores.
func TestSVGRenderFilterManyCores(t *testing.T) {
	needRSVG(t)
	t.Setenv("RAYON_NUM_THREADS", "64")
	t.Setenv("MALLOC_ARENA_MAX", "")
	h := newHarness(t, nil, nil)
	raw, err := h.s.renderSVG(context.Background(), []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="900"><filter id="s"><feDropShadow dx="4" dy="4" stdDeviation="6"/></filter><rect x="100" y="100" width="900" height="600" fill="#39c" filter="url(#s)"/></svg>`))
	if err != nil {
		t.Fatalf("filter SVG with RAYON_NUM_THREADS=64 inherited: %v", err)
	}
	decodePNG(t, raw)
}
