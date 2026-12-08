package main

// Inline SVG images. Copilot takes images as OpenAI-style image_url parts,
// and such upstreams accept raster formats only: an image/svg+xml data URL
// is rejected with a 400 that does not name the image. So an SVG never goes
// upstream as an image:
//
//   - text (always): a small SVG with no embedded raster and not mostly path
//     data is sent as its source, "[image/svg+xml]" and the markup. Models
//     read simple SVG (icons, diagrams, charts) well as text.
//   - render (COMET_SVG_RENDER, default off): any other SVG is rendered to a
//     PNG by ffmpeg's librsvg decoder (COMET_FFMPEG, built with librsvg), on
//     white, long side svgSide. The process runs under a memory limit
//     (ulimit -v), since a small SVG can make librsvg use gigabytes (filter
//     chains, huge embedded images), and with both output sides fixed, since
//     given one side librsvg computes the other from the declared aspect
//     (a 10x1000 SVG became 1024x102400). ffmpeg reads the SVG from memory
//     with no base path, so external references (file://, relative paths,
//     http, <use> of other files, CSS @import, XInclude, external DTDs) are
//     not loaded; data: URLs are.
//   - otherwise the part is handled like other unsupported content: a note
//     with COMET_STRIP_PARTS, else a 400.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	svgMime         = "image/svg+xml"
	svgTextMax      = 32 << 10 // larger SVGs are not sent as text
	svgPathCheckMin = 4 << 10  // path-heavy check applies above this size
	svgMaxInput     = 4 << 20
	svgSide         = 1024 // long side of a rendered SVG
	svgMinSide      = 16
	svgRenderTime   = 10 * time.Second
	svgReqBudget    = 15 * time.Second // all renders of one request, waits included
	svgMemLimitKB   = 1200000          // ulimit -v for the ffmpeg process
	svgOutMax       = 16 << 20
)

var (
	svgSem       = make(chan struct{}, 2) // renders at once
	svgLogAt     atomic.Int64             // last failure logged (unix seconds)
	svgPathAttrs = regexp.MustCompile(`(?:\sd|\spoints)\s*=\s*(?:"[^"]*"|'[^']*')`)
)

// svgText returns the SVG as a JSON-quoted text part, or false when it is
// not worth reading as text: not UTF-8, too large, carrying raster images,
// or mostly path coordinates.
// bodyscan: bounded: one decoded SVG of at most svgTextMax bytes
func svgText(dec []byte) ([]byte, bool) {
	if len(dec) > svgTextMax || !utf8.Valid(dec) || !bytes.Contains(dec, []byte("<svg")) {
		return nil, false
	}
	low := bytes.ToLower(dec)
	for _, m := range []string{"data:image/", "base64,", "<image", "<feimage", ":image"} {
		if bytes.Contains(low, []byte(m)) {
			return nil, false
		}
	}
	if len(dec) > svgPathCheckMin {
		n := 0
		for _, m := range svgPathAttrs.FindAll(dec, -1) {
			n += len(m)
		}
		if n*2 > len(dec) {
			return nil, false
		}
	}
	return appendQuoted(nil, append([]byte("["+svgMime+"]\n"), dec...)), true
}

// isSVG reports whether the document's root element is <svg>.
// isSVGMime: image/svg+xml in any case, with or without parameters
// ("image/svg+xml; charset=utf-8"), and the non-standard image/svg.
func isSVGMime(mt string) bool {
	mt = strings.ToLower(strings.TrimSpace(mt))
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	return mt == svgMime || mt == "image/svg"
}

func isSVG(data []byte) bool {
	_, _, ok := svgRoot(data)
	return ok
}

// svgRoot reads the root element; w and h are its aspect from viewBox, else
// from width and height in absolute units (0 when unknown).
func svgRoot(data []byte) (w, h float64, ok bool) {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	for i := 0; i < 64; i++ { // prolog: declaration, comments, doctype
		tok, err := d.RawToken()
		if err != nil {
			return 0, 0, false
		}
		se, isStart := tok.(xml.StartElement)
		if !isStart {
			continue
		}
		if !strings.EqualFold(se.Name.Local, "svg") {
			return 0, 0, false
		}
		var vb, ws, hs string
		for _, a := range se.Attr {
			switch strings.ToLower(a.Name.Local) {
			case "viewbox":
				vb = a.Value
			case "width":
				ws = a.Value
			case "height":
				hs = a.Value
			}
		}
		if f := strings.FieldsFunc(vb, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }); len(f) == 4 {
			vw, err1 := strconv.ParseFloat(f[2], 64)
			vh, err2 := strconv.ParseFloat(f[3], 64)
			if err1 == nil && err2 == nil && vw > 0 && vh > 0 && !math.IsInf(vw, 0) && !math.IsInf(vh, 0) {
				return vw, vh, true
			}
		}
		if pw, hw := svgLength(ws), svgLength(hs); pw > 0 && hw > 0 {
			return pw, hw, true
		}
		return 0, 0, true
	}
	return 0, 0, false
}

// svgLength converts an absolute SVG length to px; 0 for relative units
// (%, em, ex) and anything unparsable.
func svgLength(s string) float64 {
	s = strings.ToLower(strings.TrimSpace(s))
	mul := 1.0
	for _, u := range []struct {
		unit string
		px   float64
	}{{"px", 1}, {"pt", 4.0 / 3}, {"pc", 16}, {"mm", 96 / 25.4}, {"cm", 96 / 2.54}, {"in", 96}} {
		if strings.HasSuffix(s, u.unit) {
			s, mul = strings.TrimSpace(s[:len(s)-len(u.unit)]), u.px
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 || math.IsInf(v, 0) {
		return 0
	}
	return v * mul
}

// svgRenderSize: long side svgSide, the other from the aspect (at least
// svgMinSide); a square when the aspect is unknown.
func svgRenderSize(w, h float64) (int, int) {
	if w <= 0 || h <= 0 {
		return svgSide, svgSide
	}
	if w >= h {
		return svgSide, max(svgMinSide, int(math.Round(svgSide*h/w)))
	}
	return max(svgMinSide, int(math.Round(svgSide*w/h))), svgSide
}

// svgParts renders an SVG for the media pass (COMET_SVG_RENDER). nil leaves
// the part to the translator: text when svgText takes it, else unsupported.
func (s *server) svgParts(ctx context.Context, dec []byte) []cpart {
	if _, ok := svgText(dec); ok {
		return nil
	}
	raw, err := s.renderSVG(ctx, dec)
	if err != nil {
		s.stats.svgFailed.Add(1)
		now := time.Now().Unix()
		if last := svgLogAt.Load(); now-last >= 300 && svgLogAt.CompareAndSwap(last, now) {
			logEvent("svg render failed", "bytes", strconv.Itoa(len(dec)), "err", err.Error())
		}
		return nil
	}
	s.stats.svgRendered.Add(1)
	return []cpart{{img: true, mime: "image/png", data: []byte(base64.StdEncoding.EncodeToString(raw))}}
}

// capWriter keeps at most max bytes and fails past that.
type capWriter struct {
	b   bytes.Buffer
	max int
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > c.max {
		return 0, errors.New("output too large")
	}
	return c.b.Write(p)
}

// renderSVG rasterises an SVG to PNG with ffmpeg's librsvg decoder.
func (s *server) renderSVG(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) > svgMaxInput {
		return nil, fmt.Errorf("svg larger than %d bytes", svgMaxInput)
	}
	vw, vh, ok := svgRoot(data)
	if !ok {
		return nil, errors.New("not an svg document")
	}
	w, h := svgRenderSize(vw, vh)
	select {
	case svgSem <- struct{}{}:
		defer func() { <-svgSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// a file: with -nostdin ffmpeg does not read a pipe
	f, err := os.CreateTemp("", "comet-svg-*.svg")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, svgRenderTime)
	defer cancel()
	// address space capped; exec keeps ffmpeg the process that the context
	// kills. One thread each (the output-side -threads matters most): ffmpeg's
	// per-core threads reserve address space, and on a many-core host even a
	// trivial render would exceed the cap.
	// ulimit -c 0 avoids core files, but a piped core_pattern handler (apport)
	// may still write a crash report when librsvg aborts at the cap.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `ulimit -c 0; ulimit -v `+strconv.Itoa(svgMemLimitKB)+` && exec "$@"`, "sh",
		s.cfg.FFmpeg, "-nostdin", "-v", "error", "-filter_threads", "1",
		"-threads", "1", "-c:v", "librsvg", "-width", strconv.Itoa(w), "-height", strconv.Itoa(h), "-keep_ar", "0",
		"-f", "svg_pipe", "-protocol_whitelist", "file", "-i", f.Name(),
		// SVGs are mostly dark lines on transparent: composite on white
		"-vf", "split[a][b];[b]drawbox=c=white:t=fill[bg];[bg][a]overlay=format=auto,format=rgb24",
		"-threads", "1", "-frames:v", "1", "-c:v", "png", "-f", "image2pipe", "pipe:1")
	out := &capWriter{max: svgOutMax}
	var stderr bytes.Buffer
	// librsvg runs filters on a rayon pool sized to the core count, which
	// -threads does not reach, each thread with its own malloc arena: without
	// this, filtered SVGs exceed the cap on hosts with ~32+ cores.
	cmd.Env = append(os.Environ(), "RAYON_NUM_THREADS=1", "MALLOC_ARENA_MAX=2")
	cmd.Stdout, cmd.Stderr = out, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ffmpeg: %w", ctx.Err())
		}
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, clip(bytes.TrimSpace(stderr.Bytes()), 200))
	}
	raw := out.b.Bytes()
	cfg, err := png.DecodeConfig(io.LimitReader(bytes.NewReader(raw), 1<<10))
	if err != nil {
		return nil, fmt.Errorf("ffmpeg output: %v", err)
	}
	if cfg.Width != w || cfg.Height != h {
		return nil, fmt.Errorf("ffmpeg output is %dx%d, want %dx%d", cfg.Width, cfg.Height, w, h)
	}
	return raw, nil
}
