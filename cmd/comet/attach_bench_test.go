package main

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// benchDocx is a Word document of about n paragraphs of prose.
func benchDocx(n int) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	var x strings.Builder
	x.WriteString(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&x, `<w:p><w:r><w:rPr><w:b/></w:rPr><w:t>Paragraph %d: </w:t></w:r><w:r><w:t xml:space="preserve">the quarterly numbers &amp; the plan for the next period, with "quotes" and a	tab.</w:t></w:r></w:p>`, i)
	}
	x.WriteString(`</w:body></w:document>`)
	w.Write([]byte(x.String()))
	zw.Close()
	return buf.Bytes()
}

// A conversation that carries the same .docx in its history: every turn
// converts it again unless the conversion is cached.
func BenchmarkConvertAttachmentsRepeatedDocx(b *testing.B) {
	s := &server{cfg: &Config{DocxText: true}, stats: newStats()}
	doc := base64.StdEncoding.EncodeToString(benchDocx(2000))
	body := []byte(`{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":[` +
		`{"type":"document","title":"plan","source":{"type":"base64","media_type":"` + docxMime + `","data":"` + doc + `"}},` +
		`{"type":"text","text":"what is this?"}]},{"role":"assistant","content":"a plan"},{"role":"user","content":"and then?"}]}`)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if s.convertAttachments(body, epMessages) == nil {
			b.Fatal("not converted")
		}
	}
}

// The Gemini path hands attachmentText the decoded bytes.
func BenchmarkAttachmentTextRepeatedDocx(b *testing.B) {
	s := &server{cfg: &Config{DocxText: true}, stats: newStats()}
	raw := benchDocx(2000)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, ok := s.attachmentText(docxMime, "plan.docx", raw); !ok {
			b.Fatal("not converted")
		}
	}
}
