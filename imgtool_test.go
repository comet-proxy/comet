package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testImgTools returns the host's djpeg / cjpeg, or skips.
func testImgTools(t *testing.T) *imgTools {
	t.Helper()
	if !imgToolsSupported {
		t.Skip("no image tools on this platform")
	}
	d, err1 := exec.LookPath("djpeg")
	c, err2 := exec.LookPath("cjpeg")
	if err1 != nil || err2 != nil {
		t.Skip("djpeg/cjpeg not installed")
	}
	tl := &imgTools{djpeg: d, cjpeg: c}
	if err := tl.selfTest(); err != nil {
		t.Skipf("image tools unusable here: %v", err)
	}
	return tl
}

// photoJPEG: a noisy gradient, quality 95, like a photo or a busy screenshot.
func photoJPEG(t testing.TB, w, h int) string {
	t.Helper()
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	r := rand.New(rand.NewSource(int64(w*7 + h)))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Y[img.YOffset(x, y)] = uint8((x*255/w+y*255/h)/2 + r.Intn(24))
			c := img.COffset(x, y)
			img.Cb[c] = uint8(64 + x*128/w)
			img.Cr[c] = uint8(64 + y*128/h)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// twoColorJPEG: red left half, blue right half, with the given subsampling.
func twoColorJPEG(t *testing.T, w, h int, ratio image.YCbCrSubsampleRatio) string {
	t.Helper()
	img := image.NewYCbCr(image.Rect(0, 0, w, h), ratio)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{220, 30, 30, 255}
			if x >= w/2 {
				c = color.RGBA{30, 30, 220, 255}
			}
			yy, cb, cr := color.RGBToYCbCr(c.R, c.G, c.B)
			img.Y[img.YOffset(x, y)] = yy
			img.Cb[img.COffset(x, y)] = cb
			img.Cr[img.COffset(x, y)] = cr
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func decodeJPEG64(t *testing.T, s string) image.Image {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func checkTwoColor(t *testing.T, img image.Image, w, h int) {
	t.Helper()
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		t.Fatalf("size %v, want %dx%d", b, w, h)
	}
	near := func(a uint32, b int) bool { d := int(a>>8) - b; return d >= -12 && d <= 12 }
	for _, p := range []struct{ x, r, b int }{{w / 8, 220, 30}, {w * 7 / 8, 30, 220}} {
		r, g, b, _ := img.At(p.x, h/2).RGBA()
		if !near(r, p.r) || !near(g, 30) || !near(b, p.b) {
			t.Fatalf("pixel (%d,%d) = %d,%d,%d", p.x, h/2, r>>8, g>>8, b>>8)
		}
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDjpegScale(t *testing.T) {
	for _, c := range []struct{ long, target, want int }{
		{4000, 2048, 5}, {4096, 2048, 4}, {2100, 2048, 8}, {2048, 2048, 8}, {20000, 2048, 1},
	} {
		if got := djpegScale(c.long, c.target); got != c.want {
			t.Errorf("djpegScale(%d,%d)=%d want %d", c.long, c.target, got, c.want)
		}
	}
}

func TestParsePPM(t *testing.T) {
	rgb, w, h, ok := parsePPM(append([]byte("P6\n2 1\n255\n"), 1, 2, 3, 4, 5, 6))
	if !ok || w != 2 || h != 1 || !bytes.Equal(rgb, []byte{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("got %v %d %d %v", rgb, w, h, ok)
	}
	// pixel data that starts with whitespace or digits
	if rgb, _, _, ok := parsePPM(append([]byte("P6 1 1 255\n"), '\n', '7', ' ')); !ok || !bytes.Equal(rgb, []byte("\n7 ")) {
		t.Fatalf("tricky: %q %v", rgb, ok)
	}
	// much more data than any read buffer
	if _, w, h, ok := parsePPM(append([]byte("P6\n3000 2000\n255\n"), make([]byte, 3000*2000*3)...)); !ok || w != 3000 || h != 2000 {
		t.Fatalf("big: %d %d %v", w, h, ok)
	}
	for _, bad := range [][]byte{[]byte("P5\n1 1\n255\n\x00"), []byte("P6\n2 2\n255\n\x00\x00\x00"), nil} {
		if _, _, _, ok := parsePPM(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestBoxResizeRGBUniform(t *testing.T) {
	src := bytes.Repeat([]byte{10, 200, 90}, 7*5)
	dst := boxResizeRGB(src, 7, 5, 3, 2)
	if !bytes.Equal(dst, bytes.Repeat([]byte{10, 200, 90}, 6)) {
		t.Fatalf("got %v", dst)
	}
}

// The pure-Go YCbCr path: every subsampling, odd sizes.
func TestShrinkGoYCbCr(t *testing.T) {
	t.Parallel()
	for _, r := range []image.YCbCrSubsampleRatio{image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410} {
		out, ok, _ := shrinkImageWith(nil, twoColorJPEG(t, 1001, 777, r), 333, false)
		if !ok {
			t.Fatalf("%v: not shrunk", r)
		}
		checkTwoColor(t, decodeJPEG64(t, out), 333, 258)
	}
}

func TestShrinkTools(t *testing.T) {
	tl := testImgTools(t)
	src := twoColorJPEG(t, 4000, 3000, image.YCbCrSubsampleRatio420)
	n := imgToolOK.Load()
	out, ok, _ := shrinkImageWith(tl, src, 2048, true)
	if !ok || imgToolOK.Load() == n {
		t.Fatal("not shrunk by the tools")
	}
	checkTwoColor(t, decodeJPEG64(t, out), 2048, 1536)
	if again, _, _ := shrinkImageWith(tl, src, 2048, true); again != out {
		t.Fatal("tool output not deterministic")
	}
	// keeps its size: the djpeg | cjpeg pipeline
	small := photoJPEG(t, 640, 480)
	out, ok, _ = shrinkImageWith(tl, small, 2048, false)
	if !ok {
		t.Fatal("small not re-encoded")
	}
	if b := decodeJPEG64(t, out).Bounds(); b.Dx() != 640 || b.Dy() != 480 {
		t.Fatalf("size %v", b)
	}
	// PNG with transparency: Go flattens on white, cjpeg encodes
	png := base64.StdEncoding.EncodeToString(noisePNG(t, 1600, 900, 3))
	out, ok, _ = shrinkImageWith(tl, png, 512, false)
	if !ok {
		t.Fatal("png not shrunk")
	}
	if b := decodeJPEG64(t, out).Bounds(); b.Dx() != 512 || b.Dy() != 288 {
		t.Fatalf("png size %v", b)
	}
}

// A truncated JPEG: Go rejects it and the original stays; the tool paths
// must agree rather than encode djpeg's partial decode.
func TestShrinkToolsTruncatedJPEG(t *testing.T) {
	t.Parallel()
	tl := testImgTools(t)
	for _, sz := range [][2]int{{800, 600}, {3000, 2000}} {
		raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, sz[0], sz[1]))
		cut := base64.StdEncoding.EncodeToString(raw[:len(raw)*2/3])
		_, goOK, _ := shrinkImageWith(nil, cut, 2048, false)
		_, toolOK, _ := shrinkImageWith(tl, cut, 2048, false)
		if goOK != toolOK {
			t.Fatalf("%v: go ok=%v, tools ok=%v", sz, goOK, toolOK)
		}
	}
}

// A tool that fails on its own (exit 3) falls back to Go, cacheable. A
// timeout kills the whole process group and returns in time; it counts as the
// image's result (the Go stand-in is cacheable), so a slow image is not paid
// for on every turn.
func TestShrinkToolsFallbackAndTimeout(t *testing.T) {
	if !imgToolsSupported {
		t.Skip("no image tools on this platform")
	}
	bad := writeScript(t, "echo boom >&2\nexit 3\n")
	src := twoColorJPEG(t, 1001, 777, image.YCbCrSubsampleRatio420)
	out, ok, cacheable := shrinkImageWith(&imgTools{djpeg: bad, cjpeg: bad}, src, 333, false)
	if !ok || !cacheable {
		t.Fatalf("fallback ok=%v cacheable=%v", ok, cacheable)
	}
	checkTwoColor(t, decodeJPEG64(t, out), 333, 258)

	prev := imgToolTimeout
	imgToolTimeout = 200 * time.Millisecond // ample for /bin/sh to start; the scripts sleep 30 s
	t.Cleanup(func() { imgToolTimeout = prev })
	slow := writeScript(t, "sleep 30 &\nsleep 30\n") // a grandchild holds stdout too
	tl := &imgTools{djpeg: slow, cjpeg: slow}
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 640, 480))
	for _, target := range [][2]int{{640, 480}, {320, 240}} { // two tools piped, then one
		t0 := time.Now()
		_, err := tl.shrinkJPEG(raw, 640, 480, target[0], target[1], 80)
		if err == nil || errors.Is(err, errImgToolTransient) {
			t.Fatalf("%v: err=%v, want a non-transient timeout", target, err)
		}
		if d := time.Since(t0); d > 5*time.Second {
			t.Fatalf("%v: took %v", target, d)
		}
	}
	if _, ok, cacheable := shrinkImageWith(tl, photoJPEG(t, 640, 480), 2048, false); !ok || !cacheable {
		t.Fatalf("after a timeout: ok=%v cacheable=%v", ok, cacheable)
	}
}

// Failure classes: a tool's own error exit follows the image (cacheable);
// cjpeg failing first, djpeg then dying of SIGPIPE, is cjpeg's failure; a
// tool that cannot run or is killed by a signal has nothing to do with it.
func TestImgToolFailureClasses(t *testing.T) {
	if !imgToolsSupported {
		t.Skip("no image tools on this platform")
	}
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 640, 480))
	cat := writeScript(t, "exec cat\n")
	for _, c := range []struct {
		name      string
		dj, cj    string
		in        []byte
		transient bool
	}{
		{"cjpeg exits 1 while djpeg writes", cat, writeScript(t, "exit 1\n"), bytes.Repeat(raw, 50), false},
		{"djpeg warning exit 2", writeScript(t, "cat >/dev/null; printf 'P6\\n1 1\\n255\\nabc'; exit 2\n"), cat, raw, false},
		{"missing tool", "/nonexistent/djpeg", cat, raw, true},
		{"killed by signal", writeScript(t, "kill -9 $$\n"), cat, raw, true},
	} {
		_, err := (&imgTools{djpeg: c.dj, cjpeg: c.cj}).shrinkJPEG(c.in, 640, 480, 640, 480, 60)
		if err == nil {
			t.Fatalf("%s: no error", c.name)
		}
		if got := errors.Is(err, errImgToolTransient); got != c.transient {
			t.Fatalf("%s: transient=%v want %v (%v)", c.name, got, c.transient, err)
		}
	}
	flood := writeScript(t, "cat >/dev/null; exec yes\n")
	if _, err := (&imgTools{}).runTools([]byte("x"), 1<<10, 1<<20, []string{flood}); err == nil || !strings.Contains(err.Error(), "output over") {
		t.Fatalf("output limit: err=%v", err)
	}
}

// Scan count: 1 for a baseline JPEG, about ten for a progressive one; a bomb
// (hundreds of scans) is left as is without reaching the tools.
func TestJPEGScanCount(t *testing.T) {
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 320, 240))
	if n := jpegScanCount(raw); n != 1 {
		t.Fatalf("baseline scans=%d", n)
	}
	sos := []byte{0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00, 0x12}
	bomb := append(append([]byte{}, raw[:len(raw)-2]...), bytes.Repeat(sos, 300)...)
	bomb = append(bomb, 0xFF, 0xD9)
	if n := jpegScanCount(bomb); n <= maxJPEGScans {
		t.Fatalf("bomb scans=%d", n)
	}
	if imgToolsSupported {
		bad := writeScript(t, "exit 99\n")
		fb := imgToolFallbacks.Load()
		if _, ok, cacheable := shrinkImageWith(&imgTools{djpeg: bad, cjpeg: bad}, base64.StdEncoding.EncodeToString(bomb), 100, false); ok || !cacheable {
			t.Fatalf("bomb: ok=%v cacheable=%v", ok, cacheable)
		}
		if imgToolFallbacks.Load() != fb {
			t.Fatal("bomb reached the tools")
		}
	}
	if d, err := exec.LookPath("cjpeg"); err == nil && imgToolsSupported {
		prog, err := (&imgTools{}).runTools(ppmBytes(bytes.Repeat([]byte{90, 140, 200}, 64*48), 64, 48), 1<<16, 1<<20, []string{d, "-progressive"})
		if err != nil {
			t.Fatal(err)
		}
		if n := jpegScanCount(prog); n < 2 || n > 20 {
			t.Fatalf("progressive scans=%d", n)
		}
	}
}

// A GIF whose first frame is smaller than its logical screen is sized by the
// frame, not stretched.
func TestShrinkGIFFrameSmallerThanScreen(t *testing.T) {
	pal := color.Palette{color.White, color.Black, color.RGBA{200, 0, 0, 255}}
	fr := image.NewPaletted(image.Rect(0, 0, 3000, 20), pal)
	for i := range fr.Pix {
		fr.Pix[i] = uint8(i % 3)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{fr}, Delay: []int{0}, Config: image.Config{ColorModel: pal, Width: 9000, Height: 100}}); err != nil {
		t.Fatal(err)
	}
	src := base64.StdEncoding.EncodeToString(buf.Bytes())
	tools := []*imgTools{nil}
	if imgToolsSupported {
		if d, err := exec.LookPath("djpeg"); err == nil {
			if c, err := exec.LookPath("cjpeg"); err == nil {
				tools = append(tools, &imgTools{djpeg: d, cjpeg: c})
			}
		}
	}
	for _, tl := range tools {
		out, ok, _ := shrinkImageWith(tl, src, 2048, false)
		if !ok {
			t.Fatalf("tools=%v: not shrunk", tl != nil)
		}
		if b := decodeJPEG64(t, out).Bounds(); b.Dx() != 2048 || b.Dy() != 13 {
			t.Fatalf("tools=%v: size %v, want 2048x13", tl != nil, b)
		}
	}
}

func TestImgToolEnvIsolated(t *testing.T) {
	if !imgToolsSupported {
		t.Skip("no image tools on this platform")
	}
	t.Setenv("COMET_TEST_SECRET", "s3cret")
	dump := filepath.Join(t.TempDir(), "env")
	tool := writeScript(t, "env > "+dump+"\nexit 1\n")
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 64, 64))
	if _, err := (&imgTools{djpeg: tool, cjpeg: tool}).shrinkJPEG(raw, 64, 64, 32, 32, 80); err == nil {
		t.Fatal("expected failure")
	}
	b, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "COMET_TEST_SECRET") {
		t.Fatalf("environment leaked: %s", b)
	}
}

func TestExitTransient(t *testing.T) {
	if !imgToolsSupported {
		t.Skip()
	}
	run := func(script string) error { return exec.Command("/bin/sh", "-c", script).Run() }
	if exitTransient(run("exit 1")) || exitTransient(run("exit 2")) {
		t.Fatal("tool's own error treated as transient")
	}
	if !exitTransient(run("kill -9 $$")) || !exitTransient(run("exit 127")) || !exitTransient(run("exit 126")) {
		t.Fatal("signal / exec failure not transient")
	}
}

// Two instances: what one shrank, the other (nothing in memory) reads from
// the shared directory, byte for byte; "cannot shrink" is shared too. The
// files hold nothing readable without the image.
func TestImgSharedCache(t *testing.T) {
	dir := t.TempDir()
	sh := newImgShared(dir)
	prev := imgSharedCur.Swap(sh)
	t.Cleanup(func() { imgSharedCur.Store(prev) })
	forget := func() {
		imgCache.Lock()
		imgCache.m = map[[32]byte]string{}
		imgCache.order, imgCache.bytes = nil, 0
		imgCache.Unlock()
	}
	src := twoColorJPEG(t, 1001, 779, image.YCbCrSubsampleRatio420)
	out, ok := shrinkCached(src, 333, false)
	if !ok {
		t.Fatal("not shrunk")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "img", "*.img"))
	if len(files) != 1 {
		t.Fatalf("files %v", files)
	}
	if b, _ := os.ReadFile(files[0]); bytes.Contains(b, []byte(out[:64])) {
		t.Fatal("shared file is not sealed")
	}
	forget()
	n := imgCacheShared.Load()
	if again, ok := shrinkCached(src, 333, false); !ok || again != out || imgCacheShared.Load() == n {
		t.Fatal("not served from the shared cache")
	}
	// another side is another entry
	forget()
	if other, ok := shrinkCached(src, 200, false); !ok || other == out {
		t.Fatal("other side reused the cached result")
	}
	// "cannot shrink": a tiny JPEG only grows
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8)), &jpeg.Options{Quality: 1})
	tiny := base64.StdEncoding.EncodeToString(buf.Bytes())
	if _, ok := shrinkCached(tiny, 333, true); ok {
		t.Fatal("tiny reported shrunk")
	}
	forget()
	n = imgCacheShared.Load()
	if _, ok := shrinkCached(tiny, 333, true); ok || imgCacheShared.Load() == n {
		t.Fatal(`"cannot shrink" not shared`)
	}
	// over the file cap, the oldest go
	for i := 0; i < imgSharedMaxFiles+10; i++ {
		var k [32]byte
		k[0], k[1] = byte(i), byte(i>>8)
		sh.put(k, "go", "x")
	}
	sh.sweep(time.Now())
	if files, _ := filepath.Glob(filepath.Join(dir, "img", "*.img")); len(files) > imgSharedMaxFiles {
		t.Fatalf("%d files over the cap", len(files))
	}
	// sweep: idle entries go
	sh.sweep(time.Now().Add(2 * imgSharedIdle))
	if files, _ := filepath.Glob(filepath.Join(dir, "img", "*.img")); len(files) != 0 {
		t.Fatalf("not swept: %v", files)
	}
}

func hostImgTools() *imgTools {
	if !imgToolsSupported {
		return nil
	}
	d, err1 := exec.LookPath("djpeg")
	c, err2 := exec.LookPath("cjpeg")
	if err1 != nil || err2 != nil {
		return nil
	}
	return &imgTools{djpeg: d, cjpeg: c}
}

// Tiny timeouts, many times: Cancel may fire before Start returns, and must
// never kill(0) (that would take down the test binary itself).
func TestImgToolCancelBeforeStartReturns(t *testing.T) {
	if !imgToolsSupported {
		t.Skip()
	}
	tl := hostImgTools()
	if tl == nil {
		tl = &imgTools{djpeg: "/bin/cat", cjpeg: "/bin/cat"}
	}
	prev := imgToolTimeout
	t.Cleanup(func() { imgToolTimeout = prev })
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 64, 48))
	for i := 0; i < 300; i++ {
		imgToolTimeout = time.Duration(i%8+1) * 100 * time.Microsecond
		_, _ = tl.shrinkJPEG(raw, 64, 48, 64, 48, 60)
		_, _ = tl.shrinkJPEG(raw, 64, 48, 32, 24, 60)
	}
	if killGroup(0) == nil || killGroup(1) == nil || killGroup(-5) == nil {
		t.Fatal("killGroup must refuse pgid <= 1")
	}
}

// Bytes the decoders skip must not hide scans.
func TestJPEGScanCountNotBypassable(t *testing.T) {
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 320, 240))
	body, eoi := raw[:len(raw)-2], []byte{0xFF, 0xD9}
	scans := bytes.Repeat([]byte{0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00, 0x12}, 300)
	for name, junk := range map[string][]byte{
		"stray byte":        {0x00},
		"several stray":     {0x12, 0x34, 0x56},
		"FF00 between segs": {0xFF, 0x00, 0xFF, 0x00},
		"empty COM + stray": {0xFF, 0xFE, 0x00, 0x02, 0x00},
		"fill bytes":        {0xFF, 0xFF, 0xFF},
	} {
		f := append(append(append(append([]byte{}, body...), junk...), scans...), eoi...)
		if n := jpegScanCount(f); n <= maxJPEGScans {
			t.Errorf("%s: scans=%d, hidden", name, n)
		}
	}
	bad := append(append(append([]byte{}, raw[:2]...), 0xFF, 0xE0, 0x00, 0x01), raw[2:]...)
	if n := jpegScanCount(bad); n <= maxJPEGScans {
		t.Errorf("segLen<2: scans=%d", n)
	}
	if n := jpegScanCount(raw); n != 1 {
		t.Fatalf("baseline scans=%d", n)
	}
}

// djpeg killed by a signal while the real cjpeg exits 1 on truncated input:
// still transient.
func TestImgToolDjpegKilledCjpegFails(t *testing.T) {
	if !imgToolsSupported {
		t.Skip()
	}
	cj := writeScript(t, "cat >/dev/null; echo 'Premature end of input' >&2; exit 1\n")
	if tl := hostImgTools(); tl != nil {
		cj = tl.cjpeg
	}
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 64, 48))
	for _, dj := range []string{writeScript(t, "kill -9 $$\n"), writeScript(t, "printf 'P6\\n64 48\\n255\\nabc'; kill -9 $$\n")} {
		if _, err := (&imgTools{djpeg: dj, cjpeg: cj}).shrinkJPEG(raw, 64, 48, 64, 48, 60); !errors.Is(err, errImgToolTransient) {
			t.Fatalf("err=%v, want transient", err)
		}
	}
}

// djpeg refusing an image over the scan limit: left as is, not handed to Go.
func TestImgToolScanRefusalSkipsGo(t *testing.T) {
	if !imgToolsSupported {
		t.Skip()
	}
	dj := writeScript(t, "cat >/dev/null; echo 'djpeg: Scan number 101 exceeds maximum scans (100)' >&2; exit 1\n")
	tl := &imgTools{djpeg: dj, cjpeg: dj}
	raw, _ := base64.StdEncoding.DecodeString(photoJPEG(t, 640, 480))
	if _, err := tl.shrinkJPEG(raw, 640, 480, 320, 240, 60); !errors.Is(err, errImgRefused) {
		t.Fatalf("err=%v", err)
	}
	if out, ok, cacheable := shrinkImageWith(tl, base64.StdEncoding.EncodeToString(raw), 320, false); ok || out != "" || !cacheable {
		t.Fatalf("ok=%v cacheable=%v: a refused image must be left as is", ok, cacheable)
	}
	if real := hostImgTools(); real != nil {
		prog, err := real.runTools(ppmBytes(bytes.Repeat([]byte{90, 140, 200}, 64*48), 64, 48), 1<<16, 1<<20, []string{real.cjpeg, "-progressive"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := real.runTools(prog, 1<<16, 1<<20, []string{real.djpeg, "-maxscans", "1"}); !errors.Is(err, errImgRefused) {
			t.Fatalf("real djpeg: err=%v, want errImgRefused", err)
		}
	}
}
