package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"maps"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Differential tests of sideJPEG (through side) against sideRef, the side of
// before sideHeader and sideJPEG (images_side_test.go).

// jpegSeg is one marker segment: FF m, its length, the payload.
func jpegSeg(m byte, payload []byte) []byte {
	n := len(payload) + 2
	return append([]byte{0xFF, m, byte(n >> 8), byte(n)}, payload...)
}

// afterSOI inserts bytes right after the SOI marker.
func afterSOI(jpg []byte, ins ...[]byte) []byte {
	out := append([]byte(nil), jpg[:2]...)
	for _, s := range ins {
		out = append(out, s...)
	}
	return append(out, jpg[2:]...)
}

// padSegs is APP1 segments of random content, exactly total bytes (0, or 4
// and more), as an EXIF block with an embedded thumbnail would be.
func padSegs(r *rand.Rand, total int) []byte {
	var out []byte
	for total > 0 {
		k := min(total, 65000)
		if rest := total - k; rest > 0 && rest < 4 {
			k -= 4
		}
		p := make([]byte, k-4)
		r.Read(p)
		copy(p, "Exif\x00\x00")
		out = append(out, jpegSeg(0xE1, p)...)
		total -= k
	}
	return out
}

// sofAt is the offset of the first SOFn marker, walking the segments.
func sofAt(raw []byte) int {
	for i := 2; i+4 <= len(raw) && raw[i] == 0xFF; {
		if m := raw[i+1]; m >= 0xC0 && m <= 0xC3 {
			return i
		}
		i += 2 + int(raw[i+2])<<8 + int(raw[i+3])
	}
	return -1
}

func encJPEG(t testing.TB, im image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, im, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var (
	app0JFIF   = jpegSeg(0xE0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"))
	app14Adobe = jpegSeg(0xEE, []byte("Adobe\x00\x64\x00\x00\x00\x00\x01"))
)

// jpegKinds are encoder output and the variants of it side must agree on.
func jpegKinds(t testing.TB) map[string][]byte {
	t.Helper()
	rgb := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for i := range rgb.Pix {
		rgb.Pix[i] = byte(i * 7)
	}
	bases := map[string][]byte{
		"gray": encJPEG(t, image.NewGray(image.Rect(0, 0, 16, 16))),
		"ycc":  encJPEG(t, rgb),
		"tall": encJPEG(t, image.NewGray(image.Rect(0, 0, 120, 9100))),
		"wide": encJPEG(t, image.NewRGBA(image.Rect(0, 0, 9001, 8))),
	}
	out := map[string][]byte{}
	for name, j := range bases {
		s := sofAt(j)
		if s < 0 {
			t.Fatalf("%s: no SOF", name)
		}
		with := func(f func(p []byte)) []byte {
			p := append([]byte(nil), j...)
			f(p)
			return p
		}
		out[name] = j
		out[name+"/jfif"] = afterSOI(j, app0JFIF)
		out[name+"/adobe"] = afterSOI(j, app14Adobe)
		out[name+"/sof1"] = with(func(p []byte) { p[s+1] = 0xC1 })
		out[name+"/sof2"] = with(func(p []byte) { p[s+1] = 0xC2 })
		out[name+"/sof2/jfif"] = afterSOI(out[name+"/sof2"], app0JFIF)
		out[name+"/sof3"] = with(func(p []byte) { p[s+1] = 0xC3 })
		out[name+"/prec12"] = with(func(p []byte) { p[s+4] = 12 })
	}
	return out
}

// jpegCrafted are headers written by hand: markers and lengths the encoder
// never writes. Only the headers matter to side.
func jpegCrafted() map[string][]byte {
	soi := []byte{0xFF, 0xD8}
	eoi := []byte{0xFF, 0xD9}
	sos := jpegSeg(0xDA, []byte{1, 1, 0, 0, 63, 0})
	sof := func(m, prec byte, h, w int, comps ...[3]byte) []byte {
		p := []byte{prec, byte(h >> 8), byte(h), byte(w >> 8), byte(w), byte(len(comps))}
		for _, c := range comps {
			p = append(p, c[:]...)
		}
		return jpegSeg(m, p)
	}
	g := [3]byte{1, 0x11, 0}
	ok1 := sof(0xC0, 8, 300, 700, g)
	ycc := func(hv0, hv1, hv2 byte) []byte {
		return sof(0xC0, 8, 4000, 9000, [3]byte{1, hv0, 0}, [3]byte{2, hv1, 1}, [3]byte{3, hv2, 1})
	}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	scan := []byte{0x12, 0x34, 0xFF, 0x00, 0x56}
	return map[string][]byte{
		"minimal":         cat(soi, ok1, sos, scan, eoi),
		"jfif":            cat(soi, app0JFIF, ok1, eoi),
		"no sos":          cat(soi, ok1, eoi),
		"sos first":       cat(soi, sos, ok1, eoi),
		"eoi first":       cat(soi, eoi, ok1, sos),
		"two sof":         cat(soi, ok1, sof(0xC0, 8, 1, 9500, g), sos),
		"two sof jfif":    cat(soi, app0JFIF, ok1, sof(0xC0, 8, 1, 9500, g), sos),
		"fill bytes":      cat(soi, []byte{0xFF, 0xFF, 0xFF}, ok1, sos),
		"rst":             cat(soi, []byte{0xFF, 0xD0, 0xFF, 0xD7}, ok1, sos),
		"junk":            cat(soi, []byte{0x00, 0x11, 0xFE}, ok1, sos),
		"ff00":            cat(soi, []byte{0xFF, 0x00}, ok1, sos),
		"com dri dht dqt": cat(soi, jpegSeg(0xFE, []byte("hi")), jpegSeg(0xDD, []byte{0, 4}), jpegSeg(0xC4, make([]byte, 30)), jpegSeg(0xDB, make([]byte, 65)), ok1, sos),
		"all apps":        cat(soi, jpegSeg(0xE0, nil), jpegSeg(0xE5, []byte{1}), jpegSeg(0xEE, []byte("Adob")), jpegSeg(0xEF, nil), ok1, sos),
		"marker 01":       cat(soi, jpegSeg(0x01, nil), ok1, sos),
		"marker c8":       cat(soi, jpegSeg(0xC8, nil), ok1, sos),
		"marker f3":       cat(soi, jpegSeg(0xF3, nil), ok1, sos),
		"sof5":            cat(soi, sof(0xC5, 8, 10, 10, g), sos),
		"sof9":            cat(soi, sof(0xC9, 8, 10, 10, g), sos),
		"length 0":        cat(soi, []byte{0xFF, 0xE1, 0, 0}, ok1, sos),
		"length 1":        cat(soi, []byte{0xFF, 0xE1, 0, 1}, ok1, sos),
		"length 2":        cat(soi, []byte{0xFF, 0xE1, 0, 2}, ok1, sos),
		"length 3":        cat(soi, []byte{0xFF, 0xE1, 0, 3}, ok1, sos),
		"length long":     cat(soi, []byte{0xFF, 0xE1, 0xFF, 0xF0}, ok1, sos),
		"sof len 10":      cat(soi, jpegSeg(0xC0, []byte{8, 1, 0, 1, 0, 1, 1, 0x11, 0, 0}), sos),
		"sof ncomp":       cat(soi, jpegSeg(0xC0, []byte{8, 1, 0, 1, 0, 3, 1, 0x11, 0}), sos),
		"sof prec 12":     cat(soi, sof(0xC0, 12, 10, 10, g), sos),
		"sof zero":        cat(soi, sof(0xC0, 8, 0, 0, g), sos),
		"sof height 0":    cat(soi, sof(0xC0, 8, 0, 8100, g), sos),
		"sof max":         cat(soi, sof(0xC0, 8, 65535, 3, g), sos),
		"sof tq":          cat(soi, sof(0xC0, 8, 10, 10, [3]byte{1, 0x11, 4}), sos),
		"sof hv 0":        cat(soi, sof(0xC0, 8, 10, 10, [3]byte{1, 0x01, 0}), sos),
		"sof hv 5":        cat(soi, sof(0xC0, 8, 10, 10, [3]byte{1, 0x51, 0}), sos),
		"ycc 420":         cat(soi, ycc(0x22, 0x11, 0x11), sos),
		"ycc 3":           cat(soi, ycc(0x31, 0x11, 0x11), sos),
		"ycc flex":        cat(soi, ycc(0x21, 0x12, 0x11), sos),
		"ycc indivisible": cat(soi, ycc(0x41, 0x31, 0x11), sos),
		"ycc repeated id": cat(soi, sof(0xC0, 8, 10, 10, [3]byte{1, 0x11, 0}, [3]byte{1, 0x11, 0}, [3]byte{3, 0x11, 0}), sos),
		"cmyk adobe":      cat(soi, app14Adobe, sof(0xC0, 8, 20, 8200, [3]byte{1, 0x11, 0}, [3]byte{2, 0x11, 0}, [3]byte{3, 0x11, 0}, [3]byte{4, 0x11, 0}), sos),
		"ycck":            cat(soi, app14Adobe, sof(0xC2, 8, 20, 30, [3]byte{1, 0x22, 0}, [3]byte{2, 0x11, 0}, [3]byte{3, 0x11, 0}, [3]byte{4, 0x22, 0}), sos),
		"cmyk bad hv":     cat(soi, sof(0xC0, 8, 20, 30, [3]byte{1, 0x22, 0}, [3]byte{2, 0x11, 0}, [3]byte{3, 0x11, 0}, [3]byte{4, 0x11, 0}), sos),
		"app0 short":      cat(soi, jpegSeg(0xE0, []byte("JFI")), ok1, sos),
		"app14 short":     cat(soi, jpegSeg(0xEE, []byte("Adobe")), ok1, sos),
		// bytes 8..24 make pngHeaderOK true: sideDecode answers with them
		"png lookalike": cat(soi, jpegSeg(0xE1, []byte("\x00\x00\x00\x00\x00\x0dIHDR\x00\x00\x23\x45\x00\x00\x00\x07pad")), ok1, sos),
		"soi only":      soi,
		"soi ff":        {0xFF, 0xD8, 0xFF},
	}
}

// sideCheck compares side with sideRef on one payload, bare and as data URLs.
type sideCheck struct {
	t       *testing.T
	n, seen int
	paths   map[string]int // sideJPEG outcomes
	urls    []string
}

func (c *sideCheck) one(payload string, url bool) {
	c.t.Helper()
	if c.seen++; raceEnabled && c.seen%4 != 0 {
		return // a quarter of them, for time: there is no concurrency here
	}
	body := []byte(`"` + payload + `"`)
	ref := imgRef{data: span{0, len(body)}, url: url}
	if got, want := ref.side(body), sideRef(ref, body); got != want {
		c.t.Fatalf("url=%v payload %.100q (len %d): side %d, reference %d", url, payload, len(payload), got, want)
	}
	switch n, ok := ref.sideJPEG(body); {
	case !ok:
		c.paths["sideDecode"]++
	case n > 0:
		c.paths["sideJPEG, a size"]++
	default:
		c.paths["sideJPEG, 0"]++
	}
	c.n++
}

func (c *sideCheck) all(b64 string) {
	c.t.Helper()
	c.one(b64, false)
	for _, pre := range c.urls {
		c.one(pre+b64, true)
	}
}

func newSideCheck(t *testing.T) *sideCheck {
	return &sideCheck{t: t, paths: map[string]int{}, urls: []string{"data:image/jpeg;base64,"}}
}

func (c *sideCheck) report() {
	c.t.Logf("%d payloads: %v", c.n, c.paths)
}

// SOF placed inside the 4 KiB window, across its end, between the windows,
// across the end of the 256 KiB window, and past it.
var sofTargets = []int{0, 600, 3000, 3056, 3064, 3068, 3072, 3076, 3088, 4000, 10000, 30000, 60000,
	150000, 196580, 196590, 196596, 196600, 196604, 196608, 200000, 300000}

func TestSideJPEGKinds(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(2))
	c := newSideCheck(t)
	c.urls = append(c.urls, `data:image\/jpeg;base64,`, "data:image/jpeg;name=photo.jpg;base64,", "data:image/jpeg;base64", "data:"+strings.Repeat("x", 300)+";base64,")
	kinds := jpegKinds(t)
	for _, name := range slices.Sorted(maps.Keys(kinds)) {
		j := kinds[name]
		s := sofAt(j)
		for _, target := range sofTargets {
			pad := target - s
			if target == 0 {
				pad = 0
			}
			if pad != 0 && pad < 4 {
				continue
			}
			raw := afterSOI(j, padSegs(r, pad))
			b64 := base64.StdEncoding.EncodeToString(raw)
			if name == "ycc" || target <= 3072 || target == 30000 {
				c.all(b64)
			} else {
				c.one(b64, false)
			}
		}
	}
	c.report()
	if c.paths["sideJPEG, a size"] == 0 || c.paths["sideJPEG, 0"] == 0 {
		t.Fatal("sideJPEG was not exercised")
	}
}

func TestSideJPEGCrafted(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(3))
	c := newSideCheck(t)
	crafted := jpegCrafted()
	for _, name := range slices.Sorted(maps.Keys(crafted)) {
		raw := crafted[name]
		for _, pad := range []int{0, 3066, 10000, 196590} {
			p := afterSOI(raw, padSegs(r, pad))
			b64 := base64.StdEncoding.EncodeToString(p)
			c.all(b64)
			if pad <= 3066 {
				// cut at every byte, and at every character near the end
				for n := 0; n < len(p); n++ {
					if pad == 0 || n > len(p)-40 {
						c.one(base64.StdEncoding.EncodeToString(p[:n]), false)
					}
				}
				for n := max(0, len(b64)-60); n < len(b64); n++ {
					c.one(b64[:n], false)
				}
			}
		}
	}
	c.report()
}

// jpegMutations: one base64 payload cut, padded, escaped and broken at
// positions inside and outside both windows and around the frame header.
func jpegMutations(b64 string, sofChar int, r *rand.Rand) []string {
	var out []string
	cuts := []int{0, 1, 2, 3, 4, 5, 8, 31, 32, 33, 1023, 1024, 1025, 4092, 4093, 4095, 4096, 4097, 4100, 4104,
		262140, 262141, 262143, 262144, 262145, 262148}
	for d := -8; d <= 40; d += 4 {
		cuts = append(cuts, sofChar+d, sofChar+d+1)
	}
	for k := 0; k < 12; k++ {
		cuts = append(cuts, r.Intn(len(b64)+1))
	}
	for _, n := range cuts {
		if n >= 0 && n <= len(b64) {
			out = append(out, b64[:n])
		}
	}
	at := []int{0, 3, 4, 31, 32, 100, 1023, 1024, 4092, 4095, 4096, 4097, 5000, 100000, 262140, 262143, 262144, 262145, 300000,
		sofChar - 4, sofChar, sofChar + 3, sofChar + 20, sofChar + 2000}
	for _, i := range at {
		if i < 0 || i > len(b64) {
			continue
		}
		for _, s := range []string{"=", "==", "!", " ", `\/`, `\\`, `\n`, "-", "_", "\x00", "\xff", `"`} {
			out = append(out, b64[:i]+s+b64[i:])
			if i < len(b64) && len(s) == 1 {
				out = append(out, b64[:i]+s+b64[i+1:])
			}
		}
	}
	esc := strings.ReplaceAll(b64, "/", `\/`)
	out = append(out, esc, b64+"=", b64+"==", b64+"AAAA", b64+"!")
	for _, i := range []int{4000, 4096, sofChar, 262144} {
		if i <= len(b64) {
			out = append(out, b64[:i]+strings.ReplaceAll(b64[i:], "/", `\/`), strings.ReplaceAll(b64[:i], "/", `\/`)+b64[i:])
		}
	}
	return out
}

func TestSideJPEGMutations(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(4))
	c := newSideCheck(t)
	kinds := jpegKinds(t)
	for _, name := range []string{"ycc", "gray/jfif", "tall/sof2", "ycc/sof3"} {
		j := kinds[name]
		s := sofAt(j)
		for _, target := range []int{0, 3060, 3072, 30000, 196600} {
			if name == "ycc/sof3" && target != 30000 {
				continue
			}
			pad := target - s
			if target == 0 {
				pad = 0
			}
			raw := afterSOI(j, padSegs(r, pad))
			b64 := base64.StdEncoding.EncodeToString(raw)
			for _, v := range jpegMutations(b64, sofAt(raw)*4/3, r) {
				c.one(v, false)
				if r.Intn(8) == 0 {
					c.one("data:image/jpeg;base64,"+v, true)
				}
			}
		}
	}
	c.report()
}

func TestSideJPEGTiny(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(5))
	c := newSideCheck(t)
	for _, s := range []string{"", "/", "/9", "/9j", "/9j/", "/9j/4", "/9j/4A", "/9j/4AA", "/9j/4AAQ", "/9g=", "/9j=", "/9j/=", "/9j/4A==", "/9j\\/4AAQ"} {
		c.all(s)
	}
	for i := 0; i < 4000; i++ {
		raw := make([]byte, 2+r.Intn(48))
		r.Read(raw)
		raw[0], raw[1] = 0xFF, 0xD8
		if r.Intn(2) == 0 && len(raw) > 4 {
			raw[2] = 0xFF
			raw[3] = []byte{0xC0, 0xC2, 0xE0, 0xE1, 0xDA, 0xD9, 0xFF, 0x00, 0xEE, 0xC4}[r.Intn(10)]
		}
		b64 := base64.StdEncoding.EncodeToString(raw)
		if r.Intn(3) == 0 {
			b64 = b64[:r.Intn(len(b64)+1)]
		}
		c.all(b64)
	}
	c.report()
}

// b64PlainRef is b64Plain as it was: a table lookup per byte.
func b64PlainRef(s []byte) bool {
	for len(s) >= 8 {
		if !b64Std[s[0]] || !b64Std[s[1]] || !b64Std[s[2]] || !b64Std[s[3]] ||
			!b64Std[s[4]] || !b64Std[s[5]] || !b64Std[s[6]] || !b64Std[s[7]] {
			return false
		}
		s = s[8:]
	}
	for _, c := range s {
		if !b64Std[c] {
			return false
		}
	}
	return true
}

func TestB64PlainMatchesTable(t *testing.T) {
	t.Parallel()
	for n := 0; n <= 40; n++ {
		for p := 0; p < n; p++ {
			s := bytes.Repeat([]byte("Az09+/"), 7)[:n]
			for c := 0; c < 256; c++ {
				s[p] = byte(c)
				if b64Plain(s) != b64PlainRef(s) {
					t.Fatalf("len %d, byte %#x at %d: %v", n, c, p, b64Plain(s))
				}
			}
		}
	}
	r := rand.New(rand.NewSource(8))
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	for i := 0; i < 20000; i++ {
		s := make([]byte, r.Intn(100))
		for j := range s {
			s[j] = alpha[r.Intn(64)]
		}
		for k := r.Intn(3); k > 0 && len(s) > 0; k-- {
			s[r.Intn(len(s))] = byte(r.Intn(256))
		}
		if b64Plain(s) != b64PlainRef(s) {
			t.Fatalf("%q: %v", s, b64Plain(s))
		}
	}
}

// b64Reader gives what base64 decoding gives, however it is read and peeked.
func TestB64Reader(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(6))
	for i := 0; i < 300; i++ {
		raw := make([]byte, r.Intn(5000)/3*3)
		r.Read(raw)
		d := &b64Reader{src: []byte(base64.StdEncoding.EncodeToString(raw))}
		var got []byte
		for {
			if r.Intn(3) == 0 {
				n := r.Intn(20)
				p, err := d.Peek(n)
				rest := raw[len(got):]
				if want := rest[:min(n, len(rest))]; !bytes.Equal(p, want) || (err == nil) != (n <= len(rest)) {
					t.Fatalf("Peek(%d) at %d: %x, %v; want %x", n, len(got), p, err, want)
				}
			}
			p := make([]byte, 1+r.Intn(2000))
			n, err := d.Read(p)
			got = append(got, p[:n]...)
			if err == io.EOF {
				break
			}
			if err != nil || n == 0 {
				t.Fatalf("Read: %d, %v", n, err)
			}
		}
		if !bytes.Equal(got, raw) || d.bad {
			t.Fatalf("read %d bytes of %d, bad=%v", len(got), len(raw), d.bad)
		}
	}
	// a character outside the alphabet ends the stream, also inside Peek
	d := &b64Reader{src: []byte(strings.Repeat("A", 2048) + "A=AA")}
	if n, err := io.Copy(io.Discard, d); n != 1536 || err != errB64NotPlain || !d.bad {
		t.Fatalf("copied %d, %v, bad=%v", n, err, d.bad)
	}
	if _, err := d.Peek(1); err == nil {
		t.Fatal("Peek after a bad chunk")
	}
	if _, err := (&b64Reader{src: []byte("AAAA")}).Peek(767); err == nil {
		t.Fatal("Peek beyond the buffer")
	}
}

// photoWithExif: a realistic phone photo for side: a noisy picture of about
// 300 KB, photoSide wide, behind a 30 KB EXIF block, so the frame header is
// near byte 30,000.
func photoWithExif(tb testing.TB) []byte {
	tb.Helper()
	raw, err := base64.StdEncoding.DecodeString(photoJPEG(tb, photoSide, photoSide*3/4))
	if err != nil {
		tb.Fatal(err)
	}
	return afterSOI(raw, padSegs(rand.New(rand.NewSource(7)), 30<<10))
}

const photoSide = 960

// bytesPerRun: heap bytes f allocates per call.
func bytesPerRun(runs int, f func()) uint64 {
	f()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	for i := 0; i < runs; i++ {
		f()
	}
	runtime.ReadMemStats(&b)
	return (b.TotalAlloc - a.TotalAlloc) / uint64(runs)
}

// A plain JPEG that needs the 256 KiB window is read without decoding it:
// the decoders' state, not the window, is what side allocates.
func TestSideJPEGAllocBound(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under -race")
	}
	raw := photoWithExif(t)
	b64 := base64.StdEncoding.EncodeToString(raw)
	if len(b64) < 256<<10 || sofAt(raw)*4/3 < 4<<10 {
		t.Fatalf("payload %d, SOF at %d: not a 256 KiB case", len(b64), sofAt(raw))
	}
	body := []byte(`"` + b64 + `"`)
	ref := imgRef{data: span{0, len(body)}}
	if n, ok := ref.sideJPEG(body); !ok || n != photoSide || sideRef(ref, body) != photoSide {
		t.Fatalf("sideJPEG %d %v, reference %d", n, ok, sideRef(ref, body))
	}
	const bound = 24 << 10
	got := bytesPerRun(50, func() { _ = ref.side(body) })
	old := bytesPerRun(20, func() { _ = sideRef(ref, body) })
	t.Logf("side allocates %d bytes, the old side %d", got, old)
	if got > bound {
		t.Fatalf("side allocates %d bytes, over %d", got, bound)
	}
	if old <= bound {
		t.Fatalf("the old side allocates %d bytes: the bound %d would not catch it", old, bound)
	}
}

// FuzzSideJPEG: JPEG headers from the fuzzer, moved through the windows by
// an EXIF block, and a string inserted anywhere.
func FuzzSideJPEG(f *testing.F) {
	gray := encJPEG(f, image.NewGray(image.Rect(0, 0, 8, 9001)))
	pal := image.NewPaletted(image.Rect(0, 0, 40, 30), color.Palette{color.Black, color.White})
	first := func(b []byte, n int) []byte { return b[:min(len(b), n)] }
	f.Add(first(gray, 400), uint32(0), -1, "")
	f.Add(first(afterSOI(gray, app0JFIF), 300), uint32(30000), 4096, `\/`)
	f.Add(first(afterSOI(gray, app14Adobe), 300), uint32(3060), 5000, "=")
	f.Add(first(encJPEG(f, pal), 200), uint32(196600), 262144, "!")
	crafted := jpegCrafted()
	for _, name := range slices.Sorted(maps.Keys(crafted)) {
		f.Add(crafted[name], uint32(0), -1, "")
	}
	f.Fuzz(func(t *testing.T, hdr []byte, pad uint32, at int, ins string) {
		if len(hdr) < 2 {
			return
		}
		pad %= 300000
		if pad < 4 {
			pad = 0
		}
		hdr = append([]byte{0xFF, 0xD8}, hdr[2:]...)
		raw := afterSOI(hdr, padSegs(rand.New(rand.NewSource(int64(pad))), int(pad)))
		s := base64.StdEncoding.EncodeToString(raw)
		if at >= 0 && at <= len(s) {
			s = s[:at] + ins + s[at:]
		}
		for _, url := range []bool{false, true} {
			p := s
			if url {
				p = "data:image/jpeg;base64," + s
			}
			body := []byte(`"` + p + `"`)
			ref := imgRef{data: span{0, len(body)}, url: url}
			if got, want := ref.side(body), sideRef(ref, body); got != want {
				t.Fatalf("side %d, reference %d", got, want)
			}
		}
	})
}
