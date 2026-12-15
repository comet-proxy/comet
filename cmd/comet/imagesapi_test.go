package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"
)

// imgModels is testModels plus an image model and a model served only on
// endpoints comet does not know.
const imgModels = `{"data":[
 {"id":"gpt-x","supported_endpoints":["/responses","ws:/responses"]},
 {"id":"chat-m","supported_endpoints":["/chat/completions"]},
 {"id":"claude-sonnet-4.5","supported_endpoints":["/chat/completions","/v1/messages"]},
 {"id":"emb","object":"model"},
 {"id":"gpt-image-t","supported_endpoints":["/v1/images/generations","/v1/images/edits"],"capabilities":{"type":"image","limits":{"max_prompt_tokens":32000}}},
 {"id":"gen-only","supported_endpoints":["/v1/images/generations"]},
 {"id":"odd-m","supported_endpoints":["/v1/decisions","/v1/systemone"]}]}`

func newImgHarness(t *testing.T, mod func(*Config)) *harness {
	t.Helper()
	h := newHarness(t, []string{"gho_aaa"}, mod)
	h.f.models = imgModels // before the first request: the catalog is fetched then
	return h
}

// multipartEdit builds an images/edits body with a file of n random bytes.
func multipartEdit(t *testing.T, model string, n int) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("image[]", "in.png")
	if err != nil {
		t.Fatal(err)
	}
	img := make([]byte, n)
	_, _ = rand.Read(img)
	_, _ = fw.Write(img)
	_ = mw.WriteField("prompt", "make it blue")
	if model != "" {
		_ = mw.WriteField("model", model)
	}
	_ = mw.WriteField("size", "1024x1024")
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), buf.Bytes()
}

func (h *harness) doRaw(t *testing.T, path, ctype string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.tok)
	req.Header.Set("Content-Type", ctype)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func TestImagesGenerationsForwarded(t *testing.T) {
	h := newImgHarness(t, nil)
	// a multi-MB answer, as Copilot sends a PNG
	raw := make([]byte, 3<<20)
	_, _ = rand.Read(raw)
	answer := `{"created":1,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(raw) +
		`"}],"usage":{"input_tokens":9,"output_tokens":196,"total_tokens":205},"copilot_usage":{"total_nano_aiu":5}}`
	h.f.push("gho_aaa", reply{status: 200, body: answer})

	body := `{"model":"gpt-image-t","prompt":"a red dot","n":1,"size":"1024x1024","quality":"low"}`
	for _, path := range []string{"/v1/images/generations"} {
		resp, out := h.do(t, path, body, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %.300s", resp.StatusCode, out)
		}
		if out != answer {
			t.Fatalf("answer changed: %d bytes, want %d", len(out), len(answer))
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("content-type %q", ct)
		}
	}
	reqs := h.f.requests("/v1/images/generations")
	if len(reqs) != 1 {
		t.Fatalf("got %d upstream requests", len(reqs))
	}
	r := reqs[0]
	if string(r.body) != body {
		t.Fatalf("body changed: %s", r.body)
	}
	cfg := h.s.cfg
	for k, v := range map[string]string{
		"Authorization":          "Bearer gho_aaa",
		"Content-Type":           "application/json",
		"Copilot-Integration-Id": cfg.IntegrationID,
		"User-Agent":             cfg.UserAgent,
		"X-Github-Api-Version":   cfg.APIVersion,
		"X-Initiator":            "user",
	} {
		if got := r.header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if logs := h.logs.String(); !strings.Contains(logs, "ep=images_generations") || !strings.Contains(logs, "model=gpt-image-t") {
		t.Errorf("access log: %s", logs)
	}
	if n := h.s.stats.requests.snapshot()["images 200"]; n != 1 {
		t.Errorf("requests[images 200] = %d", n)
	}
}

func TestImagesPathWithoutV1(t *testing.T) {
	h := newImgHarness(t, nil)
	resp, out := h.do(t, "/images/generations", `{"model":"gpt-image-t","prompt":"x"}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	if len(h.f.requests("/v1/images/generations")) != 1 {
		t.Fatal("not forwarded to /v1/images/generations")
	}
}

func TestImagesStreamErrorBecomesJSON(t *testing.T) {
	h := newImgHarness(t, nil)
	eb := `{"error":{"message":"streaming image generation is not supported","code":""}}`
	h.f.push("gho_aaa", reply{status: 400, header: map[string]string{"Content-Type": "text/plain; charset=utf-8"}, body: eb})
	body := `{"model":"gpt-image-t","prompt":"a red dot","stream":true,"partial_images":1}`
	resp, out := h.do(t, "/v1/images/generations", body, nil)
	if resp.StatusCode != 400 || out != eb {
		t.Fatalf("status %d body %s", resp.StatusCode, out)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type %q", ct)
	}
	if r := h.f.requests("/v1/images/generations"); len(r) != 1 || string(r[0].body) != body {
		t.Fatalf("stream request not forwarded as is: %v", r)
	}

	// a plain-text error that is not JSON keeps its type
	h.f.push("gho_aaa", reply{status: 400, header: map[string]string{"Content-Type": "text/plain"}, body: "bad thing"})
	resp, out = h.do(t, "/v1/images/generations", `{"model":"gpt-image-t","prompt":"x"}`, nil)
	if resp.StatusCode != 400 || out != "bad thing" || resp.Header.Get("Content-Type") != "text/plain" {
		t.Fatalf("status %d type %q body %s", resp.StatusCode, resp.Header.Get("Content-Type"), out)
	}
}

func TestImagesEditsMultipart(t *testing.T) {
	h := newImgHarness(t, nil)
	ct, body := multipartEdit(t, "gpt-image-t", 2<<20)
	resp, out := h.doRaw(t, "/v1/images/edits", ct, body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	reqs := h.f.requests("/v1/images/edits")
	if len(reqs) != 1 {
		t.Fatalf("got %d upstream requests", len(reqs))
	}
	if !bytes.Equal(reqs[0].body, body) {
		t.Fatal("multipart body changed")
	}
	if got := reqs[0].header.Get("Content-Type"); got != ct {
		t.Fatalf("Content-Type %q, want %q", got, ct)
	}
	if !strings.Contains(h.logs.String(), "ep=images_edits") {
		t.Errorf("access log: %s", h.logs.String())
	}

	// the model check reads the multipart field
	for _, c := range []struct {
		model string
		code  int
		want  string
	}{
		{"gpt-x", 400, `only served via /v1/responses`},
		{"gen-only", 400, `only served via /v1/images/generations on Copilot`},
		{"nope", 404, "model_not_found"},
	} {
		ct, body := multipartEdit(t, c.model, 1000)
		resp, out := h.doRaw(t, "/v1/images/edits", ct, body)
		if resp.StatusCode != c.code || !strings.Contains(string(out), c.want) {
			t.Errorf("%s: status %d: %s", c.model, resp.StatusCode, out)
		}
	}
	// no model: Copilot's to judge
	ct, body = multipartEdit(t, "", 1000)
	if resp, out := h.doRaw(t, "/v1/images/edits", ct, body); resp.StatusCode != 200 {
		t.Errorf("no model: status %d: %s", resp.StatusCode, out)
	}
	if n := len(h.f.requests("/v1/images/edits")); n != 2 {
		t.Errorf("upstream got %d edits, want 2", n)
	}
}

func TestImagesEditsTooLarge(t *testing.T) {
	h := newImgHarness(t, func(c *Config) { c.MaxBody = 1 << 20 })
	ct, body := multipartEdit(t, "gpt-image-t", 2<<20)
	resp, out := h.doRaw(t, "/v1/images/edits", ct, body)
	if resp.StatusCode != 413 || !strings.Contains(string(out), "too large") {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	if len(h.f.requests("/v1/images/edits")) != 0 {
		t.Fatal("oversized edit went upstream")
	}
}

func TestImagesModelCheck(t *testing.T) {
	h := newImgHarness(t, nil)
	for _, c := range []struct {
		body string
		code int
		want string
	}{
		{`{"model":"chat-m","prompt":"x"}`, 400, `model \"chat-m\" is only served via /v1/chat/completions on Copilot`},
		{`{"model":"odd-m","prompt":"x"}`, 400, `endpoints comet does not serve`},
		{`{"model":"missing","prompt":"x"}`, 404, `model_not_found`},
		{`not json`, 400, `not a JSON object`},
	} {
		resp, out := h.do(t, "/v1/images/generations", c.body, nil)
		if resp.StatusCode != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s: status %d: %s", c.body, resp.StatusCode, out)
		}
	}
	if n := len(h.f.requests("/v1/images/generations")); n != 0 {
		t.Fatalf("%d refused requests went upstream", n)
	}
	// no model and a model with no endpoint list go through
	for _, b := range []string{`{"prompt":"x"}`, `{"model":"emb","prompt":"x"}`} {
		if resp, out := h.do(t, "/v1/images/generations", b, nil); resp.StatusCode != 200 {
			t.Errorf("%s: status %d: %s", b, resp.StatusCode, out)
		}
	}
}

func TestImageModelOnOtherEndpoints(t *testing.T) {
	h := newImgHarness(t, nil)
	cases := []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"%s","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"%s","input":"hi"}`},
		{"/v1/messages", `{"model":"%s","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1beta/models/%s:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	}
	for _, m := range []struct{ id, want string }{
		{"gpt-image-t", "only served via /v1/images/generations, /v1/images/edits on Copilot"},
		{"odd-m", "only served via endpoints comet does not serve on Copilot"},
	} {
		for _, c := range cases {
			path, body := strings.Replace(c.path, "%s", m.id, 1), strings.Replace(c.body, "%s", m.id, 1)
			hdr := map[string]string{}
			if strings.HasPrefix(path, "/v1beta") {
				hdr["X-Goog-Api-Key"] = h.tok
			}
			resp, out := h.do(t, path, body, hdr)
			if resp.StatusCode != 400 || !strings.Contains(out, m.want) {
				t.Errorf("%s %s: status %d: %s", m.id, path, resp.StatusCode, out)
			}
		}
	}
	if n := len(h.f.requests("")); n != 0 {
		t.Fatalf("%d refused requests went upstream", n)
	}
	// the Gemini list leaves them out
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1beta/models", nil)
	req.Header.Set("X-Goog-Api-Key", h.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "chat-m") || strings.Contains(string(b), "gpt-image-t") || strings.Contains(string(b), "odd-m") {
		t.Fatalf("gemini list %d: %s", resp.StatusCode, b)
	}
}

func TestImagesVariationsRefused(t *testing.T) {
	h := newImgHarness(t, nil)
	for _, p := range []string{"/v1/images/variations", "/images/variations"} {
		resp, out := h.do(t, p, `{}`, nil)
		if resp.StatusCode != 404 || !strings.Contains(out, "not served by Copilot") || resp.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: status %d: %s", p, resp.StatusCode, out)
		}
	}
	if n := len(h.f.requests("")); n != 0 {
		t.Fatalf("%d requests went upstream", n)
	}
}

func TestImagesAdmit(t *testing.T) {
	h := newImgHarness(t, nil)
	h.f.rejected["gho_bad"] = true
	for _, c := range []struct {
		key  string
		code int
		want string
	}{
		{"", 401, "send your GitHub token"},
		{"sk-123", 401, "send your GitHub token"},
		{"gho_bad", 401, "GitHub rejected the token"},
	} {
		hdr := map[string]string{"Authorization": ""}
		if c.key != "" {
			hdr["Authorization"] = "Bearer " + c.key
		}
		resp, out := h.do(t, "/v1/images/generations", `{"model":"gpt-image-t","prompt":"x"}`, hdr)
		if resp.StatusCode != c.code || !strings.Contains(out, c.want) || !strings.Contains(out, "authentication_error") {
			t.Errorf("key %q: status %d: %s", c.key, resp.StatusCode, out)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/images/generations", nil)
	req.Header.Set("Authorization", "Bearer "+h.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Fatalf("GET: status %d", resp.StatusCode)
	}
	if n := len(h.f.requests("")); n != 0 {
		t.Fatalf("%d requests went upstream", n)
	}
}

func TestImages401Reauth(t *testing.T) {
	h := newImgHarness(t, nil)
	// the token used directly is refused: comet switches to the exchange and resends
	h.f.push("gho_aaa", reply{status: 401, body: "unauthorized"})
	ct, body := multipartEdit(t, "gpt-image-t", 5000)
	resp, out := h.doRaw(t, "/v1/images/edits", ct, body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	reqs := h.f.requests("/v1/images/edits")
	if len(reqs) != 2 || !bytes.Equal(reqs[1].body, body) || reqs[1].header.Get("Content-Type") != ct {
		t.Fatalf("resend: %d requests", len(reqs))
	}
	if got := reqs[1].header.Get("Authorization"); got != "Bearer cop-gho_aaa" {
		t.Fatalf("resend Authorization %q", got)
	}
}

func TestEndpointMaskKnowsEveryRow(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		eps  []string
		want uint8
	}{
		{nil, 0},
		{[]string{}, 0},
		{[]string{"/chat/completions"}, bitChat},
		{[]string{"/responses", "ws:/responses"}, bitResponses},
		{[]string{"/chat/completions", "/v1/messages"}, bitChat | bitMessages},
		{[]string{"/v1/images/generations", "/v1/images/edits"}, bitImageGen | bitImageEdit},
		{[]string{"/v1/decisions"}, bitOther},
		{[]string{"/v1/decisions", "/v1/systemone"}, bitOther},
		{[]string{"/embeddings"}, bitEmbeddings},
		{[]string{"/chat/completions", "/v1/whatever"}, bitChat | bitOther},
		{[]string{"/v1/chat/completions", "ws:/v1/responses", "/messages"}, bitChat | bitResponses | bitMessages},
		{[]string{"images/generations"}, bitOther},
	} {
		if got := endpointMask(c.eps); got != c.want {
			t.Errorf("endpointMask(%q) = %08b, want %08b", c.eps, got, c.want)
		}
		if len(c.eps) > 0 && endpointMask(c.eps) == 0 {
			t.Errorf("endpointMask(%q) = 0 for a row that lists endpoints", c.eps)
		}
	}
	for _, c := range []struct {
		m    uint8
		want string
	}{
		{bitImageGen | bitImageEdit, "/v1/images/generations, /v1/images/edits"},
		{bitOther, "endpoints comet does not serve"},
		{bitResponses | bitOther, "/v1/responses, endpoints comet does not serve"},
		{bitEmbeddings, "/v1/embeddings"},
	} {
		if got := describeMask(c.m); got != c.want {
			t.Errorf("describeMask(%08b) = %q, want %q", c.m, got, c.want)
		}
	}
}

func TestMultipartModel(t *testing.T) {
	t.Parallel()
	ct, body := multipartEdit(t, " gpt-image-t\n", 10000)
	_, boundary := multipartType(ct)
	if boundary == "" {
		t.Fatalf("no boundary in %q", ct)
	}
	if got := multipartModel(body, boundary); got != "gpt-image-t" {
		t.Fatalf("model %q", got)
	}
	if got := multipartModel(body, "wrong"); got != "" {
		t.Fatalf("wrong boundary: model %q", got)
	}
	if got := multipartModel(body[:100], boundary); got != "" {
		t.Fatalf("truncated: model %q", got)
	}
	for _, c := range []string{"application/json", "", "multipart/mixed; boundary=x", "text/plain"} {
		if _, b := multipartType(c); b != "" {
			t.Errorf("multipartType(%q) boundary %q", c, b)
		}
	}
}

func TestJSONErrorType(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ ct, body, want string }{
		{"text/plain; charset=utf-8", `{"error":{"message":"x"}}`, "application/json"},
		{"text/plain", `not json`, "text/plain"},
		{"text/plain", `{"broken"`, "text/plain"},
		{"application/json; charset=utf-8", `{}`, "application/json; charset=utf-8"},
		{"", ` {"error":"x"} `, "application/json"},
	} {
		h := http.Header{}
		if c.ct != "" {
			h.Set("Content-Type", c.ct)
		}
		f := &failure{status: 400, header: h, body: []byte(c.body)}
		jsonErrorType(f)
		if got := f.header.Get("Content-Type"); got != c.want {
			t.Errorf("%q %q: got %q, want %q", c.ct, c.body, got, c.want)
		}
	}
}

func TestMultipartModelBounded(t *testing.T) { // not parallel: AllocsPerRun
	const boundary = "XyZ"
	// 16 MB of tiny parts, the model last: past mpMaxParts, so not found
	var b bytes.Buffer
	for b.Len() < 16<<20 {
		b.WriteString("--XyZ\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nx\r\n")
	}
	b.WriteString("--XyZ\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ngpt-image-t\r\n--XyZ--\r\n")
	tiny := b.Bytes()
	// a 16 MB header line
	huge := []byte("--XyZ\r\nContent-Disposition: form-data; name=\"model\"; x=\"" + strings.Repeat("a", 16<<20) + "\"\r\n\r\ngpt-image-t\r\n--XyZ--\r\n")
	for name, body := range map[string][]byte{"tiny parts": tiny, "huge header": huge} {
		var got string
		start := time.Now()
		allocs := testing.AllocsPerRun(3, func() { got = multipartModel(body, boundary) })
		if got != "" {
			t.Errorf("%s: model %q, want none", name, got)
		}
		if allocs > 8 {
			t.Errorf("%s: %v allocs", name, allocs)
		}
		if d := time.Since(start); d > 2*time.Second { // 4 runs; microseconds when bounded
			t.Errorf("%s: %v", name, d)
		}
	}
	// a long model value is not read
	long := []byte("--XyZ\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\n" + strings.Repeat("m", 1000) + "\r\n--XyZ--\r\n")
	if got := multipartModel(long, boundary); got != "" {
		t.Errorf("long model: %q", got)
	}
}

func TestMultipartModelPlaces(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"first":          "--B\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm1\r\n--B\r\nContent-Disposition: form-data; name=\"image\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\nPNG\r\n--B--\r\n",
		"after file":     "--B\r\nContent-Disposition: form-data; name=\"image\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\nPNG--B\r\n\r\n--B\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm1\r\n--B--\r\n",
		"preamble":       "hello\r\n--B\r\ncontent-disposition: form-data; name=model\r\n\r\nm1\r\n--B--",
		"no-header part": "--B\r\n\r\nxx\r\n--B  \r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm1\r\n--B--",
	} {
		if got := multipartModel([]byte(body), "B"); got != "m1" {
			t.Errorf("%s: model %q", name, got)
		}
	}
	for name, body := range map[string]string{
		"model as file": "--B\r\nContent-Disposition: form-data; name=\"model\"; filename=\"m\"\r\n\r\nm1\r\n--B--",
		"no model":      "--B\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nm1\r\n--B--",
		"unterminated":  "--B\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm1",
	} {
		if got := multipartModel([]byte(body), "B"); got != "" {
			t.Errorf("%s: model %q", name, got)
		}
	}
}

// goModel is what mime/multipart reads as the model field; ok is false when
// it fails before finding one.
func goModel(body []byte, boundary string) (model string, ok bool) {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		p, err := mr.NextRawPart()
		if err == io.EOF {
			return "", true
		}
		if err != nil {
			return "", false
		}
		if p.FormName() == "model" && p.FileName() == "" {
			b, err := io.ReadAll(p)
			if err != nil {
				return "", false
			}
			return strings.TrimSpace(string(b)), true
		}
	}
}

func TestMultipartModelMatchesMime(t *testing.T) {
	t.Parallel()
	const md = "Content-Disposition: form-data; name=\"model\"\r\n\r\n"
	const pd = "Content-Disposition: form-data; name=\"prompt\"\r\n\r\n"
	for name, body := range map[string]string{
		"not a delimiter": "--B\r\n" + pd + "x\r\n--Bx\r\n" + md + "fake\r\n--B\r\n" + md + "m1\r\n--B--",
		"padding":         "--B \t\r\n" + md + "m1\r\n--B\t\r\n" + pd + "x\r\n--B--",
		"empty content":   "--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n--B\r\n" + md + "m1\r\n--B--",
		"empty no header": "--B\r\n\r\n--B\r\n" + md + "m1\r\n--B--",
		"dash content":    "--B\r\n" + pd + "--B-x\r\n--Bz\r\n--B\r\n" + md + "m1\r\n--B--\r\n",
		"preamble fake":   "--Bq\r\npre\r\n--B\r\n" + md + "m1\r\n--B--",
	} {
		want, ok := goModel([]byte(body), "B")
		if !ok || want != "m1" {
			t.Fatalf("%s: mime/multipart reads %q, %v", name, want, ok)
		}
		if got := multipartModel([]byte(body), "B"); got != want {
			t.Errorf("%s: model %q, mime/multipart %q", name, got, want)
		}
	}
	// where mime/multipart fails, no model either
	for name, body := range map[string]string{
		"junk after boundary": "--B\r\n" + pd + "x\r\n--B junk\r\n" + md + "m1\r\n--B--",
		"delimiter in header": "--B\r\nContent-Disposition: form-data; name=\"a\"\r\n--B\r\n" + md + "m1\r\n--B--",
		// a bare-LF preamble line: "--B" after it is the first delimiter, so
		// the next "--B" line is a header without a colon
		"LF preamble":       "\n--B\r\n--B\r\n" + md + "\r\nContent-Disposition: form-data; name=\"p\"\r\n\r\n--B----B",
		"LF preamble empty": "\n--B\r\n--B\r\n" + md + "\r\n\r\n\r\n\nfake\r\n\r\n\r\n--B--",
		"LF preamble close": "x\n--B--\r\n--B\r\n" + md + "m1\r\n--B--",
		"LF header block":   "--B\r\nX: y\n\nfoo\r\n" + md + "m1\r\n--B--",
		"LF header delim":   "\n--B\r\nX: y\n--B\r\n" + md + "m1\r\n--B--",
		"long preamble":     strings.Repeat("x", 5000) + "\r\n--B\r\n" + md + "m1\r\n--B--",
	} {
		if m, ok := goModel([]byte(body), "B"); ok && m != "" {
			t.Fatalf("%s: mime/multipart reads %q", name, m)
		}
		if got := multipartModel([]byte(body), "B"); got != "" {
			t.Errorf("%s: model %q", name, got)
		}
	}
	// a header line ended by a bare LF: mime/multipart reads the next line as
	// a header (here the model's, so m1); this gives up rather than read m2
	lf := "--B\r\nX: y\n" + md + "m1\r\n--B\r\n" + md + "m2\r\n--B--"
	if m, ok := goModel([]byte(lf), "B"); !ok || m != "m1" {
		t.Fatalf("LF header line: mime/multipart reads %q, %v", m, ok)
	}
	if got := multipartModel([]byte(lf), "B"); got != "" {
		t.Errorf("LF header line: model %q", got)
	}
	// a boundary past RFC 2046's 70 characters is not read
	long := strings.Repeat("B", 71)
	if got := multipartModel([]byte("--"+long+"\r\n"+md+"m1\r\n--"+long+"--"), long); got != "" {
		t.Errorf("long boundary: model %q", got)
	}
	// random bodies from pieces that sit near the edges: never a model that
	// mime/multipart does not read
	pieces := []string{"--B", "\r\n", "--B\r\n", "\r\n--B", "\r\n--B--", "--Bx", " ", "\t", "\n", "-", "x", "\r\n\r\n",
		"Content-Disposition: form-data; name=\"model\"\r\n", "Content-Disposition: form-data; name=\"p\"\r\n", "m1", "fake", "X: y", "\n\n"}
	var seed [1]byte
	for n := 0; n < 20000; n++ {
		var b []byte
		_, _ = rand.Read(seed[:])
		for k := 0; k < 4+int(seed[0]%16); k++ {
			_, _ = rand.Read(seed[:])
			b = append(b, pieces[int(seed[0])%len(pieces)]...)
		}
		got := multipartModel(b, "B")
		if got == "" {
			continue
		}
		if want, ok := goModel(b, "B"); !ok || want != got {
			t.Fatalf("%q: model %q, mime/multipart %q (ok %v)", b, got, want, ok)
		}
	}
}

func TestEmptyModelStillNotFound(t *testing.T) {
	t.Parallel()
	h := newImgHarness(t, nil)
	for _, c := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"[1m]","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"model":"[1m]","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		resp, out := h.do(t, c.path, c.body, nil)
		if resp.StatusCode != 404 {
			t.Errorf("%s: status %d: %s", c.path, resp.StatusCode, out)
		}
	}
	if n := len(h.f.requests("")); n != 0 {
		t.Fatalf("%d requests went upstream", n)
	}
}

func TestImagesEditsJSONAndMultipartGenerations(t *testing.T) {
	h := newImgHarness(t, nil)
	// an edit as JSON (OpenAI's newer form): model checked, sent as JSON
	body := `{"model":"gpt-image-t","prompt":"blue","images":[{"image_url":"data:image/png;base64,AAAA"}]}`
	resp, out := h.do(t, "/v1/images/edits", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("json edit: status %d: %s", resp.StatusCode, out)
	}
	r := h.f.requests("/v1/images/edits")
	if len(r) != 1 || string(r[0].body) != body || r[0].header.Get("Content-Type") != "application/json" {
		t.Fatalf("json edit not forwarded as is: %v", r)
	}
	if resp, out := h.do(t, "/v1/images/edits", `{"model":"gen-only","prompt":"x"}`, nil); resp.StatusCode != 400 || !strings.Contains(out, "only served via /v1/images/generations") {
		t.Errorf("json edit, gen-only model: status %d: %s", resp.StatusCode, out)
	}
	// multipart sent to generations: forwarded with its type, model checked
	ct, mp := multipartEdit(t, "gpt-image-t", 1000)
	if resp, out := h.doRaw(t, "/v1/images/generations", ct, mp); resp.StatusCode != 200 {
		t.Fatalf("multipart generations: status %d: %s", resp.StatusCode, out)
	}
	r = h.f.requests("/v1/images/generations")
	if len(r) != 1 || !bytes.Equal(r[0].body, mp) || r[0].header.Get("Content-Type") != ct {
		t.Fatalf("multipart generations not forwarded as is")
	}
	ct, mp = multipartEdit(t, "chat-m", 1000)
	if resp, out := h.doRaw(t, "/v1/images/generations", ct, mp); resp.StatusCode != 400 || !strings.Contains(string(out), "only served via /v1/chat/completions") {
		t.Errorf("multipart generations, chat model: status %d: %s", resp.StatusCode, out)
	}
}

func TestImagesStreamLogged(t *testing.T) {
	h := newImgHarness(t, nil)
	h.f.push("gho_aaa", reply{status: 400, header: map[string]string{"Content-Type": "text/plain"}, body: `{"error":{"message":"no"}}`})
	h.do(t, "/v1/images/generations", `{"model":"gpt-image-t","prompt":"x","stream":true}`, nil)
	if logs := h.logs.String(); !strings.Contains(logs, "ep=images_generations") || !strings.Contains(logs, "stream=1") {
		t.Fatalf("access log: %s", logs)
	}
}
