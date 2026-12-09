package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// BenchmarkRenameEdit: a Claude Code style /v1/messages request of 5 MB. With
// the dated model name the body needs the model rename; with the short one it
// needs no edit at all. The difference between the two is the cost of the edit.
func BenchmarkRenameEdit(b *testing.B) {
	for _, model := range []string{"claude-sonnet-4.5", "claude-sonnet-4-5-20250929"} {
		var body []byte
		for _, c := range realBodies(5 << 20) {
			if c.ep == epMessages {
				body = bytes.Replace(c.body, []byte(`"claude-sonnet-4.5"`), []byte(`"`+model+`"`), 1)
			}
		}
		b.Run(model, func(b *testing.B) {
			h := newHarnessB(b)
			h.f.discard = true
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+h.tok)
				rec := httptest.NewRecorder()
				h.s.ServeHTTP(rec, req)
				if rec.Code != 200 {
					b.Fatalf("%d %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}
