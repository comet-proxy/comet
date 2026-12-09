package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// attachmentTextRef is attachmentText as it was before the conversion cache
// (the reference).
func attachmentTextRef(s *server, mime, name string, raw []byte) ([]byte, bool) {
	for _, c := range s.converters() {
		if !c.accepts(mime) || !c.match(mime, raw) {
			continue
		}
		head := "[" + c.label
		if name != "" {
			head += " " + name
		}
		text, cut, err := c.text(raw)
		if err != nil || text == "" {
			c.failed.Add(1)
			reason := "empty"
			if err != nil {
				reason = capReason(err.Error())
			}
			logEvent(c.label+" conversion failed", "bytes", strconv.Itoa(len(raw)),
				"head", fmt.Sprintf("%X", raw[:min(len(raw), 8)]), "err", reason)
			msg := head + " could not be read"
			if err != nil {
				msg += ": " + reason
			}
			return appendQuoted(nil, []byte(msg+"]")), true
		}
		c.ok.Add(1)
		if cut {
			text += "\n[truncated at 1 MiB]"
		}
		return appendQuoted(nil, []byte(head+", converted to plain text; images and formatting are not included]\n"+text)), true
	}
	return nil, false
}

// convertAttachmentsRef is convertAttachments as it was before the cache.
func convertAttachmentsRef(s *server, b []byte, ep endpoint) []byte {
	if !s.wantsAttachments(ep) {
		return nil
	}
	var edits []edit
	for _, a := range findAttachments(b, ep) {
		mime := a.mime
		var payload string
		if a.url {
			head := interior(b, a.data)
			head = bytes.ReplaceAll(head[:min(len(head), 256)], []byte(`\/`), []byte("/"))
			mt, _, ok := parseDataURL(string(head))
			if !ok || !s.acceptsAttachment(mt) {
				continue
			}
			_, payload, _ = parseDataURL(strValue(b, a.data))
			mime = mt
		} else {
			if !s.acceptsAttachment(mime) {
				continue
			}
			payload = strValue(b, a.data)
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			continue
		}
		text, ok := attachmentTextRef(s, mime, a.name, raw)
		if !ok {
			continue
		}
		rep := make([]byte, 0, len(text)+32)
		rep = append(rep, `{"type":"text","text":"`...)
		rep = append(rep, text...)
		rep = append(rep, `"}`...)
		edits = append(edits, edit{span: a.block, rep: rep})
	}
	if len(edits) == 0 {
		return nil
	}
	return applyEdits(b, edits, nil)
}

func forgetConversions() {
	convCache.Lock()
	convCache.m = map[convKey]convOutcome{}
	convCache.order, convCache.bytes = nil, 0
	convCache.Unlock()
}

func docxServer() *server { return &server{cfg: &Config{DocxText: true}, stats: newStats()} }

type convCounts struct{ ok, failed uint64 }

func countsOf(s *server) convCounts {
	return convCounts{s.stats.docxConverted.Load(), s.stats.docxFailed.Load()}
}

// attachFiles are files of every outcome: converted, cut, empty, broken in
// each way docxText reports, and not a Word document at all.
func attachFiles(t *testing.T) map[string][]byte {
	t.Helper()
	doc := func(body string) string {
		return `<w:document xmlns:w="x"><w:body>` + body + `</w:body></w:document>`
	}
	long := strings.Repeat(`<w:p><w:r><w:t>`+strings.Repeat("long line of text ", 40)+`</w:t></w:r></w:p>`, 1600)
	return map[string][]byte{
		"plain":     makeDocx(t, "Hello &amp; welcome", "第二段", `quotes " and \ backslash`, "tab\there"),
		"cut":       zipOf(t, map[string]string{"word/document.xml": doc(long)}),
		"empty":     zipOf(t, map[string]string{"word/document.xml": doc(`<w:p></w:p>`)}),
		"badxml":    zipOf(t, map[string]string{"word/document.xml": `<w:document><w:body><w:p>&bogus;`}),
		"nobody":    zipOf(t, map[string]string{"word/styles.xml": doc("")}),
		"notzip":    []byte("PK\x03\x04word/ not really a zip"),
		"ole":       append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, []byte("secret text")...),
		"otherzip":  zipOf(t, map[string]string{"data/x.txt": "hello"}),
		"nothing":   nil,
		"short":     []byte("PK"),
		"truncated": makeDocx(t, "cut short")[:200],
	}
}

var attachNames = []string{"", "plan.docx", `a "quoted" \ name`, "line\nbreak", "半角\xe4\xb8", "\x01ctl"}

var attachMimes = []string{docxMime, "application/octet-stream", "application/zip", "", "application/pdf"}

// The text, the counters and the cache's effect: a miss and a hit each give
// what the old code gave, and count as it did.
func TestAttachmentTextCacheMatchesReference(t *testing.T) {
	forgetConversions()
	s := docxServer()
	var rs raceSample
	files := attachFiles(t)
	for _, fname := range slices.Sorted(maps.Keys(files)) { // sorted: the -race sample is the same each run
		raw := files[fname]
		for _, mime := range attachMimes {
			for _, name := range attachNames {
				if !rs.keep() {
					continue
				}
				before := countsOf(s)
				want, wantOK := attachmentTextRef(s, mime, name, raw)
				mid := countsOf(s)
				wantDelta := convCounts{mid.ok - before.ok, mid.failed - before.failed}
				for pass := 0; pass < 2; pass++ {
					b0 := countsOf(s)
					got, ok := s.attachmentText(mime, name, raw)
					b1 := countsOf(s)
					if ok != wantOK || !bytes.Equal(got, want) {
						t.Fatalf("%s %q %q pass %d: got %v %.200q, want %v %.200q", fname, mime, name, pass, ok, got, wantOK, want)
					}
					if d := (convCounts{b1.ok - b0.ok, b1.failed - b0.failed}); d != wantDelta {
						t.Fatalf("%s %q pass %d: counters moved by %+v, want %+v", fname, mime, pass, d, wantDelta)
					}
				}
			}
		}
	}
	if len(convCache.m) == 0 {
		t.Fatal("nothing cached")
	}
}

func TestConvertAttachmentsCacheMatchesReference(t *testing.T) {
	// parallel: it runs after every serial test. The only other parallel
	// test that converts through convCache is TestGeminiGolden, with other
	// files: its entries change no outcome or counter here
	t.Parallel()
	forgetConversions()
	s := docxServer()
	files := attachFiles(t)
	var bodies []struct {
		ep   endpoint
		body string
	}
	for _, fname := range slices.Sorted(maps.Keys(files)) { // sorted: the -race sample is the same each run
		raw := files[fname]
		b64 := base64.StdEncoding.EncodeToString(raw)
		for _, mime := range attachMimes {
			url := "data:" + mime + ";base64," + b64
			for _, u := range []string{url, strings.ReplaceAll(url, "/", `\/`), "data:" + mime + ";base64," + b64 + "!", strings.ToUpper(url[:5]) + url[5:]} {
				chat := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"sum up"},` +
					`{"type":"file","file":{"filename":"` + fname + `.docx","file_data":"` + u + `"}},` +
					`{"type":"file","file":{"file_data":"` + u + `"}}]}]}`
				bodies = append(bodies, struct {
					ep   endpoint
					body string
				}{epChat, chat})
			}
			for _, d := range []string{b64, strings.ReplaceAll(b64, "/", `\/`), b64 + "=", url} {
				msgs := `{"model":"m","messages":[{"role":"user","content":[` +
					`{"type":"document","title":"` + fname + `","source":{"type":"base64","media_type":"` + mime + `","data":"` + d + `"}},` +
					`{"type":"text","text":"what is this?"}]},{"role":"assistant","content":"ok"},{"role":"user","content":[` +
					`{"type":"document","source":{"type":"base64","media_type":"` + strings.ToUpper(mime) + `","data":"` + d + `"}}]}]}`
				bodies = append(bodies, struct {
					ep   endpoint
					body string
				}{epMessages, msgs})
			}
		}
	}
	changed, ran := 0, 0
	var rs raceSample
	for _, c := range bodies {
		if !rs.keep() {
			continue
		}
		ran++
		before := countsOf(s)
		want := convertAttachmentsRef(s, []byte(c.body), c.ep)
		mid := countsOf(s)
		wantDelta := convCounts{mid.ok - before.ok, mid.failed - before.failed}
		for pass := 0; pass < 2; pass++ {
			b0 := countsOf(s)
			got := s.convertAttachments([]byte(c.body), c.ep)
			b1 := countsOf(s)
			if !bytes.Equal(got, want) || (got == nil) != (want == nil) {
				t.Fatalf("pass %d body %.300q:\ngot  %.300q\nwant %.300q", pass, c.body, got, want)
			}
			if d := (convCounts{b1.ok - b0.ok, b1.failed - b0.failed}); d != wantDelta {
				t.Fatalf("pass %d body %.200q: counters moved by %+v, want %+v", pass, c.body, d, wantDelta)
			}
		}
		if want != nil {
			changed++
		}
	}
	if changed < ran/5 {
		t.Fatalf("only %d of %d bodies converted: the inputs are off", changed, ran)
	}
}

// Only failures that follow from the bytes are kept.
func TestConvOutcomeKeep(t *testing.T) {
	var ok, failed atomic.Uint64
	conv := func(err error) textConverter {
		return textConverter{label: "T", accepts: func(string) bool { return true }, match: func(string, []byte) bool { return true },
			text: func([]byte) (string, bool, error) { return "", false, err }, stable: docxStableErr, ok: &ok, failed: &failed}
	}
	for _, c := range []struct {
		err  error
		keep bool
	}{
		{nil, true}, // empty text
		{errDocxNotZip, true}, {errDocxNoBody, true}, {errDocxBadXML, true}, {errDocxReadPart, true},
		{fmt.Errorf("wrapped: %w", errDocxBadXML), true},
		{errors.New("i/o timeout"), false},
	} {
		if _, keep := conv(c.err).convert("x", []byte("abc")); keep != c.keep {
			t.Errorf("%v: keep %v", c.err, keep)
		}
	}
	nostable := conv(errDocxNotZip)
	nostable.stable = nil
	if _, keep := nostable.convert("x", nil); keep {
		t.Error("a converter that names no stable errors must not have its failures cached")
	}
}

// The failure is logged and counted on every request, cached or not.
func TestDocxFailureLoggedEachTurn(t *testing.T) {
	forgetConversions()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	ole := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, []byte("secret text")...)
	body := `{"model":"chat-m","messages":[{"role":"user","content":[` +
		`{"type":"file","file":{"filename":"old.docx","file_data":"data:` + docxMime + `;base64,` + base64.StdEncoding.EncodeToString(ole) + `"}}]}]}`
	for i := 0; i < 3; i++ {
		if resp, out := h.do(t, "/v1/chat/completions", body, nil); resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
	}
	h.logs.mu.Lock()
	logs := h.logs.buf.String()
	h.logs.mu.Unlock()
	if n := strings.Count(logs, "Word document conversion failed"); n != 3 || h.s.stats.docxFailed.Load() != 3 {
		t.Fatalf("%d log lines, %d counted", n, h.s.stats.docxFailed.Load())
	}
	ups := h.f.requests("/chat/completions")
	if len(ups) != 3 || !bytes.Equal(ups[0].body, ups[2].body) {
		t.Fatal("turns differ")
	}
}

// The cache stays within its byte bound.
func TestConvCacheBound(t *testing.T) {
	forgetConversions()
	t.Cleanup(forgetConversions)
	big := convOutcome{matched: true, rest: make([]byte, convCacheMaxBytes/8)}
	for i := 0; i < 40; i++ {
		convPut(convKey{sum: [32]byte{byte(i)}, label: "x"}, big)
	}
	convCache.Lock()
	defer convCache.Unlock()
	if convCache.bytes > convCacheMaxBytes || len(convCache.m) != len(convCache.order) || len(convCache.m) == 0 {
		t.Fatalf("%d bytes in %d entries", convCache.bytes, len(convCache.m))
	}
	sum := 0
	for _, o := range convCache.m {
		sum += o.cost()
	}
	if sum != convCache.bytes {
		t.Fatalf("accounted %d, held %d", convCache.bytes, sum)
	}
}
