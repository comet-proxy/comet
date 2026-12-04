package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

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

// Copilot's response ids, snapshot item ids and compaction ciphertext change
// between events; a missing item id gets one made up.
func TestIDPinnerSnapshot(t *testing.T) {
	p := newIDPinner()
	ev := func(js string) string { return "data: " + js + "\n\n" }
	stream := ev(`{"type":"response.created","response":{"id":"resp_1","output":[]}}`) +
		ev(`{"type":"response.in_progress","response":{"id":"resp_2","output":[]}}`) +
		ev(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`) +
		ev(`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_B","delta":"hi"}`) +
		ev(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_C","type":"message"}}`) +
		ev(`{"type":"response.output_item.added","output_index":1,"item":{"id":"cmp_A","type":"compaction"}}`) +
		ev(`{"type":"response.output_item.done","output_index":1,"item":{"id":"cmp_B","type":"compaction","encrypted_content":"one"}}`) +
		ev(`{"type":"response.completed","response":{"id":"resp_3","output":[{"id":"msg_D","type":"message"},{"id":"cmp_C","type":"compaction","encrypted_content":"two"}]}}`)
	var out []byte
	for i := 0; i < len(stream); i += 5 {
		out = append(out, p.feed([]byte(stream[i:min(i+5, len(stream))]))...)
	}
	out = append(out, p.flush(nil)...)
	got := string(out)
	for _, gone := range []string{"resp_2", "resp_3", "msg_B", "msg_C", "msg_D", "cmp_B", "cmp_C", `"two"`} {
		if strings.Contains(got, gone) {
			t.Fatalf("%s survived:\n%s", gone, got)
		}
	}
	made := p.ids[0]
	if !strings.HasPrefix(made, "oi_0_") || strings.Count(got, made) != 4 || strings.Count(got, "cmp_A") != 3 || strings.Count(got, "resp_1") != 3 {
		t.Fatalf("ids not pinned (%s):\n%s", made, got)
	}
	for _, line := range strings.Split(strings.TrimSpace(got), "\n\n") {
		if !json.Valid([]byte(strings.TrimPrefix(line, "data: "))) {
			t.Fatalf("bad JSON: %s", line)
		}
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

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{"16MiB": 16 << 20, "128M": 128 << 20, "1024": 1024, "2GB": 2 << 30} {
		if got, ok := parseSize(s); !ok || got != want {
			t.Errorf("%s: %d", s, got)
		}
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

// Shapes as Copilot sent them for claude-sonnet-5.5 with two tool calls.
func TestMergeChoices(t *testing.T) {
	in := `{"choices":[{"finish_reason":"tool_calls","content_filter_results":{"x":1},"message":{"content":"I'll check.","role":"assistant","padding":"abc"}},` +
		`{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"city\":\"Paris\"}","name":"get_weather"},"id":"toolu_1","type":"function"}]}},` +
		`{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"city\":\"Tokyo\"}","name":"get_weather"},"id":"toolu_2","type":"function"}]}}],"id":"c1","usage":{"prompt_tokens":1}}`
	out, ok := mergeChoices([]byte(in))
	if !ok {
		t.Fatal("not merged")
	}
	var r struct {
		ID      string
		Usage   map[string]int
		Choices []struct {
			Index                *int
			FinishReason         string         `json:"finish_reason"`
			ContentFilterResults map[string]int `json:"content_filter_results"`
			Message              struct {
				Role      string
				Content   *string
				ToolCalls []struct{ ID string } `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	c := r.Choices
	if len(c) != 1 || c[0].Index == nil || *c[0].Index != 0 || c[0].FinishReason != "tool_calls" || c[0].ContentFilterResults["x"] != 1 ||
		c[0].Message.Role != "assistant" || c[0].Message.Content == nil || *c[0].Message.Content != "I'll check." ||
		len(c[0].Message.ToolCalls) != 2 || c[0].Message.ToolCalls[1].ID != "toolu_2" || r.ID != "c1" || r.Usage["prompt_tokens"] != 1 {
		t.Fatalf("merged wrong: %s", out)
	}
	if _, ok := mergeChoices([]byte(`{"choices":[{"index":0,"message":{"content":"hi"}}]}`)); ok {
		t.Fatal("a single choice was rewritten")
	}
}

func TestToolIndexer(t *testing.T) {
	ti := newToolIndexer()
	ev := func(js string) string { return "data: " + js + "\n\n" }
	stream := ev(`{"choices":[{"index":0,"delta":{"content":"I'll check."}}]}`) +
		ev(`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":"get_weather"},"id":"toolu_1","index":1,"type":"function"}]}}]}`) +
		ev(`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"{}"},"index":1}]}}]}`) +
		ev(`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":"get_weather"},"id":"toolu_2","index":2,"type":"function"}]}}]}`) +
		ev(`{"choices":[{"finish_reason":"tool_calls","index":0,"delta":{"content":null}}]}`) + "data: [DONE]\n\n"
	var out []byte
	for i := 0; i < len(stream); i += 9 {
		out = append(out, ti.feed([]byte(stream[i:min(i+9, len(stream))]))...)
	}
	out = append(out, ti.flush(nil)...)
	want := strings.NewReplacer(`"index":1,"type"`, `"index":0,"type"`, `"arguments":"{}"},"index":1`, `"arguments":"{}"},"index":0`, `"index":2,"type"`, `"index":1,"type"`).Replace(stream)
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestWatchdogProbe(t *testing.T) {
	t.Setenv("WATCHDOG_USEC", "30000000")
	t.Setenv("WATCHDOG_PID", strconv.Itoa(os.Getpid()))
	if got := watchdogInterval(); got != 10*time.Second {
		t.Fatalf("interval %v", got)
	}
	t.Setenv("WATCHDOG_PID", "1")
	if watchdogInterval() != 0 {
		t.Fatal("pinged for another process")
	}
	cfg, _ := loadConfig(nil)
	s := newServer(cfg)
	if !s.probe(time.Second) {
		t.Fatal("healthy server failed the probe")
	}
	s.draining.Store(true)
	if !s.probe(time.Second) {
		t.Fatal("draining server failed the probe")
	}
	s.clients.mu.Lock() // a hang
	defer s.clients.mu.Unlock()
	if s.probe(50 * time.Millisecond) {
		t.Fatal("hung server passed the probe")
	}
}
