package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// --- context errors ---

const ctxErr = `{"error":{"message":"prompt token count of 180009 exceeds the limit of 64000","code":"model_max_prompt_tokens_exceeded"}}`

func TestContextErrorsRewritten(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("gho_aaa", reply{status: 400, body: ctxErr})
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"x"}]}`, nil)
	if resp.StatusCode != 400 || !strings.Contains(out, `"code":"context_length_exceeded"`) || !strings.Contains(out, "maximum context length is 64000") {
		t.Fatalf("chat: %s", out)
	}
	h.f.push("gho_aaa", reply{status: 400, body: ctxErr})
	_, out = h.do(t, "/v1/messages", `{"model":"claude-sonnet-4.5","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	if !strings.Contains(out, "prompt is too long: 180009 tokens > 64000 maximum") || !strings.Contains(out, `"type":"error"`) {
		t.Fatalf("messages: %s", out)
	}
	h.f.push("gho_aaa", reply{status: 400, body: ctxErr})
	_, out = gdo(t, h, "/v1beta/models/gemini-x:generateContent", `{"contents":[{"parts":[{"text":"x"}]}]}`, nil)
	if !strings.Contains(out, "The input token count (180009) exceeds the maximum number of tokens allowed (64000).") || !strings.Contains(out, "INVALID_ARGUMENT") {
		t.Fatalf("gemini: %s", out)
	}

	off := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ContextErrors = false })
	off.f.push("gho_aaa", reply{status: 400, body: ctxErr})
	_, out = off.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"x"}]}`, nil)
	if out != ctxErr {
		t.Fatalf("disabled: %s", out)
	}
}

func TestContextPrecheck(t *testing.T) {
	t.Parallel()
	big := `{"contents":[{"parts":[{"text":"` + strings.Repeat("word ", 2000) + `"}]}]}`
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ContextCheck = true })
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", big, nil)
	if resp.StatusCode != 400 || !strings.Contains(out, "(about ") || len(h.f.requests("/chat/completions")) != 0 {
		t.Fatalf("precheck: %d %s", resp.StatusCode, out)
	}
	if resp, _ := gdo(t, h, "/v1beta/models/gemini-x:generateContent", `{"contents":[{"parts":[{"text":"hi"}]}]}`, nil); resp.StatusCode != 200 {
		t.Fatal("small request rejected")
	}
	off := newHarness(t, []string{"gho_aaa"}, nil)
	if resp, _ := gdo(t, off, "/v1beta/models/gemini-x:generateContent", big, nil); resp.StatusCode != 200 {
		t.Fatal("precheck must be off by default")
	}
}

// --- docx ---

func makeDocx(t *testing.T, paras ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	var x strings.Builder
	x.WriteString(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	for _, p := range paras {
		x.WriteString(`<w:p><w:r><w:t>` + p + `</w:t></w:r></w:p>`)
	}
	x.WriteString(`<w:tbl><w:tr><w:tc><w:p><w:r><w:t>A1</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>B1</w:t></w:r></w:p></w:tc></w:tr></w:tbl>`)
	x.WriteString(`</w:body></w:document>`)
	w.Write([]byte(x.String()))
	zw.Close()
	return buf.Bytes()
}

func TestDocxText(t *testing.T) {
	text, cut, err := docxText(makeDocx(t, "Hello &amp; welcome", "第二段"))
	if err != nil || cut || !strings.Contains(text, "Hello & welcome\n第二段") || !strings.Contains(text, "A1") || !strings.Contains(text, "B1") {
		t.Fatalf("%q %v", text, err)
	}
	if _, _, err := docxText([]byte("not a zip")); err == nil {
		t.Fatal("expected error")
	}
	h := newHarness(t, []string{"gho_aaa"}, nil)
	data := base64.StdEncoding.EncodeToString(makeDocx(t, "contract terms"))
	body := `{"contents":[{"parts":[{"text":"summarise"},{"inlineData":{"mimeType":"` + docxMime + `","data":"` + data + `","displayName":"c.docx"}}]}]}`
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := string(h.f.requests("/chat/completions")[0].body)
	if !strings.Contains(up, "contract terms") || !strings.Contains(up, "Word document c.docx") {
		t.Fatalf("upstream: %s", up)
	}
	// octet-stream docx is sniffed; disabled -> placeholder
	off := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.DocxText = false })
	gdo(t, off, "/v1beta/models/gemini-x:generateContent", body, nil)
	if up := string(off.f.requests("/chat/completions")[0].body); strings.Contains(up, "contract terms") {
		t.Fatal("docx converted while disabled")
	}
}

// --- downloads ---

func TestPublicIPAndFetchGuard(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "192.168.0.1", "172.16.5.5", "169.254.169.254", "100.64.1.1", "0.0.0.0", "::1", "fe80::1", "fc00::1", "::ffff:127.0.0.1"} {
		if publicIP(net.ParseIP(s)) {
			t.Errorf("%s must not be public", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "140.82.112.3", "2606:4700::1111"} {
		if !publicIP(net.ParseIP(s)) {
			t.Errorf("%s must be public", s)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("secret")) }))
	defer srv.Close()
	if _, _, err := fetchURL(context.Background(), srv.URL+"/x", 1<<20, nil); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("loopback fetch must be refused: %v", err)
	}
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.FetchURLs = true })
	body := `{"contents":[{"parts":[{"text":"see"},{"fileData":{"mimeType":"image/png","fileUri":"` + srv.URL + `/a.png?sig=SECRET"}}]}]}`
	gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	up := string(h.f.requests("/chat/completions")[0].body)
	if !strings.Contains(up, "could not be downloaded") || strings.Contains(up, "SECRET") || strings.Contains(up, "secret") {
		t.Fatalf("upstream: %s", up)
	}
	// the reason, not the dial error naming the address the host resolved to
	if !strings.Contains(up, "could not be downloaded: address not allowed") || strings.Contains(up, "dial tcp") {
		t.Fatalf("upstream: %s", up)
	}
	if strings.Contains(h.logs.String(), "SECRET") {
		t.Fatal("signed query leaked into logs")
	}
}

func TestSniffMime(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n0000")
	if m := sniffMime(png, "", "application/octet-stream", "https://x/y"); m != "image/png" {
		t.Fatal(m)
	}
	if m := sniffMime([]byte("hello"), "image/png", "", "https://x/y.png"); strings.HasPrefix(m, "image/") {
		t.Fatalf("unconfirmed image type: %s", m)
	}
	if m := sniffMime([]byte("a,b\n1,2"), "", "text/csv", "https://x/y"); m != "text/csv" {
		t.Fatal(m)
	}
	if m := sniffMime(makeDocx(t, "x"), "", "", "https://x/report.docx"); m != docxMime {
		t.Fatal(m)
	}
}

// --- video ---

func TestVideoSheets(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !looksLikeMediaScript([]byte("#EXTM3U\n#EXT-X-VERSION:3\nhttp://x/a.ts")) || !looksLikeMediaScript([]byte("plain text")) {
		t.Fatal("media script not detected")
	}
	dir := t.TempDir()
	vid := filepath.Join(dir, "v.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10", "-t", "20", "-pix_fmt", "yuv420p", vid).CombinedOutput(); err != nil {
		t.Skipf("cannot make test video: %v %s", err, out)
	}
	data, _ := os.ReadFile(vid)
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.VideoFrames = true; c.VideoSheets = 2 })
	parts, err := h.s.videoSheets(context.Background(), data, "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	// 20 s, 2 sheets of 16 -> one frame every 0.625 s, 2 images
	if len(parts) != 3 || !parts[1].img || !strings.Contains(string(parts[0].text), "2 contact sheet(s)") {
		t.Fatalf("%d parts: %s", len(parts), parts[0].text)
	}
	body := `{"contents":[{"parts":[{"text":"what happens?"},{"inlineData":{"mimeType":"video/mp4","data":"` + base64.StdEncoding.EncodeToString(data) + `"}}]}]}`
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := string(h.f.requests("/chat/completions")[0].body)
	if strings.Count(up, "data:image/jpeg;base64,") != 2 || !strings.Contains(up, "contact sheet") {
		t.Fatalf("upstream has no sheets")
	}
	if h.s.stats.videoConverted.Load() != 1 {
		t.Fatal("stats")
	}
}

// TestVideoSheetsLimitedRange: limited-range, 4:4:4 and 10-bit sources all
// give full-range 4:2:0 sheets. Without the format pin and -strict unofficial,
// ffmpeg 8's mjpeg encoder refuses frames tagged limited range.
func TestVideoSheetsLimitedRange(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	s := mediaServer(t, func(c *Config) { c.VideoFrames = true; c.VideoSheets = 1 })
	for _, tc := range []struct{ name, codec, pixFmt string }{
		{"420", "libx264", "yuv420p"},
		{"444", "libx264", "yuv444p"},
		{"10bit", "libx265", "yuv420p10le"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vid := filepath.Join(t.TempDir(), "v.mp4")
			args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10", "-t", "3",
				"-c:v", tc.codec, "-pix_fmt", tc.pixFmt, "-color_range", "tv"}
			if tc.codec == "libx265" {
				args = append(args, "-x265-params", "log-level=error")
			}
			if out, err := exec.Command("ffmpeg", append(args, vid)...).CombinedOutput(); err != nil {
				t.Skipf("cannot make test video: %v %s", err, out)
			}
			data, _ := os.ReadFile(vid)
			parts, err := s.videoSheets(context.Background(), data, "video/mp4")
			if err != nil {
				t.Fatal(err)
			}
			if len(parts) != 2 || !parts[1].img {
				t.Fatalf("%d parts", len(parts))
			}
			raw, _ := base64.StdEncoding.DecodeString(string(parts[1].data))
			img, err := jpeg.Decode(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if yc, ok := img.(*image.YCbCr); !ok || yc.SubsampleRatio != image.YCbCrSubsampleRatio420 {
				t.Fatalf("sheet is %T, want 4:2:0", img)
			}
			if _, err := exec.LookPath("ffprobe"); err != nil {
				return
			}
			f := filepath.Join(t.TempDir(), "s.jpg")
			os.WriteFile(f, raw, 0o600)
			out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=color_range", "-of", "default=noprint_wrappers=1:nokey=1", f).Output()
			if err != nil || strings.TrimSpace(string(out)) != "pc" {
				t.Fatalf("sheet range %q %v, want pc", out, err)
			}
		})
	}
}

// --- web search ---

const searchResp = `{"output":[{"type":"web_search_call"},{"type":"message","content":[{"type":"output_text","text":"Go 1.27 is the latest release.","annotations":[{"type":"url_citation","url":"https://go.dev/doc/devel/release","title":"Release History"}]}]}],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}`

func sse(lines ...string) reply {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("data: " + l + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{b.String()}}
}

func searchRound1(name string) reply {
	return sse(`{"id":"c1","model":"gemini-x","choices":[{"index":0,"delta":{"content":"Let me look. "}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_opaque":"SIGA","tool_calls":[{"index":0,"id":"call_s1","function":{"name":"`+name+`","arguments":"{\"query\":\"latest go\"}"}}]}}]}`,
		`{"choices":[{"index":0,"finish_reason":"tool_calls","delta":{}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
}

func searchRound2() reply {
	return sse(`{"choices":[{"index":0,"delta":{"content":"It is Go 1.27."}}]}`,
		`{"choices":[{"index":0,"finish_reason":"stop","delta":{}}],"usage":{"prompt_tokens":50,"completion_tokens":7}}`)
}

func TestWebSearchStream(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
	h.f.push("gho_aaa", searchRound1("web_search"), reply{status: 200, body: searchResp}, searchRound2())
	body := `{"contents":[{"role":"user","parts":[{"text":"latest Go?"}]}],"tools":[{"googleSearch":{}}]}`
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:streamGenerateContent?alt=sse", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if strings.Contains(out, "functionCall") || strings.Contains(out, "web_search\"") {
		t.Fatalf("hidden call leaked: %s", out)
	}
	evs := sseEvents(t, out)
	last := evs[len(evs)-1]
	cand := last["candidates"].([]any)[0].(map[string]any)
	gm, _ := cand["groundingMetadata"].(map[string]any)
	if gm == nil || gm["webSearchQueries"].([]any)[0] != "latest go" {
		t.Fatalf("grounding: %s", out)
	}
	um := last["usageMetadata"].(map[string]any)
	if um["promptTokenCount"] != 180.0 || um["candidatesTokenCount"] != 12.0 { // 10+120+50, 5+7
		t.Fatalf("usage: %v", um)
	}
	if !strings.Contains(out, "Let me look. ") || !strings.Contains(out, "It is Go 1.27.") {
		t.Fatalf("text: %s", out)
	}
	chats := h.f.requests("/chat/completions")
	if len(chats) != 2 {
		t.Fatalf("chat requests: %d", len(chats))
	}
	var first map[string]any
	json.Unmarshal(chats[0].body, &first)
	if !strings.Contains(string(chats[0].body), `"name":"web_search"`) || first["stream"] != true {
		t.Fatalf("round 1: %s", chats[0].body)
	}
	r2 := string(chats[1].body)
	if !json.Valid(chats[1].body) || !strings.Contains(r2, `"tool_call_id":"call_s1"`) || !strings.Contains(r2, `"reasoning_opaque":"SIGA"`) ||
		!strings.Contains(r2, `Go 1.27 is the latest release.`) || !strings.Contains(r2, `"content":"Let me look. "`) {
		t.Fatalf("round 2 body: %s", r2)
	}
	if chats[1].header.Get("X-Initiator") != "agent" {
		t.Fatal("follow-up must be an agent turn")
	}
	sr := h.f.requests("/responses")
	if len(sr) != 1 || !strings.Contains(string(sr[0].body), `"web_search"`) || !strings.Contains(string(sr[0].body), "gpt-6-luna") {
		t.Fatalf("search request: %v", sr)
	}
	if !strings.Contains(h.logs.String(), "searches=1") {
		t.Fatal("access log")
	}
}

func TestWebSearchCollectAndLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true; c.SearchRounds = 1 })
	// round 2 asks to search again past the limit: that call is dropped
	again := sse(`{"choices":[{"index":0,"delta":{"content":"Answer.","tool_calls":[{"index":0,"id":"call_s2","function":{"name":"comet_web_search","arguments":"{\"query\":\"more\"}"}}]}}]}`,
		`{"choices":[{"index":0,"finish_reason":"tool_calls","delta":{}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	h.f.push("gho_aaa", searchRound1("comet_web_search"), reply{status: 200, body: searchResp}, again)
	body := `{"contents":[{"role":"user","parts":[{"text":"latest Go?"}]}],"tools":[{"google_search":{}},{"functionDeclarations":[{"name":"web_search"}]}]}`
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not one JSON object: %s", out)
	}
	_ = m
	// the client's own web_search kept its name; ours was renamed
	first := string(h.f.requests("/chat/completions")[0].body)
	if !strings.Contains(first, `"name":"comet_web_search"`) || !strings.Contains(first, `"name":"web_search"`) {
		t.Fatalf("names: %s", first)
	}
	if strings.Contains(out, "functionCall") {
		t.Fatalf("call past the limit leaked: %s", out)
	}
	if !strings.Contains(out, `"text":"Let me look. Answer."`) {
		t.Fatalf("collected text: %s", out)
	}
	r2 := string(h.f.requests("/chat/completions")[1].body)
	if !strings.Contains(r2, "Search limit reached") {
		t.Fatal("last-round note")
	}
}

func TestWebSearchOffAndClientCalls(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	resp, _ := gdo(t, h, "/v1beta/models/gemini-x:generateContent", `{"contents":[{"parts":[{"text":"x"}]}],"tools":[{"googleSearch":{}}]}`, nil)
	if resp.StatusCode != 400 {
		t.Fatal("googleSearch must be rejected while search is off")
	}
	resp, _ = h.do(t, "/v1/alpha/search", `{"commands":{"search_query":[{"q":"x"}]}}`, nil)
	if resp.StatusCode != 404 {
		t.Fatal("alpha search must be off")
	}
	// search on, model calls a client function: passed to the client, no search
	on := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
	on.f.push("gho_aaa", sse(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c9","function":{"name":"get","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"finish_reason":"tool_calls","delta":{}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	_, out := gdo(t, on, "/v1beta/models/gemini-x:generateContent", `{"contents":[{"parts":[{"text":"x"}]}],"tools":[{"googleSearch":{}},{"functionDeclarations":[{"name":"get"}]}]}`, nil)
	if !strings.Contains(out, `"functionCall":{"name":"get"`) || len(on.f.requests("/responses")) != 0 {
		t.Fatalf("%s", out)
	}
}

// A web search round answered with JSON comet cannot read ends a JSON-array
// stream with one error element and one ']', in the first round as in a
// later one, whose array is already open.
func TestSearchUnreadableRoundArray(t *testing.T) {
	for _, later := range []bool{false, true} {
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
		bad := reply{status: 200, body: "not json"}
		if later {
			h.f.push("gho_aaa", searchRound1("web_search"), reply{status: 200, body: searchResp}, bad)
		} else {
			h.f.push("gho_aaa", bad)
		}
		body := `{"contents":[{"role":"user","parts":[{"text":"latest Go?"}]}],"tools":[{"googleSearch":{}}]}`
		resp, out := gdo(t, h, "/v1beta/models/gemini-x:streamGenerateContent", body, nil)
		var arr []map[string]any
		if err := json.Unmarshal([]byte(out), &arr); err != nil || resp.StatusCode != 200 {
			t.Fatalf("later round %v: %d, not a JSON array (%v): %q", later, resp.StatusCode, err, out)
		}
		if e, _ := arr[len(arr)-1]["error"].(map[string]any); e == nil || e["code"] != 502.0 {
			t.Fatalf("later round %v: last element %v", later, arr[len(arr)-1])
		}
		if later && (len(arr) < 2 || !strings.Contains(out, "Let me look. ")) {
			t.Fatalf("the first round is lost: %q", out)
		}
	}
}

func TestAlphaSearch(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.WebSearch = true })
	h.f.push("gho_aaa", reply{status: 200, body: searchResp})
	resp, out := h.do(t, "/v1/alpha/search", `{"id":"sess1","model":"gpt-5","commands":{"search_query":[{"q":"latest go"}]},"settings":{"search_context_size":"medium"}}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(out, `"output":"Go 1.27 is the latest release."`) || !strings.Contains(out, `"ref_id":"turn0search0"`) {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	sr := string(h.f.requests("/responses")[0].body)
	if !strings.Contains(sr, `"search_context_size":"medium"`) || !strings.Contains(sr, "latest go") {
		t.Fatalf("%s", sr)
	}
}

// --- log rotation ---

func TestRotFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "comet.log")
	r, err := openRotFile(p, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("x", 39) + "\n")
	for i := 0; i < 20; i++ {
		r.Write(line)
	}
	files, _ := filepath.Glob(p + "*")
	if len(files) != 3 {
		t.Fatalf("files: %v", files)
	}
	for _, f := range files {
		if st, _ := os.Stat(f); st.Size() > 100 {
			t.Fatalf("%s is %d bytes", f, st.Size())
		}
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Fatal("kept more than LogMaxFiles")
	}
	os.Remove(p)
	r.reopen()
	r.Write(line)
	if st, _ := os.Stat(p); st == nil || st.Size() != 40 {
		t.Fatal("reopen")
	}
}

func TestDocxChatAndMessages(t *testing.T) {
	doc := base64.StdEncoding.EncodeToString(makeDocx(t, "quarterly numbers"))
	h := newHarness(t, []string{"gho_aaa"}, nil)

	// chat: file part with a data URL (slashes escaped, as some encoders do)
	escaped := strings.ReplaceAll("data:"+docxMime+";base64,"+doc, "/", `\/`)
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":[{"type":"text","text":"sum up"},`+
		`{"type":"file","file":{"filename":"q3.docx","file_data":"`+escaped+`"}}]}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := h.f.requests("/chat/completions")[0].body
	var m map[string]any
	if err := json.Unmarshal(up, &m); err != nil {
		t.Fatalf("invalid upstream body: %s", up)
	}
	parts := m["messages"].([]any)[0].(map[string]any)["content"].([]any)
	p1 := parts[1].(map[string]any)
	if len(parts) != 2 || p1["type"] != "text" || !strings.Contains(p1["text"].(string), "[Word document q3.docx") || !strings.Contains(p1["text"].(string), "quarterly numbers") {
		t.Fatalf("chat parts: %v", parts)
	}

	// messages: base64 document block; a PDF next to it is left alone
	body := `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":[` +
		`{"type":"document","title":"plan","source":{"type":"base64","media_type":"` + docxMime + `","data":"` + doc + `"}},` +
		`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}},` +
		`{"type":"text","text":"what is this?"}]}]}`
	resp, out = h.do(t, "/v1/messages", body, map[string]string{"anthropic-version": "2023-06-01"})
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up = h.f.requests("/v1/messages")[0].body
	if !json.Valid(up) || !strings.Contains(string(up), `{"type":"text","text":"[Word document plan, converted`) ||
		!strings.Contains(string(up), "quarterly numbers") || !strings.Contains(string(up), `"media_type":"application/pdf"`) || strings.Contains(string(up), doc) {
		t.Fatalf("messages body: %s", up)
	}
	if h.s.stats.docxConverted.Load() != 2 {
		t.Fatalf("stats: %d", h.s.stats.docxConverted.Load())
	}

	// a body without attachments is forwarded byte for byte
	plain := `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	h.do(t, "/v1/messages", plain, nil)
	if got := h.f.requests("/v1/messages")[1].body; string(got) != plain {
		t.Fatalf("plain body changed: %s", got)
	}

	// broken docx: a note, not a failed request
	bad := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04word/ not really a zip"))
	h.do(t, "/v1/messages", `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"`+docxMime+`","data":"`+bad+`"}}]}]}`, nil)
	if got := string(h.f.requests("/v1/messages")[2].body); !strings.Contains(got, "could not be read") {
		t.Fatalf("broken docx: %s", got)
	}

	// disabled: messages untouched, chat falls back to the strip placeholder
	off := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.DocxText = false })
	off.do(t, "/v1/messages", body, nil)
	if got := string(off.f.requests("/v1/messages")[0].body); got != body {
		t.Fatal("messages changed while disabled")
	}
	off.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:`+docxMime+`;base64,`+doc+`"}}]}]}`, nil)
	if got := string(off.f.requests("/chat/completions")[0].body); strings.Contains(got, "quarterly") || !strings.Contains(got, "unsupported content omitted") {
		t.Fatalf("chat while disabled: %s", got)
	}
}

func TestParseDataURL(t *testing.T) {
	if m, p, ok := parseDataURL("data:Application/PDF;base64,QUJD"); !ok || m != "application/pdf" || p != "QUJD" {
		t.Fatal(m, p, ok)
	}
	for _, s := range []string{"data:text/plain,hello", "https://x/y", "data:;base64", ""} {
		if _, _, ok := parseDataURL(s); ok {
			t.Fatalf("%q accepted", s)
		}
	}
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

// The main part is not always word/document.xml: follow _rels/.rels, then
// [Content_Types].xml, then a lone word/document*.xml; tolerate backslashes and case.
func TestDocxMainPartElsewhere(t *testing.T) {
	doc := `<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>found me</w:t></w:r></w:p></w:body></w:document>`
	decoy := `<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>decoy</w:t></w:r></w:p></w:body></w:document>`
	for name, files := range map[string]map[string]string{
		"rels": {
			"_rels/.rels":         `<Relationships><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document2.xml"/></Relationships>`,
			"word/document2.xml":  doc,
			"word/document3.xml":  decoy,
			"[Content_Types].xml": `<Types/>`,
		},
		"rels_leading_slash": {
			"_rels/.rels":   `<Relationships><Relationship Type="http://purl.oclc.org/ooxml/officeDocument/relationships/officeDocument" Target="/word/main.xml"/></Relationships>`,
			"word/main.xml": doc,
		},
		"content_types": {
			"[Content_Types].xml": `<Types><Override PartName="/word/document2.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
			"word/document2.xml":  doc,
			"word/document3.xml":  decoy,
		},
		"backslash_case":  {`Word\Document.xml`: doc},
		"lone_document_n": {"word/document2.xml": doc, "word/styles.xml": "<x/>"},
	} {
		got, _, err := docxText(zipOf(t, files))
		if err != nil || got != "found me" {
			t.Errorf("%s: got %q err=%v", name, got, err)
		}
	}
	if _, _, err := docxText(zipOf(t, map[string]string{"word/document2.xml": doc, "word/document3.xml": decoy})); err != errDocxNoBody {
		t.Errorf("ambiguous: err=%v", err)
	}
	if _, _, err := docxText(zipOf(t, map[string]string{"xl/workbook.xml": "<x/>"})); err != errDocxNoBody {
		t.Errorf("xlsx: err=%v", err)
	}
}

// An unreadable Word file is logged with its size and signature, never its content.
func TestDocxFailureLogged(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	ole := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, []byte("secret text")...)
	data := "data:" + docxMime + ";base64," + base64.StdEncoding.EncodeToString(ole)
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":[`+
		`{"type":"file","file":{"filename":"old.docx","file_data":"`+data+`"}}]}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	h.logs.mu.Lock()
	logs := h.logs.buf.String()
	h.logs.mu.Unlock()
	if !strings.Contains(logs, "Word document conversion failed") || !strings.Contains(logs, "D0CF11E0A1B11AE1") ||
		!strings.Contains(logs, "bytes=19") || strings.Contains(logs, "secret") {
		t.Fatalf("log: %s", logs)
	}
}

// Review follow-ups: lookup order, duplicates, OPC targets, content types.
func TestDocxMainPartEdgeCases(t *testing.T) {
	doc := `<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>found me</w:t></w:r></w:p></w:body></w:document>`
	decoy := `<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>decoy</w:t></w:r></w:p></w:body></w:document>`
	rel := func(target string) string {
		return `<Relationships><Relationship Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="` + target + `"/></Relationships>`
	}
	for name, files := range map[string]map[string]string{
		"rels_beats_document_xml": {"_rels/.rels": rel("word/real.xml"), "word/real.xml": doc, "word/document.xml": decoy},
		"dot_slash_target":        {"_rels/.rels": rel("./word/main.xml"), "word/main.xml": doc},
		"dotdot_target":           {"_rels/.rels": rel("word/../word/main.xml"), "word/main.xml": doc},
		"percent_target":          {"_rels/.rels": rel("word/my%20doc.xml"), "word/my doc.xml": doc},
		"macro_enabled": {
			"[Content_Types].xml": `<Types><Override PartName="/word/main.xml" ContentType="application/vnd.ms-word.document.macroEnabled.main+xml"/></Types>`,
			"word/main.xml":       doc,
		},
		"template": {
			"[Content_Types].xml": `<Types><Override PartName="/word/main.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.template.main+xml"/></Types>`,
			"word/main.xml":       doc,
		},
	} {
		got, _, err := docxText(zipOf(t, files))
		if err != nil || got != "found me" {
			t.Errorf("%s: got %q err=%v", name, got, err)
		}
	}
	// the exact name wins over a normalized look-alike written later
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{{"word/document.xml", doc}, {"WORD/Document.XML", decoy}, {"word/document.xml", decoy}} {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Store})
		w.Write([]byte(f.body))
	}
	zw.Close()
	if got, _, err := docxText(buf.Bytes()); err != nil || got != "found me" {
		t.Errorf("shadowed: got %q err=%v", got, err)
	}
	// a lone word/documentation-notes.xml is not a main part
	if _, _, err := docxText(zipOf(t, map[string]string{"word/documentation-notes.xml": doc})); err != errDocxNoBody {
		t.Errorf("loose prefix: err=%v", err)
	}
}

// Malformed XML: the log and the note carry a fixed reason, never names from the file, and stay short.
func TestDocxBadXMLNotEchoed(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	marker := "Patient_John_Doe_" + strings.Repeat("A", 200000)
	bad := zipOf(t, map[string]string{"word/document.xml": `<` + marker + `></b>`})
	data := "data:" + docxMime + ";base64," + base64.StdEncoding.EncodeToString(bad)
	resp, out := h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":[`+
		`{"type":"file","file":{"filename":"x.docx","file_data":"`+data+`"}}]}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	h.logs.mu.Lock()
	logs := h.logs.buf.String()
	h.logs.mu.Unlock()
	up := string(h.f.requests("/chat/completions")[0].body)
	if strings.Contains(logs, "Patient_John_Doe") || strings.Contains(up, "Patient_John_Doe") {
		t.Fatal("document content echoed into the log or the note")
	}
	if !strings.Contains(logs, "the document XML is malformed") || len(logs) > 4096 {
		t.Fatalf("log (%d bytes): %.300s", len(logs), logs)
	}
	if !strings.Contains(up, "could not be read: the document XML is malformed") {
		t.Fatalf("note: %.400s", up)
	}
}

// A mixed-case rels target finds its exact entry even when a case-shadow comes first.
func TestDocxRelsTargetExactCase(t *testing.T) {
	doc := `<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>found me</w:t></w:r></w:p></w:body></w:document>`
	decoy := `<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>decoy</w:t></w:r></w:p></w:body></w:document>`
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{
		{"_rels/.rels", `<Relationships><Relationship Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/Main.xml"/></Relationships>`},
		{"WORD/MAIN.XML", decoy}, {"word/Main.xml", doc},
	} {
		w, _ := zw.Create(f.name)
		w.Write([]byte(f.body))
	}
	zw.Close()
	if got, _, err := docxText(buf.Bytes()); err != nil || got != "found me" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

// A file a tool returned in functionResponse.parts is converted and follows the
// tool result; it used to be converted and then dropped.
func TestDocxInFunctionResponse(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	data := base64.StdEncoding.EncodeToString(makeDocx(t, "contract terms"))
	body := `{"contents":[{"role":"user","parts":[{"text":"read it"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"ok":true},"parts":[` +
		`{"inlineData":{"mimeType":"` + docxMime + `","data":"` + data + `","displayName":"c.docx"}}]}}]}]}`
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	up := string(h.f.requests("/chat/completions")[0].body)
	for _, want := range []string{"contract terms", "Word document c.docx", "[file from tool read]", `"role":"tool"`} {
		if !strings.Contains(up, want) {
			t.Fatalf("upstream lacks %q: %s", want, up)
		}
	}
	if strings.Index(up, `"role":"tool"`) > strings.Index(up, "contract terms") {
		t.Fatalf("file text should follow the tool result: %s", up)
	}
}
