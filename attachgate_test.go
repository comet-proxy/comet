package main

// The attachment gate with mkFile (markers.go): the pass for the three
// attachment words is made, and conversion tried, only on a body with a
// needle of mkFile, because every block findAttachments returns has one.
//
//   TestFileMarkCoversAttachments  that implication, on every shape of block
//                                  findAttachments takes or nearly takes,
//                                  respelled (whitespace, escapes), mutated,
//                                  spliced into random bodies, and on the
//                                  corpora of prepare_equiv_test.go
//   FuzzFileMarkCoversAttachments  the same on any input
//   TestPrepareEquivGate           the whole pipeline against the previous
//                                  one (prepare_equiv_test.go) on the shapes
//   TestFileMarkQuiet              no needle of mkFile in traffic without files

import (
	"encoding/base64"
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// gateShape is one way of writing a block: %U stands for a data URL (chat),
// %B for base64 (messages), %M for a "media_type" member and its comma (or
// nothing), %P for the base64 of a PNG.
type gateShape struct {
	ep    endpoint // the endpoint whose findAttachments the shape is written for
	takes bool     // whether findAttachments returns it there
	tmpl  string
}

var gateShapes = []gateShape{
	// chat: what findAttachments takes
	{epChat, true, `{"type":"file","file":{"filename":"q3.docx","file_data":"%U"}}`},
	{epChat, true, `{"file":{"file_data":"%U","filename":"plan"},"type":"file"}`},
	{epChat, true, "{\"type\" : \"file\" , \"file\" :\n{ \"file_data\"\t:\r\n\"%U\" }}"},
	{epChat, true, `{"type":"fil\u0065","file":{"file_data":"%U"}}`},
	{epChat, true, `{"type":"\u0066\u0069\u006C\u0065","file":{"file_data":"%U"}}`},
	{epChat, true, `{"type":"text","type":"file","file":{"file_data":"%U"}}`},
	{epChat, true, `{"type":"file","file":{"file_data":7,"file_data":"%U"}}`},
	{epChat, true, `{"type":"file","image_url":null,"file":{"extra":{"type":"image"},"file_data":"%U"}}`},
	// chat: nearly
	{epChat, false, `{"type":"file","type":"text","file":{"file_data":"%U"}}`},
	{epChat, false, `{"type":"file","file":{"file_data":null,"filename":"%U"}}`},
	{epChat, false, `{"type":"file","file":{"file\u005fdata":"%U"}}`},
	{epChat, false, `{"type":"file","file":"%U"}`},
	{epChat, false, `{"type":"file","file":{"file_data":"%U","file_data":7}}`},
	{epChat, false, `{"type":"input_file","file_data":"%U"}`},
	{epChat, false, `{"type":"file","file":{"file_id":"file-abc","filename":"q3.docx"}}`},
	{epChat, false, `{"type":"text","text":"x","extra":{"type":"file","file":{"file_data":"%U"}}}`},
	{epChat, false, `{"type":"image_url","image_url":{"url":"data:image/png;base64,%P"}}`},
	// messages: what findAttachments takes
	{epMessages, true, `{"type":"document","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, true, `{"source":{"data":"%B",%M"type":"base64"},"title":"plan.docx","type":"document"}`},
	{epMessages, true, "{\"type\" :\"document\",\"source\" : {\"type\"\n:\n\"base64\",%M\"data\" : \"%B\"}}"},
	{epMessages, true, "{\"type\"\r\n:\r\n\t\"document\",\"title\":\"a \\\"quoted\\\" title\",\"source\":{\"type\":\"base64\",%M\"data\":\"%B\"}}"},
	{epMessages, true, "{\"type\":\t\"\\u0064ocument\",\"source\":{\"type\":\"base64\",%M\"data\":\"%B\"}}"},
	{epMessages, true, `{"type":"docum\u0065nt","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, true, `{"type":"documen\u0074","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, true, `{"type":"\u0064\u006f\u0063\u0075\u006d\u0065\u006e\u0074","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, true, `{"type":"\u0064\u006F\u0063\u0075\u006D\u0065\u006E\u0074","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, true, `{"type":"document","source":{"type":"bas\u006564",%M"data":"%B"}}`},
	{epMessages, true, `{"type":"text","type":"document","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, true, `{"type":"document","source":{"data":null,"type":"base64",%M"data":"%B"},"cache_control":{"type":"ephemeral"}}`},
	// messages: nearly
	{epMessages, false, `{"type":"\u0044ocument","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"DOCUMENT","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"doc\/ument","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"document\u0000","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"documents","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"document","type":"text","source":{"type":"base64",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"document","source":{"type":"url","url":"https://example.com/q3.docx"}}`},
	{epMessages, false, `{"type":"document","source":{"type":"base64",%M"data":null}}`},
	{epMessages, false, `{"type":"document","source":{"type":"text",%M"data":"%B"}}`},
	{epMessages, false, `{"type":"tool_result","tool_use_id":"t","content":[{"type":"document","source":{"type":"base64",%M"data":"%B"}}]}`},
	{epMessages, false, `{"type":"\u0074ext","text":"%B"}`},
	{epMessages, false, `{"type":"t\u0065xt","text":"%B"}`},
	{epMessages, false, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%P"}}`},
	{epMessages, false, `{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%P"}}]}`},
}

// gateExtras go next to the block: nothing, the attachment words, .docx".
var gateExtras = []string{"", `{"type":"text","text":"zip it as application/zip, or wordprocessingml"}`, `{"type":"text","text":"q3.docx"}`}

type gateBody struct {
	body  string
	shape int
}

// gateCorpus writes every shape with every extra, in the last message and
// in the first of three, with a file and a MIME type taken in turn from
// these six: a .docx under its own type, as octet-stream and with none; a
// zip that is no .docx as application/zip; a .docx called a PDF; bytes that
// are no zip under the .docx type.
func gateCorpus(docx, notDocx, notZip, png string) []gateBody {
	files := []struct{ b64, mime string }{
		{docx, docxMime}, {docx, "application/octet-stream"}, {docx, ""},
		{notDocx, "application/zip"}, {docx, "application/pdf"}, {notZip, docxMime},
	}
	var out []gateBody
	for si, sh := range gateShapes {
		for ei, extra := range gateExtras {
			for place := 0; place < 2; place++ {
				f := files[(si+ei*2+place)%len(files)]
				mt := ""
				if f.mime != "" {
					mt = `"media_type":"` + f.mime + `",`
				}
				blk := strings.NewReplacer("%U", "data:"+f.mime+";base64,"+f.b64, "%B", f.b64, "%M", mt, "%P", png).Replace(sh.tmpl)
				content := blk
				if extra != "" {
					content = extra + "," + blk
					if place == 1 {
						content = blk + "," + extra
					}
				}
				var b string
				switch {
				case sh.ep == epChat && place == 0:
					b = `{"model":"chat-m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":[` + content + `]}]}`
				case sh.ep == epChat:
					b = `{"model":"chat-m","messages":[{"role":"user","content":[` + content + `]},{"role":"assistant","content":"ok"},{"role":"user","content":"and?"}]}`
				case place == 0:
					b = `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":[` + content + `]}]}`
				default:
					b = `{"model":"claude-sonnet-4-5-20250929","max_tokens":10,"system":"s","messages":[{"role":"user","content":[` + content + `]},{"role":"assistant","content":[{"type":"text","text":"ok"}]},{"role":"user","content":"and?"}]}`
				}
				out = append(out, gateBody{b, si})
			}
		}
	}
	return out
}

// gateBodies: gateCorpus with real files, for the pipeline.
func gateBodies(t *testing.T) []string {
	files := prepFiles(t)
	png := base64.StdEncoding.EncodeToString(plainPNG(t, 8, 8))
	var bs []string
	for _, g := range gateCorpus(files[0], files[2], files[3], png) {
		bs = append(bs, g.body)
	}
	return bs
}

// gateCorpusSmall: gateCorpus with short stand-ins for the files, which
// findAttachments does not read.
func gateCorpusSmall() []gateBody {
	return gateCorpus("UEsDBBQAAAAIAA==", "UEsDBAoAAAAAAA==", "eHl6", "iVBORw0KGgo=")
}

// fileMarkCovers checks the implication on b: if findAttachments returns a
// block for either endpoint, b has a needle of mkFile, as scanMarks, the walk
// of scanRequest and fileMarkRE each find it. It returns whether a block was
// found.
func fileMarkCovers(t testing.TB, b []byte) bool {
	t.Helper()
	found := false
	for _, ep := range []endpoint{epChat, epMessages} {
		if len(findAttachments(b, ep)) == 0 {
			continue
		}
		found = true
		var m [kCount]member
		var ends [kCount]arrEnds
		walk, ok := scanTopMarks(b, m[:], ends[:], topWalk, mkFile, topKeys[:]...)
		if scanMarks(b, mkFile) == 0 || !ok || walk != mkFile || !fileMarkRE.Match(b) {
			t.Fatalf("findAttachments(%v) finds a block in %q, which has no needle of mkFile (scanMarks %07b, walk %v %07b, expression %v)",
				ep, clipBytes(b), scanMarks(b, mkFile), ok, walk, fileMarkRE.Match(b))
		}
	}
	return found
}

// respell writes b another way JSON allows, which findAttachments reads
// alike: whitespace around the colons of keys, and the letters of the
// values "file", "document" and "base64" as \u escapes, each now and then.
// Keys are left as they are: findAttachments compares them raw.
func respell(r *rand.Rand, b string) string {
	ws := []string{"", "", " ", "\t", "\n", "\r\n", "  "}
	b = keyColon.ReplaceAllStringFunc(b, func(k string) string {
		return k[:len(k)-1] + ws[r.Intn(len(ws))] + ":" + ws[r.Intn(len(ws))]
	})
	return escValue.ReplaceAllStringFunc(b, func(v string) string {
		if r.Intn(3) == 0 {
			return v
		}
		q := strings.IndexByte(v, '"')
		var sb strings.Builder
		sb.WriteString(v[:q+1])
		for _, c := range []byte(v[q+1 : len(v)-1]) {
			if r.Intn(2) == 0 {
				sb.WriteString(`\u00` + hex2(c, r.Intn(2) == 0))
			} else {
				sb.WriteByte(c)
			}
		}
		sb.WriteByte('"')
		return sb.String()
	})
}

var (
	keyColon = regexp.MustCompile(`"[a-z_]+":`)
	escValue = regexp.MustCompile(`:[ \t\r\n]*"(?:file|document|base64)"`)
)

func hex2(c byte, upper bool) string {
	const lo, up = "0123456789abcdef", "0123456789ABCDEF"
	if upper {
		return string([]byte{up[c>>4], up[c&15]})
	}
	return string([]byte{lo[c>>4], lo[c&15]})
}

func TestFileMarkCoversAttachments(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261210))
	corpus := gateCorpusSmall()
	// every shape is what it says on its endpoint, so the corpus holds blocks
	// findAttachments takes and blocks it nearly takes
	for _, g := range corpus {
		sh := gateShapes[g.shape]
		if got := len(findAttachments([]byte(g.body), sh.ep)) > 0; got != sh.takes {
			t.Fatalf("shape %d on %q: findAttachments finds a block: %v, the shape says %v", g.shape, g.body, got, sh.takes)
		}
		fileMarkCovers(t, []byte(g.body))
	}
	rounds := 30
	if testing.Short() || raceEnabled {
		rounds = 4
	}
	respelled, respelledFound, mutated, spliced, splicedFound := 0, 0, 0, 0, 0
	const special = "[]{},\"\\: \t\nx1u"
	for i := 0; i < rounds; i++ {
		for _, g := range corpus {
			b := respell(r, g.body)
			respelled++
			if fileMarkCovers(t, []byte(b)) {
				respelledFound++
			}
			// a byte replaced, dropped or added, mostly in the block
			m := []byte(b)
			p := r.Intn(len(m))
			if i%2 == 0 {
				p = len(m) - 1 - r.Intn(min(len(m), 300))
			}
			switch r.Intn(3) {
			case 0:
				m[p] = special[r.Intn(len(special))]
			case 1:
				m = append(m[:p], m[p+1:]...)
			default:
				m = append(m[:p], append([]byte{special[r.Intn(len(special))]}, m[p:]...)...)
			}
			fileMarkCovers(t, m)
			mutated++
		}
	}
	// a block among random values in a message, and spliced into random
	// bodies anywhere
	for i := 0; i < 200*rounds; i++ {
		blk := respell(r, strings.NewReplacer("%U", "data:;base64,UEsDBA==", "%B", "UEsDBA==", "%M", "", "%P", "QUJD").Replace(gateShapes[r.Intn(len(gateShapes))].tmpl))
		var b []byte
		switch i % 3 {
		case 0:
			b = []byte(randWS(r) + `{"model":"m",` + randTopKey(r) + `:` + randTopValue(r, 1) + `,"messages":[` + randTopValue(r, 2) + randSep(r) +
				`{"role":"user","content":[` + randTopValue(r, 3) + randSep(r) + blk + randSep(r) + randTopValue(r, 3) + `]}` + randSep(r) + randTopValue(r, 2) + `]}`)
		case 1:
			b = randTopBody(r)
		default:
			b = randScanBody(r)
		}
		if i%3 > 0 {
			if r.Intn(2) == 0 {
				blk = `{"role":"user","content":[` + blk + `]}`
			}
			p := r.Intn(len(b) + 1)
			b = append(b[:p:p], append([]byte(blk), b[p:]...)...)
		}
		spliced++
		if fileMarkCovers(t, b) {
			splicedFound++
		}
	}
	// floors well under the rates seen (about 46% and 4%-6%; 4 rounds under
	// -short and -race), to catch a generator that stops making blocks
	if respelledFound < respelled/4 || splicedFound < spliced/40 {
		t.Fatalf("%d of %d respelled bodies and %d of %d random ones have a block: the generators have drifted", respelledFound, respelled, splicedFound, spliced)
	}
	// the corpora of the pipeline tests
	n, found := 0, 0
	var all []string
	all = append(all, handBodies(t)...)
	for _, size := range []int{1 << 10, 6 << 10} {
		all = append(all, blockBodies(t, size)...)
	}
	for _, b := range all {
		n++
		if fileMarkCovers(t, []byte(b)) {
			found++
		}
	}
	t.Logf("%d shapes in %d bodies; %d respelled (%d with a block), %d mutated, %d among random values (%d with a block); %d bodies of the pipeline tests (%d with a block)",
		len(gateShapes), len(corpus), respelled, respelledFound, mutated, spliced, splicedFound, n, found)
}

func FuzzFileMarkCoversAttachments(f *testing.F) {
	for _, g := range gateCorpusSmall() {
		f.Add([]byte(g.body))
	}
	f.Add([]byte(`{"messages":[{"content":[{"type":"\u0064ocument","source":{"type":"base64","data":""}}]}]}`))
	f.Add([]byte(`{"messages":[{"content":[{"type":"file","file":{"file_data":""}}]}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		fileMarkCovers(t, b)
	})
}

// TestPrepareEquivGate: the pipeline against the previous one on the shapes
// (prepare_equiv_test.go), on every path, in every configuration, with and
// without a session header. Among them are the bodies the gate now passes
// over: an attachment word or .docx" but no needle of mkFile.
func TestPrepareEquivGate(t *testing.T) {
	envs := newPrepEnvs(t)
	bodies := gateBodies(t)
	n, converted, skipped, opened := 0, 0, 0, 0
	for _, body := range bodies {
		b := []byte(body)
		g, f := oldMayHaveAttachments(b), fileMarkRE.Match(b)
		for _, env := range envs {
			for _, path := range prepPaths {
				for _, sess := range []string{"", "sess-1"} {
					o, ok := samePrepare(t, env, path, b, sess)
					if !ok {
						return
					}
					n++
					if o.counters[0]+o.counters[1] > 0 {
						converted++
					}
					if ep := routeEndpoint(path); (ep == epChat || ep == epMessages) && env.name != "docx off" {
						switch {
						case g && f:
							opened++
						case g:
							skipped++
						}
					}
				}
			}
		}
	}
	if converted < n/30 || skipped < n/40 || opened < n/10 {
		t.Fatalf("%d runs, %d with a conversion, %d where the gate opened, %d where it no longer opens: the corpus has drifted", n, converted, opened, skipped)
	}
	t.Logf("%d bodies, %d runs: %d with a conversion; with conversion on, the gate opened in %d and stayed shut in %d that the previous gate opened", len(bodies), n, converted, opened, skipped)
}

// claudeCodeBody: a messages request shaped like Claude Code's: a cached
// system prompt, tool definitions with JSON schemas, thinking, tool_use with
// file_path inputs, tool results as text and as images, and no file.
func claudeCodeBody(size int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"model":"claude-sonnet-4-5-20250929","max_tokens":32000,"stream":true,"thinking":{"type":"enabled","budget_tokens":4000},` +
		`"system":[{"type":"text","text":"You are Claude Code, a CLI for coding.","cache_control":{"type":"ephemeral"}}],` +
		`"tools":[{"name":"Read","description":"Reads a file from the local filesystem.","input_schema":{"type":"object","properties":{"file_path":{"type":"string","description":"The absolute path"},"offset":{"type":"number"},"limit":{"type":"number"}},"required":["file_path"],"additionalProperties":false,"$schema":"http://json-schema.org/draft-07/schema#"}},` +
		`{"name":"Edit","description":"Performs exact string replacements.","input_schema":{"type":"object","properties":{"file_path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean","default":false}},"required":["file_path","old_string","new_string"]}},` +
		`{"name":"Bash","description":"Runs a command.","input_schema":{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}}],` +
		`"metadata":{"user_id":"user_0123_account__session_4567"},"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>\nAs you answer, use this context.\n</system-reminder>"},{"type":"text","text":"fix the failing test"}]}`)
	png := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\x89PNG\r\n\x1a\n image bytes ", 40)))
	for i := 0; sb.Len() < size; i++ {
		id := "toolu_01" + itoa(i)
		sb.WriteString(`,{"role":"assistant","content":[{"type":"thinking","thinking":"` + benchText(benchProse, 400, i) + `","signature":"EqQBCkYIBxgCKkB` + itoa(i) + `"},` +
			`{"type":"text","text":"` + benchText(benchProse, 200, i+1) + `"},{"type":"tool_use","id":"` + id + `","name":"Read","input":{"file_path":"/src/walk/walk_` + itoa(i) + `.go","limit":200}}]}`)
		switch i % 7 {
		case 3: // a screenshot
			sb.WriteString(`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}]}]}`)
		case 5: // an edit, and the user typing
			sb.WriteString(`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"The file /src/walk/walk.go has been updated."},{"type":"text","text":"also look at the docs","cache_control":{"type":"ephemeral"}}]}`)
		default:
			sb.WriteString(`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"` + benchText(benchCode, 1500, i) + `"}]}`)
		}
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

// TestFileMarkQuiet: the bodies of the benchmarks and a Claude Code request
// hold no needle of mkFile, so the pass for the attachment words is not made
// on them; one with a PDF read through a tool does.
func TestFileMarkQuiet(t *testing.T) {
	cases := realBodies(64 << 10)
	cases = append(cases, benchCase{"claude code", "/v1/messages", epMessages, claudeCodeBody(256 << 10)})
	for _, c := range cases {
		if scanMarks(c.body, mkFile) != 0 || fileMarkRE.Match(c.body) {
			t.Errorf("%s: a needle of mkFile in a body without files", c.name)
		}
		ri := reqInfo{ep: c.ep, want: mkAttach | mkFile}
		if c.ep == epChat {
			ri.want |= mkParts
		}
		if err := scanRequest(c.body, &ri, ""); err != nil || ri.marks&(mkAttach|mkFile) != 0 {
			t.Errorf("%s: scanRequest %v, marks %07b", c.name, err, ri.marks)
		}
	}
	cc := claudeCodeBody(64 << 10)
	pdf := append(append([]byte(nil), cc[:len(cc)-2]...), `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQ="}}]}]}]}`...)
	if scanMarks(pdf, mkFile) == 0 {
		t.Error("a document block without a needle of mkFile")
	}
}
