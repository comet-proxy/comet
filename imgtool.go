package main

// Image shrinking through libjpeg-turbo's djpeg / cjpeg (optional; Debian and
// Ubuntu: libjpeg-turbo-progs, Homebrew: jpeg-turbo). Go's image/jpeg has no
// SIMD: decoding plus encoding a 1920×1080 photo takes ~130 ms of CPU, a
// 4000×3000 one ~470 ms; the tools take a third to a half of that, and djpeg
// decodes straight to M/8 of the size in the DCT domain.
//
// They run as child processes, not through cgo: a C decoder fed untrusted
// bytes that crashes takes down only the child (the same reason svg.go runs
// ffmpeg), and the build stays CGO_ENABLED=0.
//
//   - JPEG that keeps its size: djpeg | cjpeg, the pixels never enter Go.
//   - JPEG to downscale: djpeg -scale M/8 to just above the target, a box
//     filter in Go to the exact target size, cjpeg.
//   - Other formats: Go decodes and flattens on white, cjpeg encodes.
//
// When the tools are missing or fail on an image, the pure-Go path in
// images.go takes over.

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var imgToolTimeout = 20 * time.Second // shortened in tests

const (
	imgToolMemKB   = 1_000_000 // ulimit -v where supported: a 50 MP progressive JPEG needs ~300 MB of coefficients
	imgToolCPUSecs = 30        // ulimit -t, a backstop behind the timeout
)

// errImgToolTransient marks a failure that says nothing about the image
// (killed by a signal, could not start). The pure-Go result that
// replaces it has different bytes, so it is not cached: an instance must not
// keep answering with bytes the others do not produce.
var errImgToolTransient = errors.New("transient image tool failure")

// errImgRefused: the image is not to be shrunk (over the scan limit), not
// even by the Go decoder.
var errImgRefused = errors.New("image refused")

type imgTools struct {
	djpeg, cjpeg string
}

var (
	imgToolsCur      atomic.Pointer[imgTools] // nil: pure Go
	imgToolOK        atomic.Uint64
	imgToolFallbacks atomic.Uint64
	imgToolLastLog   atomic.Int64
)

// initImgTools looks the tools up and checks they work on this system (a
// shell without some ulimit, a broken install); anything off means pure Go.
func initImgTools(djpeg, cjpeg string) {
	imgToolsCur.Store(nil)
	if !imgToolsSupported || djpeg == "off" || cjpeg == "off" || djpeg == "" || cjpeg == "" {
		return
	}
	dp, err1 := exec.LookPath(djpeg)
	cp, err2 := exec.LookPath(cjpeg)
	if err := errors.Join(err1, err2); err != nil {
		return // not installed: the default, nothing to report
	}
	t := &imgTools{djpeg: dp, cjpeg: cp}
	if err := t.selfTest(); err != nil {
		logEvent("image tools disabled", "djpeg", dp, "cjpeg", cp, "err", err.Error())
		return
	}
	imgToolsCur.Store(t)
	logEvent("image tools", "djpeg", dp, "cjpeg", cp)
}

func (t *imgTools) selfTest() error {
	src := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for i := range src.Pix {
		src.Pix[i] = uint8(i * 7)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: 95}); err != nil {
		return err
	}
	if _, err := t.shrinkJPEG(buf.Bytes(), 64, 48, 64, 48, 80); err != nil {
		return err
	}
	_, err := t.shrinkJPEG(buf.Bytes(), 64, 48, 32, 24, 80)
	return err
}

func imgToolLogErr(what string, err error, stderr []byte) {
	if now, last := time.Now().Unix(), imgToolLastLog.Load(); now-last >= 300 && imgToolLastLog.CompareAndSwap(last, now) {
		logEvent("image tool failed, using Go (repeats suppressed for 5m)", "tool", what, "err", err.Error(), "stderr", string(clip(bytes.TrimSpace(stderr), 200)))
	}
}

// shrinkJPEG scales the JPEG raw (w×h) to nw×nh and encodes it again. No
// -optimize: it doubles the encoding CPU to save ~8% of the bytes (Go's
// encoder does not optimize Huffman tables either). A djpeg warning (exit 2,
// on truncated or corrupt data, after writing a whole PPM anyway) fails it
// too: as with the Go decoder, the original stays.
func (t *imgTools) shrinkJPEG(raw []byte, w, h, nw, nh, quality int) ([]byte, error) {
	q := strconv.Itoa(quality)
	dj := []string{t.djpeg, "-rgb", "-pnm", "-maxscans", strconv.Itoa(maxJPEGScans)}
	if nw == w && nh == h {
		// same size: the tools are piped to each other, the pixels never enter Go
		jpg, err := t.runTools(raw, len(raw), nw*nh*3+1<<20, dj, []string{t.cjpeg, "-quality", q})
		if err != nil {
			return nil, err
		}
		return checkJPEG(jpg, nw, nh)
	}
	m := djpegScale(max(w, h), max(nw, nh))
	if m < 8 {
		dj = append(dj, "-scale", strconv.Itoa(m)+"/8")
	}
	sw, sh := (w*m+7)/8, (h*m+7)/8
	ppm, err := t.runTools(raw, sw*sh*3+64, sw*sh*3+64, dj)
	if err != nil {
		return nil, err
	}
	rgb, gw, gh, ok := parsePPM(ppm)
	if !ok || gw < nw || gh < nh {
		err := fmt.Errorf("unexpected djpeg output %dx%d for %dx%d", gw, gh, nw, nh)
		imgToolLogErr("djpeg", err, nil)
		return nil, err
	}
	if gw != nw || gh != nh {
		rgb = boxResizeRGB(rgb, gw, gh, nw, nh)
	}
	return t.encodeRGB(rgb, nw, nh, quality)
}

// encodeRGB encodes packed RGB with cjpeg.
func (t *imgTools) encodeRGB(rgb []byte, w, h, quality int) ([]byte, error) {
	jpg, err := t.runTools(ppmBytes(rgb, w, h), len(rgb)/8, w*h*3+1<<20, []string{t.cjpeg, "-quality", strconv.Itoa(quality)})
	if err != nil {
		return nil, err
	}
	return checkJPEG(jpg, w, h)
}

func checkJPEG(jpg []byte, w, h int) ([]byte, error) {
	cfg, f, err := image.DecodeConfig(bytes.NewReader(jpg))
	if err != nil || f != "jpeg" || cfg.Width != w || cfg.Height != h {
		err := fmt.Errorf("bad cjpeg output (%v, %s %dx%d, want %dx%d)", err, f, cfg.Width, cfg.Height, w, h)
		imgToolLogErr("cjpeg", err, nil)
		return nil, err
	}
	return jpg, nil
}

// djpegScale is the smallest M (1..8) whose djpeg -scale M/8 output long side
// (rounded up) is at least target.
func djpegScale(long, target int) int {
	for m := 1; m < 8; m++ {
		if (long*m+7)/8 >= target {
			return m
		}
	}
	return 8
}

// parsePPM reads the binary PPM (P6, maxval 255) djpeg writes.
func parsePPM(b []byte) (rgb []byte, w, h int, ok bool) {
	r := bytes.NewReader(b) // an io.RuneScanner: Fscan does not read ahead
	var magic string
	var maxv int
	if _, err := fmt.Fscan(r, &magic, &w, &h, &maxv); err != nil || magic != "P6" || maxv != 255 || w <= 0 || h <= 0 {
		return nil, 0, 0, false
	}
	if c, err := r.ReadByte(); err != nil || !strings.ContainsRune(" \t\r\n", rune(c)) {
		return nil, 0, 0, false
	}
	off := len(b) - r.Len()
	if len(b)-off != w*h*3 {
		return nil, 0, 0, false
	}
	return b[off:], w, h, true
}

func ppmBytes(rgb []byte, w, h int) []byte {
	hdr := fmt.Sprintf("P6\n%d %d\n255\n", w, h)
	return append(append(make([]byte, 0, len(hdr)+len(rgb)), hdr...), rgb...)
}

func rgbaToRGB(m *image.RGBA) []byte {
	b := m.Bounds()
	w, h := b.Dx(), b.Dy()
	out := make([]byte, 0, w*h*3)
	for y := 0; y < h; y++ {
		row := m.Pix[y*m.Stride : y*m.Stride+w*4]
		for i := 0; i < len(row); i += 4 {
			out = append(out, row[i], row[i+1], row[i+2])
		}
	}
	return out
}

// boxResizeRGB averages packed RGB down to nw×nh (downscaling only). Column
// ranges are computed once; each target row sums its source rows into
// per-column accumulators.
func boxResizeRGB(src []byte, w, h, nw, nh int) []byte {
	dst := make([]byte, nw*nh*3)
	xs := make([]int, nw+1)
	for x := 0; x <= nw; x++ {
		xs[x] = x * w / nw
	}
	for x := 0; x < nw; x++ {
		if xs[x+1] <= xs[x] {
			xs[x+1] = min(xs[x]+1, w)
		}
	}
	acc := make([]uint32, nw*3)
	for y := 0; y < nh; y++ {
		y0, y1 := y*h/nh, (y+1)*h/nh
		if y1 <= y0 {
			y1 = min(y0+1, h)
		}
		clear(acc)
		for sy := y0; sy < y1; sy++ {
			row := src[sy*w*3 : (sy+1)*w*3]
			for x := 0; x < nw; x++ {
				s0, s1 := xs[x]*3, xs[x+1]*3
				a := acc[x*3 : x*3+3 : x*3+3]
				switch s1 - s0 {
				case 3: // below 2× most columns hold one or two source pixels
					p := row[s0 : s0+3 : s0+3]
					a[0] += uint32(p[0])
					a[1] += uint32(p[1])
					a[2] += uint32(p[2])
				case 6:
					p := row[s0 : s0+6 : s0+6]
					a[0] += uint32(p[0]) + uint32(p[3])
					a[1] += uint32(p[1]) + uint32(p[4])
					a[2] += uint32(p[2]) + uint32(p[5])
				default:
					var r, g, b uint32
					seg := row[s0:s1]
					for i := 0; i+2 < len(seg); i += 3 {
						r += uint32(seg[i])
						g += uint32(seg[i+1])
						b += uint32(seg[i+2])
					}
					a[0] += r
					a[1] += g
					a[2] += b
				}
			}
		}
		drow := dst[y*nw*3 : (y+1)*nw*3]
		rows := uint32(y1 - y0)
		for x := 0; x < nw; x++ {
			n := rows * uint32(xs[x+1]-xs[x])
			a := acc[x*3 : x*3+3 : x*3+3]
			d := drow[x*3 : x*3+3 : x*3+3]
			d[0], d[1], d[2] = uint8((a[0]+n/2)/n), uint8((a[1]+n/2)/n), uint8((a[2]+n/2)/n)
		}
	}
	return dst
}

// --- pure Go ---

// shrinkImageGo decodes raw, scales it to nw×nh and encodes a JPEG.
func shrinkImageGo(raw []byte, nw, nh, quality int) ([]byte, bool) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, false
	}
	var out bytes.Buffer
	// A JPEG source (YCbCr, opaque) is scaled on its Y/Cb/Cr planes and handed
	// to the encoder as is: no round trip through RGBA and back.
	if ys, isYCbCr := src.(*image.YCbCr); isYCbCr {
		dst := ys
		if b := ys.Bounds(); nw != b.Dx() || nh != b.Dy() {
			dst = ycbcrBoxResize(ys, nw, nh)
		}
		if jpeg.Encode(&out, dst, &jpeg.Options{Quality: quality}) != nil {
			return nil, false
		}
		return out.Bytes(), true
	}
	flat := flattenImage(src)
	if b := flat.Bounds(); nw != b.Dx() || nh != b.Dy() {
		flat = boxResize(flat, nw, nh)
	}
	if jpeg.Encode(&out, flat, &jpeg.Options{Quality: quality}) != nil {
		return nil, false
	}
	return out.Bytes(), true
}

// flattenImage draws src on white (JPEG has no alpha), origin at 0,0.
func flattenImage(src image.Image) *image.RGBA {
	b := src.Bounds()
	flat := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(flat, flat.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(flat, flat.Bounds(), src, b.Min, draw.Over)
	return flat
}

// ycbcrBoxResize averages a YCbCr image down to nw×nh as 4:2:0 (what the
// encoder writes anyway). Luma is averaged on the luma plane, chroma on the
// source chroma plane, whatever its subsampling.
func ycbcrBoxResize(src *image.YCbCr, nw, nh int) *image.YCbCr {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewYCbCr(image.Rect(0, 0, nw, nh), image.YCbCrSubsampleRatio420)
	boxPlane(src.Y[src.YOffset(b.Min.X, b.Min.Y):], src.YStride, w, h, dst.Y, dst.YStride, nw, nh)
	c0 := src.COffset(b.Min.X, b.Min.Y)
	cw := src.COffset(b.Max.X-1, b.Min.Y) - c0 + 1
	ch := (src.COffset(b.Min.X, b.Max.Y-1)-c0)/src.CStride + 1
	ncw, nch := (nw+1)/2, (nh+1)/2
	boxPlane(src.Cb[c0:], src.CStride, cw, ch, dst.Cb, dst.CStride, ncw, nch)
	boxPlane(src.Cr[c0:], src.CStride, cw, ch, dst.Cr, dst.CStride, ncw, nch)
	return dst
}

// boxPlane averages a w×h single-channel plane to nw×nh (each target cell
// gets at least one source sample, so a smaller source plane is repeated).
func boxPlane(src []uint8, sstride, w, h int, dst []uint8, dstride, nw, nh int) {
	for y := 0; y < nh; y++ {
		y0, y1 := y*h/nh, (y+1)*h/nh
		if y1 <= y0 {
			y1 = min(y0+1, h)
		}
		for x := 0; x < nw; x++ {
			x0, x1 := x*w/nw, (x+1)*w/nw
			if x1 <= x0 {
				x1 = min(x0+1, w)
			}
			var sum, n uint32
			for sy := y0; sy < y1; sy++ {
				for _, v := range src[sy*sstride+x0 : sy*sstride+x1] {
					sum += uint32(v)
				}
				n += uint32(x1 - x0)
			}
			dst[y*dstride+x] = uint8((sum + n/2) / n)
		}
	}
}

// shrinkImageWith downscales one base64 image to JPEG (long side at most
// side, transparency on white), through t when not nil. With onlySmaller the
// result must be smaller than the input. cacheable is false when the tools
// failed for a reason unrelated to the image and Go stood in.
func shrinkImageWith(t *imgTools, b64 string, side int, onlySmaller bool) (out string, ok, cacheable bool) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", false, true
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > imgMaxPixels {
		return "", false, true
	}
	var jpg []byte
	cacheable = true
	if format == "jpeg" {
		// Scan bombs (hundreds of progressive scans, each a pass over all
		// coefficients) take djpeg and Go's decoder tens of seconds to
		// minutes. Normal progressive JPEGs have about ten.
		if jpegScanCount(raw) > maxJPEGScans {
			return "", false, true
		}
		w, h := cfg.Width, cfg.Height
		nw, nh := fitSide(w, h, side)
		if t != nil {
			var terr error
			if jpg, terr = t.shrinkJPEG(raw, w, h, nw, nh, imgQuality); terr == nil {
				imgToolOK.Add(1)
			} else if errors.Is(terr, errImgRefused) {
				return "", false, true
			} else {
				imgToolFallbacks.Add(1)
				cacheable = !errors.Is(terr, errImgToolTransient)
			}
		}
		if jpg == nil {
			if jpg, ok = shrinkImageGo(raw, nw, nh, imgQuality); !ok {
				return "", false, cacheable
			}
		}
	} else {
		// Other formats are decoded in Go, and sized by what decodes: a GIF's
		// first frame can be smaller than its logical screen (DecodeConfig).
		src, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			return "", false, true
		}
		b := src.Bounds()
		nw, nh := fitSide(b.Dx(), b.Dy(), side)
		flat := flattenImage(src)
		if nw != b.Dx() || nh != b.Dy() {
			flat = boxResize(flat, nw, nh)
		}
		if t != nil {
			var terr error
			if jpg, terr = t.encodeRGB(rgbaToRGB(flat), nw, nh, imgQuality); terr == nil {
				imgToolOK.Add(1)
			} else {
				imgToolFallbacks.Add(1)
				cacheable = !errors.Is(terr, errImgToolTransient)
			}
		}
		if jpg == nil {
			var buf bytes.Buffer
			if jpeg.Encode(&buf, flat, &jpeg.Options{Quality: imgQuality}) != nil {
				return "", false, cacheable
			}
			jpg = buf.Bytes()
		}
	}
	if onlySmaller && len(jpg) >= len(raw) {
		return "", false, cacheable
	}
	return base64.StdEncoding.EncodeToString(jpg), true, cacheable
}

// fitSide scales w×h down to a long side of at most side (never up).
func fitSide(w, h, side int) (int, int) {
	if max(w, h) <= side {
		return w, h
	}
	if w >= h {
		return side, max(1, h*side/w)
	}
	return max(1, w*side/h), side
}

// maxJPEGScans caps a JPEG's scans (SOS segments); above it the image is left
// as is (djpeg -maxscans gets the same value).
const maxJPEGScans = 100

// jpegScanCount counts a JPEG's SOS segments, as leniently as the decoders
// (Go's image/jpeg, libjpeg) read the file, or scans could hide behind bytes
// they skip:
//   - a non-0xFF byte between segments: they move on to the next 0xFF, so does this;
//   - 0xFF 0xFF is fill; 0xFF 0x00, RST and TEM carry no length: two bytes;
//   - a segment length under 2 makes them fail: counted as over the limit;
//   - in entropy-coded data, the next marker that is not FF00, RST or fill.
//
// It stops at EOI, at the end of the data, or once past maxJPEGScans
// (overcounting is harmless: one image fewer is shrunk).
func jpegScanCount(b []byte) int {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 0
	}
	n := 0
	i := 2
	for i+1 < len(b) && n <= maxJPEGScans {
		if b[i] != 0xFF {
			j := bytes.IndexByte(b[i:], 0xFF)
			if j < 0 {
				return n
			}
			i += j
			continue
		}
		m := b[i+1]
		switch {
		case m == 0xFF: // fill
			i++
			continue
		case m == 0xD9: // EOI
			return n
		case m == 0x00 || m == 0x01 || (m >= 0xD0 && m <= 0xD7):
			i += 2
			continue
		}
		if i+4 > len(b) {
			return n
		}
		segLen := int(b[i+2])<<8 | int(b[i+3])
		if segLen < 2 {
			return maxJPEGScans + 1
		}
		i += 2 + segLen
		if m != 0xDA {
			continue
		}
		n++
		for i < len(b) { // entropy-coded data
			j := bytes.IndexByte(b[i:], 0xFF)
			if j < 0 {
				return n
			}
			i += j
			if i+1 >= len(b) {
				return n
			}
			if nx := b[i+1]; nx == 0x00 || (nx >= 0xD0 && nx <= 0xD7) {
				i += 2
				continue
			} else if nx == 0xFF {
				i++
				continue
			}
			break
		}
	}
	return n
}
