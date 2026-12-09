package main

// prepareGenerate (proxy.go: scanRequest first, then the attachment gate on
// its marks, and a second scanRequest on a fresh reqInfo when conversion
// replaced the body) against prevPrepareGenerate (prepare_ref_test.go: the
// gate's own marker pass, conversion, then one scanRequest). For each body,
// path and configuration both run on identical buffers and must leave the
// same thing behind: the reqInfo (every field; the marker groups asked for
// and found differ only as mkFile makes them, see fileMarkDiff), the bytes
// that would go upstream and the state of the body buffer, the response when
// the request is answered before dispatch, the log entry, the counters and
// the log lines. So a request the attachment gate now passes over without
// the pass for the words (no needle of mkFile) ends exactly as it did when
// the gate opened and conversion found nothing.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type prepFunc func(s *server, w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint, bb *bodyBuf, le *logEntry) *reqInfo

func newPrepare(s *server, w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint, bb *bodyBuf, le *logEntry) *reqInfo {
	return s.prepareGenerate(w, r, ca, ep, bb, le)
}

// prepOutcome is everything prepare leaves behind that can be seen.
type prepOutcome struct {
	ri         *reqInfo
	body       []byte // bb.b afterwards: what dispatch sends
	room, cap  int    // the buffer around it (headroom left, whole buffer)
	bufs       int
	code       int
	respHeader http.Header
	resp       string
	le         logEntry
	counters   [5]uint64
	logs       string
}

var logStamp = regexp.MustCompile(`ts=\S+`)

func counters(s *server) [5]uint64 {
	st := s.stats
	return [5]uint64{st.docxConverted.Load(), st.docxFailed.Load(), st.imagesShrunk.Load(), st.imagesTrimmed.Load(), st.contextRejected.Load()}
}

func runPrepare(t testing.TB, h *harness, ca *clientAcct, fn prepFunc, path string, body []byte, sess string) prepOutcome {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("X-Request-Id", "rid-prep")
	if sess != "" {
		req.Header.Set("X-Session-Id", sess)
	}
	ep := routeEndpoint(path)
	bb, err := readBody(context.Background(), bytes.NewReader(body), int64(len(body)), 1<<30, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer bb.release()
	rec := httptest.NewRecorder()
	le := logEntry{ep: ep.String()}
	c0, l0 := counters(h.s), len(h.logs.String())
	ri := fn(h.s, rec, req, ca, ep, bb, &le)
	c1 := counters(h.s)
	var o prepOutcome
	o.ri, o.body, o.room, o.cap, o.bufs = ri, append([]byte(nil), bb.b...), bb.room, len(bb.whole), len(bb.bufs)
	o.code, o.respHeader, o.resp, o.le = rec.Code, rec.Header(), rec.Body.String(), le
	for i := range c1 {
		o.counters[i] = c1[i] - c0[i]
	}
	o.logs = logStamp.ReplaceAllString(h.logs.String()[l0:], "ts=")
	return o
}

func routeEndpoint(path string) endpoint {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return epMessages
	case strings.HasPrefix(path, "/responses"):
		return epResponses
	case strings.HasPrefix(path, "/embeddings"):
		return epEmbeddings
	}
	return epChat
}

var prepPaths = []string{"/chat/completions", "/v1/messages", "/responses", "/responses/compact", "/embeddings"}

// prepConfigs: the defaults (attachment conversion, part stripping and image
// fitting on), and each of those off, and the context check on.
var prepConfigs = []struct {
	name string
	mod  func(*Config)
}{
	{"default", nil},
	{"docx off", func(c *Config) { c.DocxText = false }},
	{"strip off", func(c *Config) { c.StripParts = false }},
	{"images off", func(c *Config) { c.ImageShrink, c.ImageTrim = false, false }},
	{"context check", func(c *Config) { c.ContextCheck = true }},
}

type prepEnv struct {
	name string
	h    *harness
	ca   *clientAcct
}

func newPrepEnvs(t *testing.T) []prepEnv {
	var envs []prepEnv
	for _, c := range prepConfigs {
		h := newHarness(t, []string{"gho_aaa"}, c.mod)
		ca := h.s.clients.get(h.tok)
		if err := h.s.ensureCatalog(context.Background(), ca); err != nil || !ca.cat.loaded() {
			t.Fatalf("%s: catalog: %v", c.name, err)
		}
		envs = append(envs, prepEnv{c.name, h, ca})
	}
	// One capture for all of them, in place of the shared hook of the
	// harnesses (logcapture_test.go): runPrepare reads the lines each call adds.
	lc := &logCapture{}
	logHookMu.Lock()
	logHook = func(b []byte) { lc.mu.Lock(); lc.buf.Write(b); lc.mu.Unlock() }
	logHookMu.Unlock()
	for _, e := range envs {
		e.h.logs = lc
	}
	return envs
}

// samePrepare runs both pipelines on body and compares what they leave.
func samePrepare(t testing.TB, env prepEnv, path string, body []byte, sess string) (prepOutcome, bool) {
	t.Helper()
	got := runPrepare(t, env.h, env.ca, newPrepare, path, body, sess)
	want := runPrepare(t, env.h, env.ca, prevPrepareGenerate, path, body, sess)
	if (got.ri == nil) != (want.ri == nil) {
		t.Errorf("%s %s on %q:\nreqInfo  %+v\nprevious %+v", env.name, path, clipBytes(body), got.ri, want.ri)
		return want, false
	}
	if got.ri != nil {
		ri := *got.ri
		if diff := fileMarkDiff(&ri, want.ri, body); diff != "" || !reflect.DeepEqual(ri, *want.ri) {
			t.Errorf("%s %s on %q: %s\nreqInfo  %+v\nprevious %+v", env.name, path, clipBytes(body), diff, got.ri, want.ri)
			return want, false
		}
	}
	ri := want.ri
	got.ri, want.ri = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s %s on %q:\noutcome  %+v\nprevious %+v", env.name, path, clipBytes(body), got, want)
		return want, false
	}
	want.ri = ri
	return want, true
}

// fileMarkDiff takes out of ri, the reqInfo prepareGenerate left, the one
// way it is meant to differ from prev, what the previous pipeline left on
// the same body, and reports anything else in that place. With attachment
// conversion on, the proxy now asks for mkFile with mkAttach (markers.go).
// Unless conversion replaced the body, after which neither is asked for,
// ri.want therefore holds mkFile as well, and the marks of the body hold
// mkFile where fileMarkRE finds it and mkAttach only where they do. The
// previous pipeline's marks are scanMarks of the body as it came: the gate's
// own pass, before conversion.
func fileMarkDiff(ri, prev *reqInfo, body []byte) string {
	if prev.want&mkAttach == 0 { // conversion off, or the body was converted
		return ""
	}
	if ri.want != prev.want|mkFile {
		return fmt.Sprintf("want %07b, previously %07b: mkFile must come with mkAttach", ri.want, prev.want)
	}
	exp := prev.marks | mkFile
	if !fileMarkRE.Match(body) {
		exp = prev.marks &^ mkAttach
	}
	if ri.marks != exp {
		return fmt.Sprintf("marks %07b, previously %07b, expected %07b", ri.marks, prev.marks, exp)
	}
	ri.want, ri.marks = prev.want, prev.marks
	return ""
}

// --- bodies ---

func chatFileBlock(name, mime, b64 string, escSlash bool) string {
	url := "data:" + mime + ";base64," + b64
	if escSlash {
		url = strings.ReplaceAll(url, "/", `\/`)
	}
	f := `"file_data":"` + url + `"`
	if name != "" {
		f = `"filename":"` + name + `",` + f
	}
	return `{"type":"file","file":{` + f + `}}`
}

func msgDocBlock(title, mime, b64 string) string {
	t := ""
	if title != "" {
		t = `"title":"` + title + `",`
	}
	m := ""
	if mime != "" {
		m = `"media_type":"` + mime + `",`
	}
	return `{"type":"document",` + t + `"source":{"type":"base64",` + m + `"data":"` + b64 + `"}}`
}

// prepFiles: base64 payloads: a real .docx, another one, a zip that is not
// a .docx, bytes that are no zip, an OLE header (a legacy .doc).
func prepFiles(t *testing.T) []string {
	ole := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, bytes.Repeat([]byte{0}, 64)...)
	return []string{
		base64.StdEncoding.EncodeToString(makeDocx(t, "quarterly numbers")),
		base64.StdEncoding.EncodeToString(makeDocx(t, "second file", `a "quoted" line`, "第二段")),
		base64.StdEncoding.EncodeToString(zipOf(t, map[string]string{"xl/workbook.xml": "<x/>"})),
		base64.StdEncoding.EncodeToString([]byte("PK\x03\x04word/ not really a zip")),
		base64.StdEncoding.EncodeToString(ole),
	}
}

// handBodies: the attachment cases of the proxy tests and their neighbours.
func handBodies(t *testing.T) []string {
	files := prepFiles(t)
	doc, doc2 := files[0], files[1]
	wide := base64.StdEncoding.EncodeToString(plainPNG(t, 8200, 8))
	var bs []string
	chat := func(model string, parts ...string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`
	}
	msgs := func(model string, blocks ...string) string {
		return `{"model":"` + model + `","max_tokens":10,"messages":[{"role":"user","content":[` + strings.Join(blocks, ",") + `]}]}`
	}
	text := `{"type":"text","text":"sum up"}`
	for _, f := range files {
		for _, mime := range []string{docxMime, "application/octet-stream", "application/zip", "", "application/pdf", "Application/Octet-Stream"} {
			bs = append(bs,
				chat("chat-m", text, chatFileBlock("q3.docx", mime, f, false)),
				chat("chat-m", text, chatFileBlock("", mime, f, true)),
				msgs("claude-sonnet-4.5", msgDocBlock("plan", mime, f), text),
				msgs("claude-sonnet-4-5-20250929", msgDocBlock("", mime, f)),
			)
		}
	}
	audio := `{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`
	image := `{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}`
	bs = append(bs,
		// convert, then strip the audio part and announce the image, from the new bytes
		chat("chat-m", chatFileBlock("plan.docx", "application/octet-stream", doc, false), audio, image, `{"type":"text","text":"hi"}`),
		// the conversion takes the only image marker away with the file block
		chat("chat-m", `{"type":"file","image_url":null,"file":{"filename":"plan.docx","file_data":"data:application/octet-stream;base64,`+doc+`"}}`, text),
		chat("chat-m", `{"type":"file","type":"image","file":{"filename":"x.docx","file_data":"data:`+docxMime+`;base64,`+doc+`"}}`, text),
		msgs("claude-sonnet-4.5", `{"type":"document","title":"a \"type\":\"image\"","source":{"type":"base64","media_type":"`+docxMime+`","data":"`+doc+`"}}`),
		// two files, the same file twice, a PDF next to one
		chat("chat-m", chatFileBlock("a.docx", docxMime, doc, false), chatFileBlock("b.docx", docxMime, doc2, false), chatFileBlock("a.docx", docxMime, doc, false)),
		msgs("claude-sonnet-4.5", msgDocBlock("plan", docxMime, doc), `{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}`, msgDocBlock("plan", docxMime, doc)),
		// each protocol's block on the other endpoint
		chat("chat-m", msgDocBlock("plan", docxMime, doc)),
		msgs("claude-sonnet-4.5", chatFileBlock("q3.docx", docxMime, doc, false)),
		// a file, and an image too wide for Claude
		chat("claude-sonnet-4.5", chatFileBlock("q3.docx", docxMime, doc, false), `{"type":"image_url","image_url":{"url":"data:image/png;base64,`+wide+`"}}`),
		msgs("claude-sonnet-4.5", msgDocBlock("plan", docxMime, doc), `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+wide+`"}}`),
		// edits next to a conversion: stop, tool_choice, a rename
		`{"model":"chat-m","stop":"END","tool_choice":"auto","messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}]}`,
		`{"model":"claude-sonnet-4-5-20250929","stop":"END","tool_choice":"auto","tools":[],"n":2,"max_tokens":7,"stream":true,"messages":[{"role":"assistant","content":"x"},{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}]}`,
		`{"model":"claude-sonnet-4.5","max_tokens":10,"metadata":{"user_id":"u1"},"system":"s","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"},`+msgDocBlock("plan", docxMime, doc)+`]}]}`,
		// over the context limit of gemini-x, before and after conversion
		chat("gemini-x", chatFileBlock("q3.docx", docxMime, doc, false), `{"type":"text","text":"`+strings.Repeat("long text ", 600)+`"}`),
		chat("gemini-x", chatFileBlock("q3.docx", docxMime, files[3], false)),
		// a model the endpoint does not serve; no model; an unknown one
		msgs("chat-m", msgDocBlock("plan", docxMime, doc)),
		chat("gpt-x", chatFileBlock("q3.docx", docxMime, doc, false)),
		`{"messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}]}`,
		chat("no-such-model", chatFileBlock("q3.docx", docxMime, doc, false)),
		// the markers without a block: the gate opens, nothing converts
		`{"model":"chat-m","messages":[{"role":"user","content":"see a.docx\" and application/zip"}]}`,
		`{"model":"chat-m","messages":[{"role":"user","content":"wordprocessingml"}]}`,
		`{"model":"claude-sonnet-4.5","max_tokens":1,"messages":[{"role":"user","content":"application/octet-stream"}]}`,
		`{"model":"claude-sonnet-4.5","max_tokens":1,"messages":[{"role":"user","content":"x"}],"a.docx":1}`,
		`{"model":"chat-m","messages":[{"role":"user","content":"x"}]}application/zip`,
		`{"model":"chat-m","messages":[{"role":"user","content":"x"}]} "b.docx"`,
		`{"model":"chat-m","messages":[{"role":"user","content":"the file type is \"image\", see image_url and a.docx"}]}`,
		`{"model":"emb","input":"a.docx\" application/zip"}`,
		`{"model":"emb","input":["wordprocessingml"]}`,
		`{"model":"gpt-x","input":[{"role":"user","content":[{"type":"input_file","filename":"a.docx","file_data":"data:`+docxMime+`;base64,`+doc+`"}]}]}`,
		`{"model":"gpt-x","input":"x.docx\""}`,
		// bodies the scan rejects, with a convertible block in them
		chat("chat-m", chatFileBlock("q3.docx", docxMime, doc, false))+`x`,
		`[`+chat("chat-m", chatFileBlock("q3.docx", docxMime, doc, false))+`]`,
		`{"model":"chat-m" "messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}]}`,
		`{"model":"chat-m","messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}],}`,
		`{"model":"chat-m","messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}]`,
		`{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":[`+msgDocBlock("plan", docxMime, doc)+`]}]`+strings.Repeat("]", 3)+`}`,
		`{"model":"chat-m","messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`]}]}}`,
		// malformed but accepted: unbalanced inside, trailing bytes after the object
		`{"model":"chat-m","messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`,]}]} trailing "image_url"`,
		`{"model":"chat-m","messages":[{"role":"user","content":[`+chatFileBlock("q3.docx", docxMime, doc, false)+`}]]}`,
		`{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":[`+msgDocBlock("plan", docxMime, doc)+` 1 2]}]}`,
		``, `{}`, `null`, `{"model":"chat-m"}`, `{"model":"chat-m","messages":[]}`,
	)
	return bs
}

// blockBodies: the bodies shaped like real traffic (markers_bench_test.go),
// each with a file block of either protocol in a last message.
func blockBodies(t *testing.T, size int) []string {
	files := prepFiles(t)
	var bs []string
	for i, c := range realBodies(size) {
		body := string(c.body)
		bs = append(bs, body)
		head := body[:len(body)-2] // the bodies end with the messages array and the object: ]}
		f := files[i%len(files)]
		for _, blk := range []string{chatFileBlock("q3.docx", docxMime, f, i%2 == 0), msgDocBlock("plan", "application/octet-stream", f)} {
			bs = append(bs, head+`,{"role":"user","content":[{"type":"text","text":"look"},`+blk+`]}]}`)
		}
	}
	return bs
}

func TestPrepareEquivHand(t *testing.T) {
	envs := newPrepEnvs(t)
	n, converted, convertedOn, answered := 0, 0, 0, 0
	for _, body := range handBodies(t) {
		for _, env := range envs {
			for _, path := range prepPaths {
				for _, sess := range []string{"", "sess-1"} {
					o, ok := samePrepare(t, env, path, []byte(body), sess)
					if !ok {
						return
					}
					n++
					if o.counters[0]+o.counters[1] > 0 {
						converted++
						if o.ri != nil {
							convertedOn++
						}
					}
					if o.ri == nil {
						answered++
					}
				}
			}
		}
	}
	if convertedOn < n/40 {
		t.Fatalf("%d runs, %d with a conversion that went on to dispatch: the corpus has drifted", n, convertedOn)
	}
	// the corpus must keep converting files, and keep requests that pass and
	// that fail (conversion runs on two of the five paths, in four of the
	// five configurations)
	if converted < n/20 || answered < n/10 || answered > n-n/10 {
		t.Fatalf("%d runs, %d with a conversion, %d answered before dispatch: the corpus has drifted", n, converted, answered)
	}
	t.Logf("%d bodies, %d runs, %d with a conversion (%d of them on to dispatch), %d answered before dispatch", len(handBodies(t)), n, converted, convertedOn, answered)
}

// TestPrepareEquivMutated: realistic bodies with file blocks, then with a
// byte inserted, deleted or replaced (mostly in or near the block), cut
// short, or with marker soup around it.
func TestPrepareEquivMutated(t *testing.T) {
	envs := newPrepEnvs(t)
	r := rand.New(rand.NewSource(20261209))
	const special = "[]{},\"\\: x1p"
	mut := 40
	if testing.Short() || raceEnabled {
		mut = 6
	}
	var bodies []string
	for _, size := range []int{1 << 10, 6 << 10} {
		for _, b := range blockBodies(t, size) {
			bodies = append(bodies, b)
			for i := 0; i < mut; i++ {
				m := []byte(b)
				p := r.Intn(len(m))
				if i%2 == 0 { // near the block, which sits at the end
					p = len(m) - 1 - r.Intn(min(len(m), 400))
				}
				switch r.Intn(5) {
				case 0:
					m[p] = special[r.Intn(len(special))]
				case 1:
					m = append(m[:p], m[p+1:]...)
				case 2:
					m = append(m[:p], append([]byte{special[r.Intn(len(special))]}, m[p:]...)...)
				case 3:
					m = m[:p]
				default:
					soup := randomMarkBody(r, 6)
					m = append(m[:p], append(soup, m[p:]...)...)
				}
				bodies = append(bodies, string(m))
			}
		}
	}
	n, converted, answered := 0, 0, 0
	for i, body := range bodies {
		env := envs[i%len(envs)]
		if i%7 == 0 {
			env = envs[0] // the defaults more often
		}
		for _, path := range prepPaths {
			o, ok := samePrepare(t, env, path, []byte(body), []string{"", "sess-1"}[i%2])
			if !ok {
				return
			}
			n++
			if o.counters[0]+o.counters[1] > 0 {
				converted++
			}
			if o.ri == nil {
				answered++
			}
		}
	}
	if converted < n/50 || answered < n/10 || answered > n-n/10 {
		t.Fatalf("%d runs, %d with a conversion, %d answered before dispatch: the corpus has drifted", n, converted, answered)
	}
	t.Logf("%d bodies, %d runs, %d with a conversion, %d answered before dispatch", len(bodies), n, converted, answered)
}

// TestPrepareEquivRandom: the random bodies of the marker tests, with a file
// block spliced in at a random place now and then.
func TestPrepareEquivRandom(t *testing.T) {
	envs := newPrepEnvs(t)
	files := prepFiles(t)
	r := rand.New(rand.NewSource(7))
	n := rounds(4000)
	runs, converted, gated := 0, 0, 0
	for i := 0; i < n; i++ {
		var b []byte
		switch i % 3 {
		case 0:
			b = randTopBody(r)
		case 1:
			b = randScanBody(r)
		default:
			soup := string(randomMarkBody(r, 1+r.Intn(10)))
			b = []byte(`{"model":"chat-m","messages":[{"role":"user","content":"` + strings.ReplaceAll(strings.ReplaceAll(soup, `\`, `\\`), `"`, `\"`) + `"}]}`)
		}
		if i%2 == 0 {
			f := files[r.Intn(len(files))]
			blk := []string{chatFileBlock("q.docx", docxMime, f, false), msgDocBlock("d", "", f),
				`{"role":"user","content":[` + chatFileBlock("", "application/zip", f, true) + `]}`,
				`{"role":"user","content":[` + msgDocBlock("d", docxMime, f) + `]}`}[r.Intn(4)]
			p := r.Intn(len(b) + 1)
			b = append(b[:p:p], append([]byte(blk), b[p:]...)...)
		}
		env := envs[r.Intn(len(envs))]
		if scanMarks(b, mkAttach) != 0 {
			gated++
		}
		for _, path := range prepPaths {
			o, ok := samePrepare(t, env, path, b, "")
			if !ok {
				return
			}
			runs++
			if o.counters[0]+o.counters[1] > 0 {
				converted++
			}
		}
	}
	t.Logf("%d bodies (%d with an attachment marker), %d runs, %d with a conversion", n, gated, runs, converted)
}

// TestPrepareThroughProxy: prepareGenerate is what ServeHTTP runs before
// dispatch: on the hand corpus and the block shapes of attachgate_test.go,
// the body upstream receives and its X-Initiator
// and Copilot-Vision-Request headers are those of the previous pipeline, and
// a request answered before dispatch gets the previous pipeline's answer.
func TestPrepareThroughProxy(t *testing.T) {
	envs := newPrepEnvs(t)
	n := 0
	bodies := append(handBodies(t), gateBodies(t)...)
	for _, env := range envs[:2] { // conversion on and off
		h := env.h
		for _, body := range bodies {
			for _, path := range prepPaths {
				want := runPrepare(t, h, env.ca, prevPrepareGenerate, path, []byte(body), "")
				before := len(h.f.requests(""))
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+h.tok)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Request-Id", "rid-prep")
				rec := httptest.NewRecorder()
				h.s.ServeHTTP(rec, req)
				ups := h.f.requests("")
				if want.ri == nil {
					if len(ups) != before || rec.Code != want.code || rec.Body.String() != want.resp {
						t.Fatalf("%s %s on %q: %d %s, previously %d %s", env.name, path, clipBytes([]byte(body)), rec.Code, rec.Body.String(), want.code, want.resp)
					}
					n++
					continue
				}
				if len(ups) == before { // dispatch answered (a model the catalog does not have)
					if rec.Code != 404 {
						t.Fatalf("%s %s on %q: no upstream request, status %d", env.name, path, clipBytes([]byte(body)), rec.Code)
					}
					continue
				}
				up := ups[len(ups)-1]
				vision := ""
				if want.ri.vision {
					vision = "true"
				}
				if !bytes.Equal(up.body, want.body) || up.header.Get("X-Initiator") != want.ri.initiator || up.header.Get("Copilot-Vision-Request") != vision {
					t.Fatalf("%s %s on %q:\nupstream %q %v\nprevious %q %+v", env.name, path, clipBytes([]byte(body)), clipBytes(up.body), up.header, clipBytes(want.body), want.ri)
				}
				n++
			}
		}
	}
	t.Logf("%d requests", n)
}
