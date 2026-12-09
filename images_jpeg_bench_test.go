package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/jpeg"
	"strings"
	"testing"
)

// BenchmarkFitImagesMessagesJPEG30: the check of a messages request with 30
// phone photos (about 300 KB each, a 30 KB EXIF block before the frame
// header): fitImagesIf reads each one's size for Claude's side limit and
// changes nothing. Compare BenchmarkFitImagesMessages50 (PNG).
func BenchmarkFitImagesMessagesJPEG30(b *testing.B) {
	s := &server{cfg: &Config{ImageShrink: true, ImageTrim: true, ImageClean: true, ImageMaxSide: 2048}, stats: newStats()}
	img := base64.StdEncoding.EncodeToString(photoWithExif(b))
	var parts []string
	for i := 0; i < 30; i++ {
		parts = append(parts, `{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"`+img+`"}}`)
	}
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`)
	if int64(len(body)) > 16<<20 {
		b.Fatalf("body %d bytes: over COMET_MAX_BODY", len(body))
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s.fitImagesIf(context.Background(), epMessages, body, true) != nil {
			b.Fatal("changed")
		}
	}
}

// BenchmarkB64Plain: the check of the rest of a 256 KiB window, eight bytes
// at a time and (b64PlainRef) with a table lookup per byte.
func BenchmarkB64Plain(b *testing.B) {
	s := []byte(base64.StdEncoding.EncodeToString(photoWithExif(b))[:256<<10])
	for _, c := range []struct {
		name string
		f    func([]byte) bool
	}{{"words", b64Plain}, {"bytes", b64PlainRef}} {
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			for i := 0; i < b.N; i++ {
				if !c.f(s) {
					b.Fatal("not plain")
				}
			}
		})
	}
}

// BenchmarkJPEGDecodeConfig: what reading a JPEG's size allocates by itself.
// Through a bytes.Reader image.DecodeConfig adds a bufio.Reader to
// image/jpeg's decoder; b64Reader has Peek, so it adds nothing.
func BenchmarkJPEGDecodeConfig(b *testing.B) {
	raw := encJPEG(b, image.NewGray(image.Rect(0, 0, 640, 480)))
	b64 := []byte(base64.StdEncoding.EncodeToString(raw))
	for _, c := range []struct {
		name string
		f    func() (image.Config, error)
	}{
		{"image/bytes.Reader", func() (image.Config, error) {
			cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
			return cfg, err
		}},
		{"jpeg/bytes.Reader", func() (image.Config, error) { return jpeg.DecodeConfig(bytes.NewReader(raw)) }},
		{"image/b64Reader", func() (image.Config, error) {
			cfg, _, err := image.DecodeConfig(&b64Reader{src: b64})
			return cfg, err
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if cfg, err := c.f(); err != nil || cfg.Width != 640 {
					b.Fatal(cfg, err)
				}
			}
		})
	}
}

// BenchmarkSideJPEGExif: side of one such photo, and sideRef (side before
// sideHeader and sideJPEG) on it.
func BenchmarkSideJPEGExif(b *testing.B) {
	body := []byte(`"` + base64.StdEncoding.EncodeToString(photoWithExif(b)) + `"`)
	ref := imgRef{data: span{0, len(body)}}
	for _, c := range []struct {
		name string
		f    func() int
	}{
		{"side", func() int { return ref.side(body) }},
		{"reference", func() int { return sideRef(ref, body) }},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if c.f() != photoSide {
					b.Fatal("wrong side")
				}
			}
		})
	}
}
