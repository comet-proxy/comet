package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// BenchmarkScanRequestAttach: scanRequest with what the proxy asks for when
// attachment conversion is on (chat: unsupported parts and attachments;
// messages: attachments), on the 5 MB bodies of BenchmarkScanRequestReal.
// "new": scanRequest alone, whose one pass now answers the attachment gate
// too; "prev": the order before, the gate's own marker pass (ri.markers,
// scanMarks) and then scanRequest, which then only scans the top level.
func BenchmarkScanRequestAttach(b *testing.B) {
	for _, c := range realBodies(5 << 20) {
		var want markSet
		switch c.ep {
		case epChat:
			want = mkParts | mkAttach
		case epMessages:
			want = mkAttach
		default:
			continue
		}
		for _, prev := range []bool{false, true} {
			name := "/new"
			if prev {
				name = "/prev"
			}
			b.Run(benchName(c)+name, func(b *testing.B) {
				b.SetBytes(int64(len(c.body)))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					ri := reqInfo{ep: c.ep, want: want}
					if prev {
						ri.markers(c.body)
					}
					if err := scanRequest(c.body, &ri, ""); err != nil || ri.marks&mkAttach != 0 {
						b.Fatal(err, ri.marks)
					}
				}
			})
		}
	}
}

// BenchmarkPrepareReal: the request pipeline before dispatch on the 5 MB
// bodies of BenchmarkServeReal, with the default configuration (attachment
// conversion on): prepareGenerate ("new": scanRequest's one pass answers the
// attachment gate) against prevPrepareGenerate ("prev", prepare_ref_test.go:
// the gate's own marker pass, then scanRequest). Each op also reads the body
// into a pooled buffer, as the handler does, at the same cost for both. For
// chat and messages "prev" is what a731bce ran (the gate's pass, then the
// top-level scan alone); for responses it is the code before that, since
// prevScanRequest makes its marker pass apart.
func BenchmarkPrepareReal(b *testing.B) {
	h := newHarnessB(b)
	ca := h.s.clients.get(h.tok)
	if err := h.s.ensureCatalog(context.Background(), ca); err != nil {
		b.Fatal(err)
	}
	for _, c := range realBodies(5 << 20) {
		if c.ep == epGemini {
			continue
		}
		for _, v := range []struct {
			name string
			fn   prepFunc
		}{{"new", newPrepare}, {"prev", prevPrepareGenerate}} {
			b.Run(benchName(c)+"/"+v.name, func(b *testing.B) {
				req := httptest.NewRequest(http.MethodPost, c.path, nil)
				rec := httptest.NewRecorder()
				b.SetBytes(int64(len(c.body)))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					bb, err := readBody(context.Background(), bytes.NewReader(c.body), int64(len(c.body)), 1<<30, nil, 0)
					if err != nil {
						b.Fatal(err)
					}
					le := logEntry{}
					if v.fn(h.s, rec, req, ca, c.ep, bb, &le) == nil {
						b.Fatalf("answered before dispatch: %d %s", rec.Code, rec.Body)
					}
					bb.release()
				}
			})
		}
	}
}
