package main

import (
	"strings"
	"testing"
)

// BenchmarkEstimateGeminiTokens: a conversation of 200 contents, the shape
// whose key count grows with the conversation.
func BenchmarkEstimateGeminiTokens(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"contents":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`{"role":"user","parts":[{"text":"a question about the code in this file, please"}]},` +
			`{"role":"model","parts":[{"text":"an answer","thoughtSignature":"c2lnbmF0dXJl"}]}`)
	}
	sb.WriteString(`]}`)
	body := []byte(sb.String())
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if estimateGeminiTokens(body) == 0 {
			b.Fatal("zero")
		}
	}
}
