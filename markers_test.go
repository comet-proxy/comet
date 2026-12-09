package main

// The marker scans against the implementations they replaced (DESIGN.md 6.8).
// The old ones are kept here, word for word, as the reference: the new scan
// must give the same answer on every input.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// --- the previous implementations ---

func oldHasImage(b []byte, ep endpoint) bool {
	switch ep {
	case epChat:
		return bytes.Contains(b, []byte(`"image_url"`))
	case epResponses:
		return bytes.Contains(b, []byte(`"input_image"`))
	case epMessages:
		return bytes.Contains(b, []byte(`"type":"image"`)) || bytes.Contains(b, []byte(`"type": "image"`))
	}
	return false
}

var oldUnsupportedPartMarkers = [][]byte{[]byte(`"input_audio"`), []byte(`"audio_url"`), []byte(`"video_url"`), []byte(`"type":"file"`), []byte(`"type": "file"`)}

func oldMayHaveUnsupportedParts(b []byte) bool {
	for _, m := range oldUnsupportedPartMarkers {
		if bytes.Contains(b, m) {
			return true
		}
	}
	return false
}

var oldAttachmentMarkers = [][]byte{[]byte("wordprocessingml"), []byte(`.docx"`), []byte("application/octet-stream"), []byte("application/zip")}

func oldMayHaveAttachments(b []byte) bool {
	for _, m := range oldAttachmentMarkers {
		if bytes.Contains(b, m) {
			return true
		}
	}
	return false
}

func oldHasToolResult(b []byte) bool { return bytes.Contains(b, []byte(`"tool_result"`)) }

// fileMarkRE is mkFile written as a regular expression, apart from marksAt:
// the key "file_data"; or the key "type", JSON whitespace, a colon,
// whitespace and a string that is document, or 0 to 7 letters of it and a
// backslash.
var fileMarkRE = regexp.MustCompile(`"file_data"|"type"[ \t\r\n]*:[ \t\r\n]*"(?:document"|(?:d|do|doc|docu|docum|docume|documen)?\\)`)

// refMarks is what scanMarks must return for want, given every group as
// oldMarks finds it: the wanted groups, with mkAttach dropped where mkFile is
// wanted and absent.
func refMarks(all, want markSet) markSet {
	got := all & want
	if want&mkFile != 0 && got&mkFile == 0 {
		got &^= mkAttach
	}
	return got
}

// oldMarks is every group as the old gates computed it, and mkFile as
// fileMarkRE finds it.
func oldMarks(b []byte) markSet {
	var m markSet
	if oldHasImage(b, epChat) {
		m |= mkImageURL
	}
	if oldHasImage(b, epResponses) {
		m |= mkInputImage
	}
	if oldHasImage(b, epMessages) {
		m |= mkTypeImage
	}
	if oldMayHaveUnsupportedParts(b) {
		m |= mkParts
	}
	if oldHasToolResult(b) {
		m |= mkToolResult
	}
	if oldMayHaveAttachments(b) {
		m |= mkAttach
	}
	if fileMarkRE.Match(b) {
		m |= mkFile
	}
	return m
}

const mkAll = mkImageURL | mkInputImage | mkTypeImage | mkParts | mkToolResult | mkAttach | mkFile

// allNeedles: every needle, and for mkFile, whose second needle is a
// pattern, a few of its spellings (whitespace, escapes).
var allNeedles = []string{
	`"image_url"`, `"input_image"`, `"type":"image"`, `"type": "image"`,
	`"input_audio"`, `"audio_url"`, `"video_url"`, `"type":"file"`, `"type": "file"`,
	`"tool_result"`, `.docx"`, "wordprocessingml", "application/octet-stream", "application/zip",
	`"file_data"`, `"type":"document"`, `"type": "document"`, "\"type\"\t:\r\n\"document\"",
	`"type" : "\u0064ocument"`, `"type":"docum\u0065nt"`, `"type":"documen\u0074"`, `"type":"doc\/ument"`,
}

// --- the comparison ---

// sameMarks checks scanMarks against the old gates for every wanted set.
func sameMarks(t testing.TB, b []byte) {
	t.Helper()
	ref := oldMarks(b)
	for want := markSet(0); want <= mkAll; want++ {
		if got := scanMarks(b, want); got != refMarks(ref, want) {
			t.Fatalf("scanMarks(%q, %07b) = %07b, the old gates say %07b", clipBytes(b), want, got, refMarks(ref, want))
		}
	}
	for _, ep := range []endpoint{epChat, epResponses, epMessages, epEmbeddings, epCount, epGemini} {
		if got, want := scanMarks(b, imageMark(ep)) != 0, oldHasImage(b, ep); got != want {
			t.Fatalf("image marker of endpoint %v in %q: %v, hasImage said %v", ep, clipBytes(b), got, want)
		}
	}
}

func clipBytes(b []byte) string {
	if len(b) > 300 {
		return string(b[:150]) + " … " + string(b[len(b)-150:])
	}
	return string(b)
}

// markTokens are the pieces random bodies are made of: the needles, needles
// cut short or bent, and the bytes the scans steer by.
var markTokens = func() []string {
	toks := []string{
		`"`, `"`, `\"`, `\\`, `\`, ` `, `  `, `:`, `: `, `,`, `{`, `}`, `[`, `]`, "\n", `\n`, `"`,
		`p`, `pp`, `pr`, `ap`, `x`, `x"`, `d`, `.doc`, `docx`, `.docx`, `.DOCX"`, `type`, `"type"`, `"type":`, `"type": `, `"type" :`,
		`"image"`, `"file"`, `"text"`, `image`, `file`, `image_url`, `"image_url`, `image_url"`, `"image_urls"`, `"Image_url"`,
		`"type":"text"`, `"type":"image_url"`, `"type":"images"`, `"type":  "image"`, `"type":"tool_result"`, `"type":"document"`,
		`"tool_results"`, `"tool_use"`, `"input"`, `"input_text"`, `"audio"`, `"video"`,
		`appli`, `application`, `application/`, `application/json`, `application/zi`, `application/octet`, `octet-stream`, `zip`,
		`wordpro`, `wordprocessing`, `essingml`, `ml`, `data:`, `data:imag`, `data:image/png;base64,iVBORw0KGgo=`, `data:image\/png;base64,`,
		`role`, `"role":"user"`, `"content":`, `QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo`, `hello world`, `é`, "\x00", "\xff",
		`"file_data"`, `file_data`, `"file_data":`, `"document"`, `document`, `docu`, `"docu`, `d`, `ment"`, "\t", "\r\n",
		`"type"`, `"type"` + "\n:", `"type":"\`, `"type":"d`, `"type":"documents"`, `"type":"Document"`,
	}
	for _, nd := range allNeedles {
		toks = append(toks, nd, nd, nd[:len(nd)-1], nd[1:], nd[:len(nd)/2], nd[len(nd)/2:])
	}
	toks = append(toks, strings.Repeat("p", 70), strings.Repeat("ppr", 30)) // enough 'p' for the fallback of attachWords
	return toks
}()

func randomMarkBody(r *rand.Rand, maxTokens int) []byte {
	var b []byte
	for n := r.Intn(maxTokens + 1); n > 0; n-- {
		b = append(b, markTokens[r.Intn(len(markTokens))]...)
	}
	return b
}

func TestMarkSpanCoversNeedles(t *testing.T) {
	for _, nd := range allNeedles {
		if len(nd) > markSpan {
			t.Errorf("needle %q is longer than markSpan (%d)", nd, markSpan)
		}
	}
}

// Every needle alone, at either end of a buffer, cut short by the buffer's
// end, overlapping itself and overlapping each other needle.
func TestMarksPlacement(t *testing.T) {
	t.Parallel()
	pads := []string{"", `"`, `x`, `c`, `\`, ` `, `{"a":"b"}`, strings.Repeat("QUJD", 40), strings.Repeat(`"`, 9), strings.Repeat("p", 9), `ppr`, `app`,
		strings.Repeat("p", 150), strings.Repeat("pr", 90), strings.Repeat("ap", 90), strings.Repeat("p", 80) + "wordprocessingm"} // the last four: dense enough for the fallback of attachWords
	n := 0
	var rs raceSample
	for _, nd := range allNeedles {
		for cut := 0; cut <= len(nd); cut++ {
			for _, pad := range pads {
				if !rs.keep() {
					continue
				}
				sameMarks(t, []byte(pad+nd[:cut]))          // at the end, whole or cut
				sameMarks(t, []byte(nd[cut:]+pad))          // at the start, whole or cut
				sameMarks(t, []byte(pad+nd[:cut]+nd))       // a false start, then the needle
				sameMarks(t, []byte(nd[:cut]+pad+nd[cut:])) // split by padding
				n += 4
			}
			for _, other := range allNeedles {
				if !rs.keep() {
					continue
				}
				sameMarks(t, []byte(nd[:cut]+other))
				sameMarks(t, []byte(other+nd[cut:]))
				sameMarks(t, []byte(nd[:cut]+other+nd[cut:]))
				n += 3
			}
		}
	}
	for _, s := range []string{
		``, `"`, `""`, `"t`, `"type":`, `"type": `, `"type":  "image"`, `"type" : "image"`, `"type":"image`, `"type":"imag"`,
		`"type":"type":"image"`, `"type": "type": "file"`, `"type":"type": "image"`, `""image_url""`, `\"image_url\"`, `\"image_url"`,
		`"image_url"`, `.docx".docx"`, `docx"`, `x"`, `.docx\"`, `a.docx","b"`, `applicapplication/zip`, `application/application/octet-stream`,
		`wordprowordprocessingml`, `wordprocessingmwordprocessingml`, `application/zi`, `application/octet-strea`, `ppppp`, `prppprpp`, `apppplication/zip`, `wordpprocessingml`,
		`{"type":"file","file":{"filename":"report.docx","file_data":"data:application/vnd.openxmlformats-officedocument.wordprocessingml.document;base64,UEsDBA=="}}`,
	} {
		sameMarks(t, []byte(s))
		n++
	}
	t.Logf("%d placements", n)
}

// attachWords hands a body dense in 'p' to bytes.Contains from the 'p' at
// which it gives up. Wherever that happens, before a needle, on its own 'p'
// or after it, the answer is the old one.
func TestAttachWordsFallback(t *testing.T) {
	t.Parallel()
	for _, nd := range []string{"wordprocessingml", "application/octet-stream", "application/zip", "wordprocessingm", "application/zi", "pplication/zip"} {
		for _, unit := range []string{"p", "px", "pxxxxxx", "pr", "app"} {
			for k := 0; k < 140; k++ {
				pad := strings.Repeat(unit, k)
				for _, b := range []string{pad + nd, pad + nd + pad, nd + pad, pad + "x" + nd + "x" + pad} {
					if got, want := scanMarks([]byte(b), mkAttach) != 0, oldMayHaveAttachments([]byte(b)); got != want {
						t.Fatalf("%d x %q around %q: attachment marker %v, was %v", k, unit, nd, got, want)
					}
				}
			}
		}
	}
}

func TestMarksRandom(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261208))
	n := rounds(60000)
	hits := map[markSet]int{}
	for i := 0; i < n; i++ {
		b := randomMarkBody(r, 1+r.Intn(30))
		sameMarks(t, b)
		hits[oldMarks(b)]++
	}
	if len(hits) < 40 || hits[0] < n/100 {
		t.Fatalf("the random bodies cover only %d of %d combinations (%d with no marker): the generator has drifted", len(hits), mkAll+1, hits[0])
	}
	// raw bytes, where nothing is likely to match
	for i := 0; i < n/20; i++ {
		b := make([]byte, r.Intn(200))
		for j := range b {
			b[j] = `"\ :ptx.dar`[r.Intn(11)]
		}
		sameMarks(t, b)
	}
}

// Real-shaped bodies: clean, and with each needle dropped in at a random
// place, at the very start and at the very end.
func TestMarksRealBodies(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(7))
	bodies := realBodies(16 << 10)
	for bi, c := range bodies {
		sameMarks(t, c.body)
		if c.name != "chat image last" && oldMarks(c.body)&^mkToolResult != 0 {
			t.Fatalf("%s: the body is meant to be free of markers, has %06b", c.name, oldMarks(c.body))
		}
		for i, nd := range allNeedles {
			if !raceSpread(i, bi, len(bodies)) {
				continue
			}
			for _, at := range []int{0, len(c.body), r.Intn(len(c.body)), r.Intn(len(c.body))} {
				b := append(append(append([]byte(nil), c.body[:at]...), nd...), c.body[at:]...)
				sameMarks(t, b)
				sameMarks(t, b[:at+len(nd)-1]) // cut one byte short of the needle's end
			}
		}
	}
}

// After edits, the proxy asks only about the bytes the edits wrote. That is
// the whole answer whenever the body had no marker before.
func TestMarksInEdits(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(99))
	n := rounds(100000)
	clean, added := 0, 0
	for i := 0; i < n; i++ {
		b := randomMarkBody(r, 1+r.Intn(12))
		if r.Intn(4) == 0 {
			b = append([]byte(`{"model":"m","messages":[{"role":"user","content":"`+strings.Repeat("some words ", r.Intn(12))), b...)
		}
		var edits []edit
		pos := 0
		for len(edits) < 4 && pos <= len(b) {
			start := pos + r.Intn(len(b)-pos+1)
			end := start + r.Intn(min(len(b)-start, 6)+1)
			var rep []byte
			if r.Intn(3) > 0 {
				rep = randomMarkBody(r, 3)
			}
			edits = append(edits, edit{span: span{start, end}, rep: rep})
			pos = end + 1 + r.Intn(40) // edits must not overlap, nor share a start
			if r.Intn(2) == 0 {
				break
			}
		}
		r.Shuffle(len(edits), func(i, j int) { edits[i], edits[j] = edits[j], edits[i] })
		before := oldMarks(b)
		out := applyEdits(b, edits, nil)
		after := oldMarks(out)
		for _, m := range []markSet{mkImageURL, mkInputImage, mkTypeImage, mkParts, mkToolResult, mkAttach, mkFile, mkAttach | mkFile} {
			got := marksInEdits(out, edits, m)
			if got&^after != 0 {
				t.Fatalf("marksInEdits reports %07b, which %q does not have", got, clipBytes(out))
			}
			if before&m == 0 {
				clean++
				if got != refMarks(after, m) {
					t.Fatalf("body %q had no %07b; after the edits it is %q and the old gate says %07b, marksInEdits %07b", clipBytes(b), m, clipBytes(out), refMarks(after, m), got)
				}
				if got != 0 {
					added++
				}
			}
		}
	}
	if clean < n || added < n/100 {
		t.Fatalf("only %d clean cases, %d where an edit added a marker: the generator has drifted", clean, added)
	}
}

// The proxy end to end, with every gate open in one request: the file is
// converted (which replaces the body), then the audio part is stripped and
// the image is announced, both read from the new bytes.
func TestMarkerGatesThroughProxy(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	doc := base64.StdEncoding.EncodeToString(makeDocx(t, "quarterly numbers"))
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":[`+
		`{"type":"file","file":{"filename":"plan.docx","file_data":"data:application/octet-stream;base64,`+doc+`"}},`+
		`{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}},`+
		`{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},`+
		`{"type":"text","text":"hi"}]}]}`, nil)
	got := h.f.requests("/chat/completions")
	if len(got) != 1 {
		t.Fatalf("%d upstream requests", len(got))
	}
	up := string(got[0].body)
	if !json.Valid(got[0].body) || !strings.Contains(up, "quarterly numbers") || strings.Contains(up, "input_audio") || strings.Contains(up, doc) || !strings.Contains(up, `"image_url"`) {
		t.Fatalf("upstream body: %s", up)
	}
	if got[0].header.Get("Copilot-Vision-Request") != "true" {
		t.Fatalf("no vision header: %v", got[0].header)
	}
	if n := h.s.stats.docxConverted.Load(); n != 1 {
		t.Fatalf("docx converted: %d", n)
	}

	// The conversion takes the only image marker away with the file block:
	// the answer must come from the new bytes, not from the pass over the old.
	h.do(t, "/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":[`+
		`{"type":"file","image_url":null,"file":{"filename":"plan.docx","file_data":"data:application/octet-stream;base64,`+doc+`"}},`+
		`{"type":"text","text":"hi"}]}]}`, nil)
	got = h.f.requests("/chat/completions")
	if up := string(got[1].body); !strings.Contains(up, "quarterly numbers") || strings.Contains(up, "image_url") {
		t.Fatalf("upstream body: %s", up)
	}
	if v := got[1].header.Get("Copilot-Vision-Request"); v != "" {
		t.Fatalf("vision header %q for a body without an image", v)
	}

	// An edit brings the image marker in. Stripping the audio part re-encodes
	// its message, which writes the key "image\u005furl" as "image_url"; the
	// body had no marker before, has one after, and holds an image too wide
	// for Claude (in a place the strip leaves alone), which must be shrunk as
	// it was when fitImages searched the edited body itself.
	wide := base64.StdEncoding.EncodeToString(plainPNG(t, 8200, 8))
	edited := `{"model":"chat-m","messages":[{"role":"user","image\u005furl":1,"content":[` +
		`{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}},` +
		`{"type":"text","text":"hi","extra":{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + wide + `"}}}]}]}`
	if scanMarks([]byte(edited), mkImageURL) != 0 {
		t.Fatal("the request must not have the marker before the edit")
	}
	h.do(t, "/chat/completions", edited, nil)
	got = h.f.requests("/chat/completions")
	if up := got[2].body; !json.Valid(up) || scanMarks(up, mkImageURL) == 0 || bytes.Contains(up, []byte(wide)) || bytes.Contains(up, []byte("input_audio")) {
		t.Fatalf("upstream body: %.300s", up)
	}
	if n := h.s.stats.imagesShrunk.Load(); n != 1 {
		t.Fatalf("images shrunk: %d", n)
	}

	// no marker at all: byte for byte
	plain := `{"model":"chat-m","messages":[{"role":"user","content":"the file type is \"image\", see image_url and a.docx"}]}`
	h.do(t, "/chat/completions", plain, nil)
	got = h.f.requests("/chat/completions")
	if string(got[3].body) != plain || got[3].header.Get("Copilot-Vision-Request") != "" {
		t.Fatalf("plain request changed: %s %v", got[3].body, got[3].header)
	}
}

func FuzzScanMarks(f *testing.F) {
	for _, nd := range allNeedles {
		f.Add([]byte(nd))
		f.Add([]byte(`{"a":` + nd + `,"b":"` + nd[:len(nd)-1]))
	}
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type": "image","source":{"type":"base64","data":"QUJD"}},{"type":"tool_result","content":"a.docx"}]}]}`))
	f.Add([]byte(`"type":"type": "file"application/application/zipwordprocessingml\"image_url"`))
	f.Fuzz(func(t *testing.T, b []byte) {
		sameMarks(t, b)
	})
}

// --- benchmarks: the old gates against the one pass ---

func BenchmarkMarkerGates(b *testing.B) {
	cases := realBodies(5 << 20)
	cases = append(cases,
		benchCase{"chat base64", "", epChat, benchBody(5 << 20)},
		benchCase{"worst quotes", "", epChat, bytes.Repeat([]byte(`"",`), 5<<20/3)},
		benchCase{"worst letter p", "", epChat, bytes.Repeat([]byte(`px`), 5<<20/2)},
		benchCase{"letter p in 12", "", epChat, bytes.Repeat([]byte(`lorem ipsum `), 5<<20/12)},
	)
	for _, c := range cases {
		if c.ep == epGemini {
			continue
		}
		img := imageMark(c.ep)
		want := img | mkAttach
		if c.ep == epChat {
			want |= mkParts
		}
		ref := oldMarks(c.body) & want
		b.Run(benchName(c)+"/old", func(b *testing.B) {
			b.SetBytes(int64(len(c.body)))
			for i := 0; i < b.N; i++ {
				var got markSet
				if oldMayHaveAttachments(c.body) {
					got |= mkAttach
				}
				if oldHasImage(c.body, c.ep) { // scanRequest
					got |= img
				}
				if c.ep == epChat && oldMayHaveUnsupportedParts(c.body) {
					got |= mkParts
				}
				if oldHasImage(c.body, c.ep) { // fitImages
					got |= img
				}
				if got != ref {
					b.Fatal(got)
				}
			}
		})
		b.Run(benchName(c)+"/new", func(b *testing.B) {
			b.SetBytes(int64(len(c.body)))
			for i := 0; i < b.N; i++ {
				if got := scanMarks(c.body, want); got != ref {
					b.Fatal(got)
				}
			}
		})
	}
}
