package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"math/rand"
	"strings"
	"testing"
)

// sideRef is imgRef.side as it was before sideHeader (the reference).
func sideRef(r imgRef, b []byte) int {
	for _, n := range []int{4 << 10, 256 << 10} {
		b64 := headRef(r, b, n)
		head, err := base64.StdEncoding.DecodeString(b64[:len(b64)/4*4])
		if err != nil {
			return 0
		}
		if pngHeaderOK(head) {
			return int(max(binary.BigEndian.Uint32(head[16:20]), binary.BigEndian.Uint32(head[20:24])))
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(head)); err == nil {
			return max(cfg.Width, cfg.Height)
		}
		if len(b64) < n || !bytes.HasPrefix(head, []byte{0xFF, 0xD8}) {
			break
		}
	}
	return 0
}

func headRef(r imgRef, b []byte, n int) string {
	in := interior(b, r.data)
	if r.url {
		if i := bytes.IndexByte(in[:min(len(in), 256)], ','); i >= 0 {
			in = in[i+1:]
		}
	}
	in = in[:min(len(in), n+n/8)]
	if bytes.IndexByte(in, '\\') >= 0 {
		in = bytes.ReplaceAll(in, []byte(`\/`), []byte("/"))
	}
	return string(in[:min(len(in), n)])
}

// sideSamples are image files of every kind side handles, and broken ones.
func sideSamples(t *testing.T) [][]byte {
	t.Helper()
	var out [][]byte
	out = append(out, plainPNG(t, 64, 48), plainPNG(t, 9001, 3), noisePNG(t, 300, 200, 1), palettedPNGWithText(t, 40, 30, 6000))
	// PNG with a bad IHDR: zero width, wrong chunk name, wrong length
	for _, f := range []func(p []byte){
		func(p []byte) { binary.BigEndian.PutUint32(p[16:20], 0) },
		func(p []byte) { copy(p[12:16], "IHDX") },
		func(p []byte) { p[11] = 0x0c },
		func(p []byte) { binary.BigEndian.PutUint32(p[20:24], 0x80000001) },
	} {
		p := append([]byte(nil), plainPNG(t, 70, 20)...)
		f(p)
		out = append(out, p)
	}
	// GIF: global colour tables of every size, none, both versions
	for bits := 0; bits < 8; bits++ {
		pal := make(color.Palette, 1<<(bits+1))
		for i := range pal {
			pal[i] = color.RGBA{uint8(i), uint8(i * 3), 9, 255}
		}
		im := image.NewPaletted(image.Rect(0, 0, 33+bits, 517), pal)
		var g bytes.Buffer
		if err := gif.Encode(&g, im, &gif.Options{NumColors: len(pal)}); err != nil {
			t.Fatal(err)
		}
		out = append(out, g.Bytes())
		g87 := append([]byte(nil), g.Bytes()...)
		copy(g87, "GIF87a")
		out = append(out, g87)
		nogct := append([]byte(nil), g.Bytes()...)
		nogct[10] &^= 0x80
		out = append(out, nogct)
		g88 := append([]byte(nil), g.Bytes()...)
		copy(g88, "GIF88a")
		out = append(out, g88)
	}
	// JPEG, plain and with a big APP1 segment that pushes the frame header past 4 KiB
	var j bytes.Buffer
	_ = jpeg.Encode(&j, image.NewGray(image.Rect(0, 0, 120, 9100)), nil)
	out = append(out, j.Bytes())
	app := []byte{0xFF, 0xD8, 0xFF, 0xE1, 0x40, 0x00}
	app = append(app, bytes.Repeat([]byte{7}, 0x4000-2)...)
	out = append(out, append(app, j.Bytes()[2:]...))
	out = append(out, []byte("GIF89a"), []byte("\x89PNG\r\n\x1a\n"), []byte("not an image at all, just some text"), nil)
	return out
}

// mutations of one base64 payload: cut, padded, escaped, broken at chosen places.
func sideVariants(b64 string, r *rand.Rand) []string {
	out := []string{b64}
	for _, n := range []int{0, 1, 4, 20, 28, 31, 32, 33, 36, 40, 60, 100, 1000, 1044, 1048, 1052, 4092, 4095, 4096, 4097, 4100, 5000} {
		if n <= len(b64) {
			out = append(out, b64[:n])
		}
	}
	at := func(i int, s string) {
		if i <= len(b64) {
			out = append(out, b64[:i]+s+b64[i:])
		}
	}
	for _, i := range []int{0, 3, 16, 31, 32, 33, 100, 1043, 4000, 4095, 4096, 4097, 4600, 5000} {
		for _, s := range []string{"=", "==", "!", "\n", "\r\n", " ", `\/`, `\\`, `/`, "-", "_", "\x00", "\xff"} {
			at(i, s)
		}
	}
	// escaped slashes throughout, as some JSON encoders write them
	out = append(out, strings.ReplaceAll(b64, "/", `\/`))
	// padding variants at the end
	out = append(out, strings.TrimRight(b64, "="), b64+"=", b64+"AAAA")
	// random single-byte damage
	for k := 0; k < 6 && len(b64) > 0; k++ {
		p := []byte(b64)
		p[r.Intn(min(len(p), 5000))] = "=/+\\!A\n"[r.Intn(7)]
		out = append(out, string(p))
	}
	return out
}

func TestSideMatchesReference(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(1))
	n := 0
	fast := map[bool]int{} // header path taken: with a size, and with 0
	check := func(payload string, url bool) {
		t.Helper()
		body := []byte(`"` + payload + `"`)
		ref := imgRef{data: span{0, len(body)}, url: url}
		if got, want := ref.side(body), sideRef(ref, body); got != want {
			t.Fatalf("url=%v payload %.80q (len %d): side %d, reference %d", url, payload, len(payload), got, want)
		}
		if s, ok := ref.sideHeader(body); ok {
			fast[s > 0]++
		}
		n++
	}
	for _, raw := range sideSamples(t) {
		for _, v := range sideVariants(base64.StdEncoding.EncodeToString(raw), r) {
			check(v, false)
			for _, pre := range []string{"data:image/png;base64,", `data:image\/png;base64,`, "data:image/gif;base64", "data:" + strings.Repeat("x", 260) + ";base64,", ""} {
				check(pre+v, true)
			}
		}
	}
	// random bytes behind a real header, and random base64-ish text
	for i := 0; i < 3000; i++ {
		raw := make([]byte, r.Intn(64))
		r.Read(raw)
		switch r.Intn(3) {
		case 0:
			raw = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR"), raw...)
		case 1:
			raw = append([]byte("GIF89a"), raw...)
		}
		s := base64.StdEncoding.EncodeToString(raw)
		if r.Intn(4) == 0 {
			s = s[:r.Intn(len(s)+1)]
		}
		check(s, false)
		check("data:image/png;base64,"+s, true)
	}
	t.Logf("%d payloads; header path: %d with a size, %d with 0", n, fast[true], fast[false])
	if fast[true] == 0 || fast[false] == 0 {
		t.Fatal("the header path was not exercised")
	}
}

// The header path does not allocate.
func TestSideHeaderNoAlloc(t *testing.T) {
	body := []byte(`"` + base64.StdEncoding.EncodeToString(plainPNG(t, 1280, 800)) + `"`)
	ref := imgRef{data: span{0, len(body)}}
	if a := testing.AllocsPerRun(100, func() { _ = ref.side(body) }); a != 0 {
		t.Fatalf("%v allocations", a)
	}
}

func FuzzSide(f *testing.F) {
	f.Add([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x00\x01\x00\x00\x00\x00\x02xxxxxxxx"), 0, "")
	f.Add([]byte("GIF89a\x10\x00\x20\x00\x80\x00\x00abcdef"), 3, `\/`)
	f.Fuzz(func(t *testing.T, raw []byte, at int, ins string) {
		s := base64.StdEncoding.EncodeToString(raw)
		if at >= 0 && at <= len(s) {
			s = s[:at] + ins + s[at:]
		}
		for _, url := range []bool{false, true} {
			p := s
			if url {
				p = "data:image/png;base64," + s
			}
			body := []byte(`"` + p + `"`)
			ref := imgRef{data: span{0, len(body)}, url: url}
			if got, want := ref.side(body), sideRef(ref, body); got != want {
				t.Fatalf("side %d, reference %d", got, want)
			}
		}
	})
}
