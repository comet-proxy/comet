package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func benchBody(size int) []byte {
	img := strings.Repeat("QUJD", size/4)
	return []byte(`{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"system","content":"you are helpful"},` +
		`{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + img + `"}}]},` +
		`{"role":"assistant","content":"ok"},{"role":"user","content":"thanks"}]}`)
}

func BenchmarkScanRequest(b *testing.B) {
	for _, sz := range []struct {
		name string
		n    int
	}{{"1KB", 1 << 10}, {"100KB", 100 << 10}, {"5MB", 5 << 20}} {
		body := benchBody(sz.n)
		b.Run(sz.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ri := reqInfo{ep: epChat}
				if err := scanRequest(body, &ri, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkApplyEdits(b *testing.B) {
	body := benchBody(100 << 10)
	var m [1]member
	scanTop(body, m[:], "model")
	dst := make([]byte, 0, len(body)+64)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		edits := []edit{{span: m[0].value, rep: []byte(`"claude-sonnet-4.5"`)}}
		dst = applyEdits(body, edits, dst)
	}
}

func BenchmarkNormalizeClaudeID(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		normalizeClaudeID("gpt-5-mini")
	}
}

func BenchmarkPick(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		p := newPool()
		var lines []tokenLine
		for i := 0; i < n; i++ {
			lines = append(lines, tokenLine{token: "gho_" + itoa(i)})
		}
		p.setTokens(lines)
		b.Run(itoa(n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				p.pick(uint64(i)+1, "m", 3)
			}
		})
	}
}

func BenchmarkAuth(b *testing.B) {
	s := &server{}
	s.setKeys([]string{"sk-1", "sk-2", "sk-3"})
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer sk-3")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if !s.authorized(r) {
			b.Fatal("auth")
		}
	}
}

func BenchmarkProxyEndToEnd(b *testing.B) {
	h := newHarnessB(b)
	body := `{"model":"chat-m","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	b.ReportAllocs()
	b.SetParallelism(16)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest("POST", h.srv.URL+"/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer sk-test")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	})
}

// newHarnessB is a minimal harness for benchmarks (no log capture).
func newHarnessB(b *testing.B) *harness {
	f := &fake{script: map[string][]reply{}, rejected: map[string]bool{}, models: testModels}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	b.Cleanup(f.srv.Close)
	cfg, _ := loadConfig(nil)
	cfg.APIBase, cfg.GitHubAPI = f.srv.URL, f.srv.URL
	cfg.APIKeys = []string{"sk-test"}
	cfg.Log = "off"
	logMode.Store("off")
	b.Cleanup(func() { logMode.Store("access") })
	p := newPool()
	p.setTokens([]tokenLine{{token: "gho_a"}, {token: "gho_b"}})
	s := newServer(cfg, p)
	srv := httptest.NewServer(s)
	b.Cleanup(srv.Close)
	return &harness{f: f, s: s, srv: srv}
}

func geminiBenchBody(size int) []byte {
	img := strings.Repeat("QUJD", size/4)
	return []byte(`{"systemInstruction":{"parts":[{"text":"you are helpful"}]},"contents":[` +
		`{"role":"user","parts":[{"text":"describe"},{"inlineData":{"mimeType":"image/png","data":"` + img + `"}}]},` +
		`{"role":"model","parts":[{"text":"ok"}]},{"role":"user","parts":[{"text":"thanks"}]}],"generationConfig":{"temperature":0.3}}`)
}

func BenchmarkGeminiTranslate(b *testing.B) {
	for _, sz := range []struct {
		name string
		n    int
	}{{"1KB", 1 << 10}, {"100KB", 100 << 10}, {"5MB", 5 << 20}} {
		body := geminiBenchBody(sz.n)
		dst := make([]byte, 0, len(body)+len(body)/8+4096)
		b.Run(sz.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, _, err := translateGemini(body, dst[:0], gemOpts{upModel: "gemini-x", clientModel: "g"}); err != nil {
					b.Fatal(err.msg)
				}
			}
		})
	}
}

func BenchmarkGeminiStreamText(b *testing.B) {
	ev := []byte("data: {\"id\":\"c\",\"model\":\"gemini-x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + strings.Repeat("x", 120) + "\"}}]}\n\n")
	f := newGemStream(&gemReq{}, false, "m", "r")
	f.feed(ev)
	b.SetBytes(int64(len(ev)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		f.feed(ev)
	}
}

func BenchmarkAttachmentGate5MB(b *testing.B) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("lorem ipsum ", 5<<20/12) + `"}]}`)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if mayHaveAttachments(body) {
			b.Fatal("false positive")
		}
	}
}

func BenchmarkFitImagesMessages50(b *testing.B) {
	s := &server{cfg: &Config{ImageShrink: true, ImageTrim: true, ImageClean: true, ImageMaxSide: 2048}, stats: newStats()}
	var parts []string
	img := base64.StdEncoding.EncodeToString(benchPNG(1280, 800))
	for i := 0; i < 50; i++ {
		parts = append(parts, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+img+`"}}`)
	}
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if s.fitImages(context.Background(), epMessages, body) != nil {
			b.Fatal("changed")
		}
	}
}

func benchPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
