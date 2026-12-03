package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func parseTokensFile(t *testing.T, path string) []tokenLine {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file mode %v", st.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	return parseTokens(data)
}

func TestNormalizeClaudeID(t *testing.T) {
	cases := map[string]string{
		"claude-haiku-4-5-20251001":      "claude-haiku-4.5",
		"claude-haiku-4-5":               "claude-haiku-4.5",
		"claude-3-5-sonnet":              "claude-3.5-sonnet",
		"claude-3-5-sonnet-20241022":     "claude-3.5-sonnet",
		"claude-sonnet-4-20250514":       "claude-sonnet-4",
		"claude-opus-4-8-fast":           "claude-opus-4.8-fast",
		"claude-sonnet-4-5-20250929[1m]": "claude-sonnet-4.5",
		"claude-sonnet-4.5":              "claude-sonnet-4.5",
		"claude-sonnet-4":                "claude-sonnet-4",
		"gpt-5":                          "gpt-5",
		"claude-opus-4-1-20250805":       "claude-opus-4.1",
		"claude-sonnet-4.5[1M]":          "claude-sonnet-4.5",
		"claude-weird-x-1":               "claude-weird-x-1",
	}
	for in, want := range cases {
		if got := normalizeClaudeID(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

func TestModelMapResolve(t *testing.T) {
	m := parseModelMap("gpt-4o=gpt-4.1, Fast = claude-haiku-4.5")
	if m.resolve("GPT-4o", nil) != "gpt-4.1" || m.resolve("fast", nil) != "claude-haiku-4.5" {
		t.Fatal("alias")
	}
	has := func(id string) bool { return id == "claude-foo-1-2" }
	if got := m.resolve("claude-foo-1-2", has); got != "claude-foo-1-2" {
		t.Fatalf("catalog original should win: %s", got)
	}
}

func TestScanTopMatchesEncodingJSON(t *testing.T) {
	docs := []string{
		`{"model":"a","stream":true,"messages":[{"role":"user","content":"x \"q\" \\"}]}`,
		`{ "a" : { "b" : [1, 2, {"c":"}"}] }, "model" : "m\\\"" , "stream":false }`,
		`{"model":"first","model":"second"}`,
		`{}`,
		`{"n":-1.5e3,"t":true,"f":false,"z":null,"s":"é"}`,
	}
	for _, d := range docs {
		var ref map[string]json.RawMessage
		if err := json.Unmarshal([]byte(d), &ref); err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(ref))
		for k := range ref {
			keys = append(keys, k)
		}
		out := make([]member, len(keys))
		if !scanTop([]byte(d), out, keys...) {
			t.Fatalf("scanTop failed on %s", d)
		}
		for i, k := range keys {
			got := d[out[i].value.start:out[i].value.end]
			if got != string(ref[k]) {
				t.Errorf("%s: key %s = %s, want %s", d, k, got, ref[k])
			}
		}
	}
	for _, bad := range []string{`{"a":`, `{"a" 1}`, `[1]`, `{"a":"x}`, `{"a":1,}`, strings.Repeat("[", 300)} {
		var out [1]member
		if scanTop([]byte(bad), out[:], "a") {
			t.Errorf("accepted malformed %q", bad)
		}
	}
}

func FuzzScanTop(f *testing.F) {
	f.Add(`{"model":"a","x":[1,{"y":"z"}]}`)
	f.Add(`{"a":"\\\"","model":"b"}`)
	f.Fuzz(func(t *testing.T, d string) {
		var ref map[string]json.RawMessage
		if json.Unmarshal([]byte(d), &ref) != nil {
			var out [1]member
			_ = scanTop([]byte(d), out[:], "model") // must not panic
			return
		}
		var out [1]member
		if !scanTop([]byte(d), out[:], "model") {
			return // valid but too deep etc.
		}
		if v, ok := ref["model"]; ok && out[0].found() {
			if got := strings.TrimSpace(d[out[0].value.start:out[0].value.end]); got != strings.TrimSpace(string(v)) {
				// encoding/json matches keys case-insensitively only for structs; raw maps are exact
				t.Fatalf("model = %s, want %s", got, v)
			}
		}
	})
}

func scan(t *testing.T, ep endpoint, body string) *reqInfo {
	t.Helper()
	ri := &reqInfo{ep: ep}
	if err := scanRequest([]byte(body), ri, ""); err != nil {
		t.Fatal(err)
	}
	return ri
}

func TestInitiator(t *testing.T) {
	cases := []struct {
		ep   endpoint
		body string
		want string
	}{
		{epChat, `{"messages":[{"role":"user","content":"x"}]}`, "user"},
		{epChat, `{"messages":[{"role":"user"},{"role":"tool","content":"r"}]}`, "agent"},
		{epResponses, `{"input":"hi"}`, "user"},
		{epResponses, `{"input":[{"role":"user","content":"hi"}]}`, "user"},
		{epResponses, `{"input":[{"role":"user","content":"hi"},{"type":"function_call_output","call_id":"c","output":"o"}]}`, "agent"},
		{epMessages, `{"messages":[{"role":"user","content":"hi"}]}`, "user"},
		{epMessages, `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"r"}]}]}`, "agent"},
		{epMessages, `{"messages":[{"role":"assistant","content":"prefill"}]}`, "agent"},
	}
	for _, c := range cases {
		if got := scan(t, c.ep, c.body).initiator; got != c.want {
			t.Errorf("%s %s: %s, want %s", c.ep, c.body, got, c.want)
		}
	}
}

func TestChatEdits(t *testing.T) {
	body := `{"model":"m","stop":"END","tool_choice":"auto","messages":[]}`
	ri := scan(t, epChat, body)
	got := string(applyEdits([]byte(body), ri.edits, nil))
	if got != `{"model":"m","stop":["END"],"messages":[]}` {
		t.Fatalf("got %s", got)
	}
	body = `{"model":"m","messages":[],"tool_choice":"auto"}`
	ri = scan(t, epChat, body)
	if got := string(applyEdits([]byte(body), ri.edits, nil)); got != `{"model":"m","messages":[]}` {
		t.Fatalf("got %s", got)
	}
	body = `{"model":"m","tools":[{"type":"function"}],"tool_choice":"auto","stop":["x"]}`
	if ri = scan(t, epChat, body); len(ri.edits) != 0 {
		t.Fatalf("unexpected edits %v", ri.edits)
	}
}

func TestStripChatParts(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"input_audio","input_audio":{}}]},{"role":"user","content":[{"type":"file","file":{}}]}]}`)
	if !mayHaveUnsupportedParts(body) {
		t.Fatal("prefilter")
	}
	var m [1]member
	scanTop(body, m[:], "messages")
	rep := stripChatParts(body, m[0].value)
	if bytes.Contains(rep, []byte("input_audio")) || bytes.Contains(rep, []byte(`"file"`)) || !bytes.Contains(rep, []byte("unsupported content omitted")) {
		t.Fatalf("got %s", rep)
	}
}

func TestSessionKeys(t *testing.T) {
	a := scan(t, epChat, `{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"1"}]}`).sess
	b := scan(t, epChat, `{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"1"},{"role":"assistant","content":"2"}]}`).sess
	c := scan(t, epChat, `{"model":"m","messages":[{"role":"system","content":"T"}]}`).sess
	if a != b || a == c {
		t.Fatal("conversation fingerprint unstable")
	}
	ri := &reqInfo{ep: epChat}
	scanRequest([]byte(`{"model":"m"}`), ri, "hdr")
	if ri.sess != hashStr("hdr") {
		t.Fatal("header session key")
	}
}

func TestVision(t *testing.T) {
	if !scan(t, epChat, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:"}}]}]}`).vision {
		t.Fatal("chat image")
	}
	if !scan(t, epMessages, `{"messages":[{"role":"user","content":[{"type":"image","source":{}}]}]}`).vision {
		t.Fatal("messages image")
	}
	if scan(t, epChat, `{"messages":[{"role":"user","content":"x"}]}`).vision {
		t.Fatal("false positive")
	}
}

func TestIDPinner(t *testing.T) {
	p := newIDPinner()
	stream := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_A\",\"type\":\"message\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"msg_B\",\"delta\":\"hi\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_C\",\"type\":\"message\"}}\n\n" +
		"data: [DONE]\n\n"
	var out []byte
	// feed in awkward chunk sizes
	for i := 0; i < len(stream); i += 7 {
		out = append(out, p.feed([]byte(stream[i:min(i+7, len(stream))]))...)
	}
	out = append(out, p.flush(nil)...)
	got := string(out)
	if strings.Contains(got, "msg_B") || strings.Contains(got, "msg_C") || strings.Count(got, "msg_A") != 3 {
		t.Fatalf("ids not pinned:\n%s", got)
	}
	if !strings.HasSuffix(got, "data: [DONE]\n\n") {
		t.Fatal("tail lost")
	}
}

func TestValidAPIBase(t *testing.T) {
	for s, want := range map[string]bool{
		"https://api.githubcopilot.com":          true,
		"https://api.business.githubcopilot.com": true,
		"https://copilot-api.acme.ghe.com":       true,
		"http://api.githubcopilot.com":           false,
		"https://evil.com":                       false,
		"https://githubcopilot.com.evil.com":     false,
		"https://user@api.githubcopilot.com":     false,
	} {
		if validAPIBase(s) != want {
			t.Errorf("%s: want %v", s, want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Now()
	for v, want := range map[string]time.Duration{"": 60 * time.Second, "1": 5 * time.Second, "30": 30 * time.Second, "99999": time.Hour} {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		if got := retryAfter(h, now); got != want {
			t.Errorf("%q: %v want %v", v, got, want)
		}
	}
}

func TestParseTokens(t *testing.T) {
	got := parseTokens([]byte("# c\ngho_a  alice smith\n\ngho_a dup\ngithub_pat_b # trailing\n"))
	if len(got) != 2 || got[0].label != "alice smith" || got[1].token != "github_pat_b" || got[1].label != "" {
		t.Fatalf("%+v", got)
	}
}

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{"16MiB": 16 << 20, "128M": 128 << 20, "1024": 1024, "2GB": 2 << 30} {
		if got, ok := parseSize(s); !ok || got != want {
			t.Errorf("%s: %d", s, got)
		}
	}
}

func TestPickRendezvous(t *testing.T) {
	p := newPool()
	var lines []tokenLine
	for i := 0; i < 10; i++ {
		lines = append(lines, tokenLine{token: "gho_" + string(rune('a'+i))})
	}
	p.setTokens(lines)
	moved := 0
	for s := uint64(1); s <= 1000; s++ {
		before := p.pick(s, "", 1)[0]
		p.list()[3].coolUntil.Store(time.Now().Add(time.Hour).UnixNano())
		after := p.pick(s, "", 1)[0]
		p.list()[3].coolUntil.Store(0)
		if before != after {
			moved++
			if before != p.list()[3] {
				t.Fatal("a session not on the cooled account moved")
			}
		}
	}
	if moved < 50 || moved > 150 {
		t.Fatalf("unexpected distribution: %d of 1000 moved", moved)
	}
}

func TestEstimateTokens(t *testing.T) {
	n := estimateTokens([]byte(`{"model":"x","messages":[{"role":"user","content":"` + strings.Repeat("abcd", 100) + `"}]}`))
	if n < 100 || n > 120 {
		t.Fatalf("estimate %d", n)
	}
}

func TestEmbeddingsStringInputWrapped(t *testing.T) {
	body := `{"model":"text-embedding-3-small","input":"hi"}`
	ri := scan(t, epEmbeddings, body)
	if got := string(applyEdits([]byte(body), ri.edits, nil)); got != `{"model":"text-embedding-3-small","input":["hi"]}` {
		t.Fatalf("got %s", got)
	}
	if ri = scan(t, epEmbeddings, `{"model":"m","input":["a","b"]}`); len(ri.edits) != 0 {
		t.Fatal("array input must pass unchanged")
	}
}
