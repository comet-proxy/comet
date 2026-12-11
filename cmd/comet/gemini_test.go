package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"testing"
)

// --- request translation ---

func tr(t *testing.T, body string, o gemOpts) (map[string]any, gemResult) {
	t.Helper()
	if o.upModel == "" {
		o.upModel = "gemini-x"
	}
	out, res, err := translateGemini([]byte(body), nil, o)
	if err != nil {
		t.Fatalf("translate: %d %s", err.status, err.msg)
	}
	if !json.Valid(out) {
		t.Fatalf("invalid output: %s", out)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	return m, res
}

func msgs(m map[string]any) []map[string]any {
	var out []map[string]any
	for _, x := range m["messages"].([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

func trErr(t *testing.T, body string, o gemOpts) *gemError {
	t.Helper()
	if o.upModel == "" {
		o.upModel = "gemini-x"
	}
	_, _, err := translateGemini([]byte(body), nil, o)
	if err == nil {
		t.Fatalf("expected error for %s", body)
	}
	return err
}

func TestGeminiBasicMapping(t *testing.T) {
	m, res := tr(t, `{"systemInstruction":{"parts":[{"text":"be brief"},{"text":"really"}]},
	 "contents":[{"role":"user","parts":[{"text":"hi \"there\"\n"}]}],
	 "generationConfig":{"temperature":0.2,"topP":0.9,"topK":40,"maxOutputTokens":100,"stopSequences":["END"],"thinkingConfig":{"thinkingBudget":9000,"includeThoughts":true}},
	 "safetySettings":[{"category":"x"}]}`, gemOpts{stream: true})
	ms := msgs(m)
	if ms[0]["role"] != "system" || ms[0]["content"] != "be brief\n\nreally" {
		t.Fatalf("system: %v", ms[0])
	}
	if ms[1]["role"] != "user" || ms[1]["content"] != "hi \"there\"\n" {
		t.Fatalf("user: %v", ms[1])
	}
	if m["temperature"] != 0.2 || m["top_p"] != 0.9 || m["max_tokens"] != 100.0 || m["reasoning_effort"] != "high" || m["stream"] != true {
		t.Fatalf("config: %v", m)
	}
	if _, ok := m["top_k"]; ok {
		t.Fatal("topK must be dropped")
	}
	if s := m["stop"].([]any); s[0] != "END" {
		t.Fatal("stop")
	}
	if !res.g.includeThoughts || res.initiator != "user" {
		t.Fatalf("res %+v", res)
	}
	if so := m["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatal("stream_options")
	}
}

func TestGeminiSnakeCaseAndModelSpecific(t *testing.T) {
	m, _ := tr(t, `{"system_instruction":"sys","contents":[{"parts":[{"text":"x"}]}],"generation_config":{"max_output_tokens":5,"thinking_config":{"thinking_level":"MINIMAL"}}}`, gemOpts{})
	if msgs(m)[0]["content"] != "sys" || m["max_tokens"] != 5.0 || m["reasoning_effort"] != "low" {
		t.Fatalf("%v", m)
	}
	m, _ = tr(t, `{"contents":[{"parts":[{"text":"x"}]}],"generationConfig":{"maxOutputTokens":5,"thinkingConfig":{"thinkingLevel":"xhigh"}}}`, gemOpts{upModel: "gpt-5-mini"})
	if m["max_completion_tokens"] != 5.0 || m["reasoning_effort"] != "xhigh" {
		t.Fatalf("%v", m)
	}
}

func TestGeminiParts(t *testing.T) {
	body := `{"contents":[{"role":"user","parts":[{"text":"see"},{"inlineData":{"mimeType":"image/png","data":"QUJD"}},
	 {"inlineData":{"mimeType":"text/plain","data":"aGVsbG8="}},{"inlineData":{"mimeType":"application/pdf","data":"JVBE"}},{"fileData":{"mimeType":"video/mp4","fileUri":"gs://x"}}]}]}`
	m, res := tr(t, body, gemOpts{stripParts: true})
	parts := msgs(m)[0]["content"].([]any)
	if len(parts) != 5 || !res.vision {
		t.Fatalf("parts %v", parts)
	}
	img := parts[1].(map[string]any)["image_url"].(map[string]any)["url"]
	if img != "data:image/png;base64,QUJD" {
		t.Fatalf("image %v", img)
	}
	if parts[2].(map[string]any)["text"] != "hello" || !strings.Contains(parts[3].(map[string]any)["text"].(string), "application/pdf") {
		t.Fatalf("parts %v", parts)
	}
	if e := trErr(t, body, gemOpts{}); e.status != 400 || !strings.Contains(e.msg, "parts[3]") {
		t.Fatalf("%+v", e)
	}
}

func TestGeminiRejects(t *testing.T) {
	for _, body := range []string{
		`{"contents":[{"parts":[{"text":"x"}]}],"generationConfig":{"candidateCount":2}}`,
		`{"contents":[{"parts":[{"text":"x"}]}],"cachedContent":"cachedContents/1"}`,
		`{"contents":[{"parts":[{"text":"x"}]}],"tools":[{"googleSearch":{}}]}`,
		`{"contents":[{"parts":[{"text":"x"}]}],"generationConfig":{"responseModalities":["IMAGE"]}}`,
		`{"contents":[{"parts":[{"text":"x"}]}],"generationConfig":{"responseMimeType":"text/x-enum"}}`,
		`{"nocontents":1}`,
		`[1]`,
	} {
		if e := trErr(t, body, gemOpts{}); e.status != 400 {
			t.Fatalf("%s: %+v", body, e)
		}
	}
	// builtin next to functions is dropped silently
	m, _ := tr(t, `{"contents":[{"parts":[{"text":"x"}]}],"tools":[{"googleSearch":{}},{"functionDeclarations":[{"name":"f"}]}]}`, gemOpts{})
	if len(m["tools"].([]any)) != 1 {
		t.Fatal("builtin not dropped")
	}
}

func TestGeminiToolsAndConfig(t *testing.T) {
	body := `{"contents":[{"parts":[{"text":"x"}]}],
	 "tools":[{"functionDeclarations":[{"name":"1st.tool","description":"d","parameters":{"type":"OBJECT","properties":{"a":{"type":"STRING","nullable":true}},"required":["a","zz"]}},
	   {"name":"b","parametersJsonSchema":{"type":"object","properties":{"q":{"type":"string"}}}},{"name":"c"},{"name":"b"}]}],
	 "toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["1st.tool","b"]}}}`
	m, res := tr(t, body, gemOpts{})
	tools := m["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools filtered by allowedFunctionNames: %v", tools)
	}
	f0 := tools[0].(map[string]any)["function"].(map[string]any)
	if f0["name"] != "_1st_tool" || f0["description"] != "d" {
		t.Fatalf("%v", f0)
	}
	p := f0["parameters"].(map[string]any)
	if p["type"] != "object" || len(p["required"].([]any)) != 1 {
		t.Fatalf("schema %v", p)
	}
	if ty := p["properties"].(map[string]any)["a"].(map[string]any)["type"].([]any); ty[0] != "string" || ty[1] != "null" {
		t.Fatalf("nullable %v", ty)
	}
	if m["tool_choice"] != "required" || res.g.names["_1st_tool"] != "1st.tool" {
		t.Fatalf("%v %v", m["tool_choice"], res.g.names)
	}
	m, _ = tr(t, `{"contents":[{"parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[{"name":"f"}]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f"]}}}`, gemOpts{})
	if tc := m["tool_choice"].(map[string]any); tc["function"].(map[string]any)["name"] != "f" {
		t.Fatal("single allowed name")
	}
	m, _ = tr(t, `{"contents":[{"parts":[{"text":"x"}]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, gemOpts{})
	if _, ok := m["tool_choice"]; ok {
		t.Fatal("tool_choice without tools")
	}
}

const toolHistory = `{"contents":[
 {"role":"user","parts":[{"text":"weather in a and b?"}]},
 {"role":"model","parts":[{"functionCall":{"name":"get","args":{"c":"a"}},"thoughtSignature":"SIG1"},{"functionCall":{"name":"get","args":{"c":"b"}}}]},
 {"role":"user","parts":[{"functionResponse":{"name":"get","response":{"output":"sunny"}}},{"functionResponse":{"name":"get","response":{"t":1}}}]}
]}`

func TestGeminiToolHistoryAndSignature(t *testing.T) {
	m, res := tr(t, toolHistory, gemOpts{})
	ms := msgs(m)
	if len(ms) != 4 {
		t.Fatalf("messages: %v", ms)
	}
	a := ms[1]
	if a["role"] != "assistant" || a["content"] != nil || a["reasoning_opaque"] != "SIG1" {
		t.Fatalf("assistant %v", a)
	}
	calls := a["tool_calls"].([]any)
	id0 := calls[0].(map[string]any)["id"].(string)
	id1 := calls[1].(map[string]any)["id"].(string)
	if id0 == id1 || calls[0].(map[string]any)["function"].(map[string]any)["arguments"] != `{"c":"a"}` {
		t.Fatalf("calls %v", calls)
	}
	if ms[2]["tool_call_id"] != id0 || ms[2]["content"] != "sunny" || ms[3]["tool_call_id"] != id1 || ms[3]["content"] != `{"t":1}` {
		t.Fatalf("tool msgs %v %v", ms[2], ms[3])
	}
	if res.initiator != "agent" {
		t.Fatal("initiator")
	}
	// deterministic ids and a stable prefix when the conversation grows
	out1, _, _ := translateGemini([]byte(toolHistory), nil, gemOpts{upModel: "gemini-x"})
	out2, _, _ := translateGemini([]byte(toolHistory), nil, gemOpts{upModel: "gemini-x"})
	if !bytes.Equal(out1, out2) {
		t.Fatal("not deterministic")
	}
	longer := strings.TrimSuffix(strings.TrimSpace(toolHistory), "]}") + `,{"role":"model","parts":[{"text":"ok"}]},{"role":"user","parts":[{"text":"thanks"}]}]}`
	out3, _, _ := translateGemini([]byte(longer), nil, gemOpts{upModel: "gemini-x"})
	cut := bytes.LastIndex(out1, []byte(`]`))
	if !bytes.HasPrefix(out3, out1[:cut]) {
		t.Fatalf("prefix changed:\n%s\n%s", out1, out3)
	}
}

func TestGeminiPairingEdgeCases(t *testing.T) {
	// client ids, a missing result, an orphan result, results arriving out of order
	body := `{"contents":[
	 {"role":"user","parts":[{"text":"go"}]},
	 {"role":"model","parts":[{"functionCall":{"id":"A1","name":"x","args":{}}},{"functionCall":{"id":"B1","name":"y"}},{"functionCall":{"name":"z"}}]},
	 {"role":"user","parts":[{"functionResponse":{"id":"B1","name":"y","response":{"result":"yy"}}},{"functionResponse":{"id":"A1","name":"A1","response":{"result":"xx"}}},{"text":"and?"}]},
	 {"role":"user","parts":[{"functionResponse":{"name":"ghost","response":{"result":"boo"}}}]}
	]}`
	m, _ := tr(t, body, gemOpts{})
	ms := msgs(m)
	roles := []string{}
	for _, x := range ms {
		roles = append(roles, x["role"].(string))
	}
	if strings.Join(roles, ",") != "user,assistant,tool,tool,tool,user,user" {
		t.Fatalf("roles %v", roles)
	}
	if ms[2]["tool_call_id"] != "A1" || ms[3]["tool_call_id"] != "B1" || !strings.HasPrefix(ms[4]["content"].(string), "(no result") {
		t.Fatalf("order/placeholder: %v %v %v", ms[2], ms[3], ms[4])
	}
	if !strings.Contains(ms[6]["content"].(string), "[tool result ghost] boo") {
		t.Fatalf("orphan: %v", ms[6])
	}
}

func TestGeminiJSONOutputHint(t *testing.T) {
	body := `{"systemInstruction":"S","contents":[{"parts":[{"text":"x"}]}],"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{"a":{"type":"STRING"}}}}}`
	m, _ := tr(t, body, gemOpts{})
	sys := msgs(m)[0]["content"].(string)
	if !strings.HasPrefix(sys, "S\n\nRespond with only a single JSON value") || !strings.Contains(sys, `{"type":"object","properties":{"a":{"type":"string"}}}`) {
		t.Fatalf("hint: %q", sys)
	}
	if rf := m["response_format"].(map[string]any); rf["type"] != "json_schema" {
		t.Fatal("response_format still sent")
	}
	m, _ = tr(t, body, gemOpts{upModel: "gpt-4.1"})
	if msgs(m)[0]["content"] != "S" {
		t.Fatal("hint only for gemini models")
	}
}

func TestGeminiTailFixes(t *testing.T) {
	m, _ := tr(t, `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"QQ=="}}]}]}`, gemOpts{})
	parts := msgs(m)[0]["content"].([]any)
	if parts[len(parts)-1].(map[string]any)["text"] != "." {
		t.Fatal("no-text fix")
	}
	m, res := tr(t, `{"contents":[{"role":"user","parts":[{"text":"a"}]},{"role":"model","parts":[{"text":"b"}]}]}`, gemOpts{})
	ms := msgs(m)
	if ms[len(ms)-1]["content"] != "Continue." || res.initiator != "agent" {
		t.Fatal("gemini trailing assistant")
	}
	m, _ = tr(t, `{"contents":[{"role":"user","parts":[{"text":"a"}]},{"role":"model","parts":[{"text":"b"}]}]}`, gemOpts{upModel: "claude-x"})
	if ms := msgs(m); ms[len(ms)-1]["role"] != "assistant" {
		t.Fatal("prefill must be kept for non-gemini")
	}
}

func TestGeminiSessionKey(t *testing.T) {
	_, a := tr(t, `{"contents":[{"role":"user","parts":[{"text":"1"}]}]}`, gemOpts{clientModel: "m"})
	_, b := tr(t, `{"contents":[{"role":"user","parts":[{"text":"1"}]},{"role":"model","parts":[{"text":"2"}]},{"role":"user","parts":[{"text":"3"}]}]}`, gemOpts{clientModel: "m"})
	_, c := tr(t, `{"contents":[{"role":"user","parts":[{"text":"X"}]}]}`, gemOpts{clientModel: "m"})
	if a.sess != b.sess || a.sess == c.sess {
		t.Fatal("session fingerprint")
	}
}

func FuzzGeminiTranslate(f *testing.F) {
	f.Add(toolHistory)
	f.Add(`{"contents":[{"parts":[{"text":"x"},{"inlineData":{"mimeType":"image/png","data":"QQ=="}}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"OBJECT","anyOf":[{"type":"STRING"}]}}]}]}`)
	f.Fuzz(func(t *testing.T, s string) {
		if !json.Valid([]byte(s)) {
			return
		}
		out, _, err := translateGemini([]byte(s), nil, gemOpts{upModel: "gemini-x", stripParts: true})
		if err == nil && !json.Valid(out) {
			t.Fatalf("invalid output for %s:\n%s", s, out)
		}
	})
}

// --- schema ---

func cleanStr(t *testing.T, s string, gemini bool) string {
	t.Helper()
	n, ok := parseONode([]byte(s), span{0, len(s)}, 0)
	if !ok {
		t.Fatal("parse")
	}
	if cleanSchema(n, gemini) {
		t.Fatalf("did not converge: %s", s)
	}
	return string(n.bytes())
}

func TestSchemaRules(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"type":"OBJECT","properties":{"b":{"type":"STRING"},"a":{"type":"INTEGER"}},"propertyOrdering":["a","b"]}`,
			`{"type":"object","properties":{"a":{"type":"integer"},"b":{"type":"string"}}}`},
		{`{"type":"object","anyOf":[{"properties":{"x":{"type":"string"}}},{"properties":{"y":{"type":"number"}}}],"required":["x"]}`,
			`{"type":"object","properties":{"x":{"type":"string"},"y":{"type":"number"}}}`},
		{`{"type":"object","properties":{"t":{"type":"array","prefixItems":[{"type":"string"},{"type":"string"}]},"e":{"type":"string","enum":["","a"]},"n":{"type":"array"},"s":"just text","enum":{"type":"string"}},"required":["t","missing"]}`,
			`{"type":"object","properties":{"t":{"type":"array","items":{"type":"string"}},"e":{"type":"string","enum":["a"]},"n":{"type":"array","items":{}},"s":{"type":"string","description":"just text"},"enum":{"type":"string"}},"required":["t"]}`},
		{`{"$schema":"x","type":"object","properties":{"u":{"anyOf":[{"enum":["a","b"]},{"anyOf":[{"type":"integer"}]}],"type":"string"}}}`,
			`{"type":"object","properties":{"u":{"anyOf":[{"enum":["a","b"],"type":"string"},{"type":"integer"}]}}}`},
		// enum deep under a union (discriminated union), nulls ignored, mixed dropped
		{`{"type":"object","properties":{"op":{"anyOf":[{"type":"object","properties":{"kind":{"enum":["align",null]}}},{"type":"object","properties":{"kind":{"enum":["a",1]}}}]}}}`,
			`{"type":"object","properties":{"op":{"anyOf":[{"type":"object","properties":{"kind":{"enum":["align",null],"type":"string"}}},{"type":"object","properties":{"kind":{}}}]}}}`},
		// enum on an array moves to a created items; an enum outside unions is typed
		{`{"type":"object","properties":{"tags":{"type":"array","enum":["x","y"]},"level":{"enum":[1,2]}}}`,
			`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string","enum":["x","y"]}},"level":{"enum":[1,2],"type":"integer"}}}`},
		// a type list with empty items needs typed items
		{`{"type":"object","properties":{"l":{"type":["ARRAY","NULL"],"items":{}}}}`,
			`{"type":"object","properties":{"l":{"type":["array","null"],"items":{"type":"string"}}}}`},
		// anyOf beside properties gains type object; a typeless tuple gains type array
		{`{"type":"object","properties":{"e":{"properties":{"op":{"type":"string"}},"anyOf":[{"required":["op"]}]},"p":{"prefixItems":[{"type":"number"}]}}}`,
			`{"type":"object","properties":{"e":{"properties":{"op":{"type":"string"}},"type":"object"},"p":{"items":{"type":"number"},"type":"array"}}}`},
		// review fixes (each output shape returned 200 on replay)
		// properties, items and prefixItems without a type: prefixItems goes to the array branch too
		{`{"type":"object","properties":{"p":{"properties":{"a":{"type":"string"}},"items":{},"prefixItems":[{"type":"string"}]}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"array","items":{}},{}]}}}`},
		// items left beside an anyOf: each branch gets the array constraints
		{`{"type":"object","properties":{"p":{"type":"array","items":{"type":"string"},"anyOf":[{"minItems":1},{"maxItems":0}]}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"array","items":{"type":"string"},"minItems":1},{},{"type":"array","items":{"type":"string"},"maxItems":0},{}]}}}`},
		// items without a type beside a oneOf: the anyOf goes beside it
		{`{"type":"object","properties":{"p":{"items":{"type":"string"},"oneOf":[{"minItems":1},{"maxItems":0}]}}}`,
			`{"type":"object","properties":{"p":{"oneOf":[{"minItems":1},{"maxItems":0}],"anyOf":[{"type":"array","items":{"type":"string"}},{}]}}}`},
		// a type list split beside a oneOf
		{`{"type":"object","properties":{"p":{"type":["string","array"],"items":{"type":"string"},"oneOf":[{"minLength":1}]}}}`,
			`{"type":"object","properties":{"p":{"oneOf":[{"minLength":1}],"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}]}}}`},
		// an out-of-range number (rejected as a literal) leaves the enum
		{`{"type":"object","properties":{"p":{"type":["number","array"],"enum":[1e400,1],"items":{}}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"number","enum":[1]},{"type":"array","items":{}}]}}}`},
		// empty properties on a scalar type are accepted and kept
		{`{"type":"object","properties":{"p":{"type":"string","properties":{}}}}`,
			`{"type":"object","properties":{"p":{"type":"string","properties":{}}}}`},
		// 2026-12-03 replay of rejected tool schemas (internal proxy captures): each output shape returned 200
		// properties without a type gain object
		{`{"type":"OBJECT","properties":{"p":{"type":"ARRAY","items":{"properties":{"color":{"type":"STRING"}}}}}}`,
			`{"type":"object","properties":{"p":{"type":"array","items":{"properties":{"color":{"type":"string"}},"type":"object"}}}}`},
		// items without a type: anyOf array | any, array constraints in the array branch
		{`{"type":"object","properties":{"rows":{"description":"d","minItems":1,"items":{"type":"array","items":{"type":"string"}}}}}`,
			`{"type":"object","properties":{"rows":{"description":"d","anyOf":[{"type":"array","items":{"type":"array","items":{"type":"string"}},"minItems":1},{}]}}}`},
		// a type list with array splits into anyOf, constraints follow their type
		{`{"type":"object","properties":{"prompt":{"description":"d","type":["string","array"],"items":{"type":"string"},"minLength":1}}}`,
			`{"type":"object","properties":{"prompt":{"description":"d","anyOf":[{"type":"string","minLength":1},{"type":"array","items":{"type":"string"}}]}}}`},
		// all six types listed
		{`{"type":"object","properties":{"a":{"type":"array","items":{"items":{"type":"string"},"type":["null","boolean","object","array","number","string"]}}}}`,
			`{"type":"object","properties":{"a":{"type":"array","items":{"anyOf":[{"type":"null"},{"type":"boolean"},{"type":"object"},{"type":"array","items":{"type":"string"}},{"type":"number"},{"type":"string"}]}}}}`},
		// a string type carrying properties gains an object branch
		{`{"type":"OBJECT","properties":{"sel":{"type":"ARRAY","items":{"properties":{"address":{"type":"STRING"}},"required":["address"],"type":"STRING"}}},"required":["sel"]}`,
			`{"type":"object","properties":{"sel":{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"object","properties":{"address":{"type":"string"}},"required":["address"]}]}}},"required":["sel"]}`},
		// a nullable object list is accepted as is
		{`{"type":"object","properties":{"o":{"type":["object","null"],"properties":{"x":{"type":"string"}}}}}`,
			`{"type":"object","properties":{"o":{"type":["object","null"],"properties":{"x":{"type":"string"}}}}}`},
		// a list of scalar types is accepted as is
		{`{"type":"object","properties":{"v":{"type":["string","number"]}}}`,
			`{"type":"object","properties":{"v":{"type":["string","number"]}}}`},
		// properties and items without a type: object | array | any
		{`{"type":"object","properties":{"p":{"properties":{"a":{"type":"string"}},"items":{"type":"string"}}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"array","items":{"type":"string"}},{}]}}}`},
		// enum values follow their branch, non-integers leave integer
		{`{"type":"object","properties":{"p":{"type":["integer","string","array"],"enum":[1,2.5,"x"],"items":{"type":"string"}}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"integer","enum":[1]},{"type":"string","enum":["x"]},{"type":"array","items":{"type":"string"}}]}}}`},
		// an enum on [string, array] stays with the string branch
		{`{"type":"object","properties":{"p":{"type":["string","array"],"enum":["a","b"]}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"string","enum":["a","b"]},{"type":"array","items":{}}]}}}`},
		// items without a type: other constraints go to the second branch
		{`{"type":"object","properties":{"p":{"items":{"type":"string"},"enum":["a"],"format":"x","minLength":2}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"array","items":{"type":"string"}},{"minLength":2,"format":"x","enum":["a"],"type":"string"}]}}}`},
		// nullable string carrying properties
		{`{"type":"object","properties":{"p":{"type":"STRING","nullable":true,"properties":{"x":{"type":"STRING"}}}}}`,
			`{"type":"object","properties":{"p":{"anyOf":[{"type":"string"},{"type":"null"},{"type":"object","properties":{"x":{"type":"string"}}}]}}}`},
	}
	for _, c := range cases {
		if got := cleanStr(t, c.in, true); got != c.want {
			t.Errorf("\n in  %s\n got %s\nwant %s", c.in, got, c.want)
		}
		// idempotent
		if again := cleanStr(t, cleanStr(t, c.in, true), true); again != cleanStr(t, c.in, true) {
			t.Errorf("not idempotent: %s", c.in)
		}
	}
	// layer B is gemini-only
	if got := cleanStr(t, `{"type":"object","properties":{"n":{"type":"array"}}}`, false); got != `{"type":"object","properties":{"n":{"type":"array"}}}` {
		t.Fatalf("B layer ran for non-gemini: %s", got)
	}
}

// --- response transcoding ---

func runStream(chunks []string, g *gemReq, array bool) string {
	f := newGemStream(g, array, "fallback-model", "rid")
	var out []byte
	for _, c := range chunks {
		out = append(out, f.feed([]byte(c))...)
	}
	return string(append(out, f.flush(nil)...))
}

// splits returns the stream fed whole, at every byte, and at random cuts.
func checkSplits(t *testing.T, upstream string, g *gemReq, array bool) string {
	t.Helper()
	want := runStream([]string{upstream}, g, array)
	for i := 1; i < len(upstream); i++ {
		if got := runStream([]string{upstream[:i], upstream[i:]}, g, array); got != want {
			t.Fatalf("split at %d differs:\n%s\nwant\n%s", i, got, want)
		}
	}
	r := rand.New(rand.NewSource(1))
	for n := 0; n < 200; n++ {
		var parts []string
		rest := upstream
		for len(rest) > 0 {
			k := 1 + r.Intn(min(len(rest), 40))
			parts = append(parts, rest[:k])
			rest = rest[k:]
		}
		if got := runStream(parts, g, array); got != want {
			t.Fatalf("random split differs")
		}
	}
	return want
}

func sseEvents(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range strings.Split(s, "\n\n") {
		if ev == "" {
			continue
		}
		if !strings.HasPrefix(ev, "data: ") {
			t.Fatalf("bad frame %q", ev)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ev[6:]), &m); err != nil {
			t.Fatalf("bad json %q", ev)
		}
		out = append(out, m)
	}
	return out
}

func partsOf(ev map[string]any) []map[string]any {
	c := ev["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)
	var out []map[string]any
	for _, p := range c {
		out = append(out, p.(map[string]any))
	}
	return out
}

const upToolStream = "data: {\"choices\":[],\"id\":\"\",\"prompt_filter_results\":[]}\n\n" +
	"data: {\"id\":\"chat1\",\"model\":\"gemini-x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Let me check.\",\"role\":\"assistant\"}}]}\n\n" +
	"data: {\"id\":\"chat1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_opaque\":\"OPQ1\",\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"_1st_tool\",\"arguments\":\"\"}}]}}]}\n\n" +
	"data: {\"id\":\"chat1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"c\\\":\"}}]}}]}\n\n" +
	"data: {\"id\":\"chat1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"a\\\"}\"}},{\"index\":1,\"id\":\"call_b\",\"function\":{\"name\":\"get\",\"arguments\":\"{}\"}}]}}]}\n\n" +
	"data: {\"id\":\"chat1\",\"choices\":[{\"index\":0,\"finish_reason\":\"tool_calls\",\"delta\":{}}]}\n\n" +
	"data: {\"id\":\"chat1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":7,\"total_tokens\":17,\"completion_tokens_details\":{\"reasoning_tokens\":3},\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n" +
	"data: [DONE]\n\n"

func TestGeminiStreamTools(t *testing.T) {
	g := &gemReq{names: map[string]string{"_1st_tool": "1st.tool"}}
	out := checkSplits(t, upToolStream, g, false)
	evs := sseEvents(t, out)
	if len(evs) != 3 {
		t.Fatalf("events: %s", out)
	}
	if p := partsOf(evs[0]); p[0]["text"] != "Let me check." {
		t.Fatal("text")
	}
	calls := partsOf(evs[1])
	if len(calls) != 2 {
		t.Fatalf("calls completed by the same delta share one chunk: %s", out)
	}
	fc := calls[0]["functionCall"].(map[string]any)
	if fc["name"] != "1st.tool" || fc["id"] != "call_a" || fc["args"].(map[string]any)["c"] != "a" || calls[0]["thoughtSignature"] != "OPQ1" {
		t.Fatalf("call 0: %v", calls[0])
	}
	if _, ok := calls[1]["thoughtSignature"]; ok {
		t.Fatal("only the first call carries the signature")
	}
	last := evs[2]
	c0 := last["candidates"].([]any)[0].(map[string]any)
	um := last["usageMetadata"].(map[string]any)
	if c0["finishReason"] != "STOP" || um["promptTokenCount"] != 10.0 || um["candidatesTokenCount"] != 4.0 || um["thoughtsTokenCount"] != 3.0 || um["cachedContentTokenCount"] != 4.0 {
		t.Fatalf("final: %v", last)
	}
	if last["responseId"] != "chat1" || last["modelVersion"] != "gemini-x" {
		t.Fatal("ids")
	}
	// array form: one valid JSON array with the same elements
	arr := checkSplits(t, upToolStream, g, true)
	var elems []map[string]any
	if err := json.Unmarshal([]byte(arr), &elems); err != nil || len(elems) != 3 {
		t.Fatalf("array form: %v %s", err, arr)
	}
}

// upDelta is one chat delta carrying the given tool_calls JSON.
func upDelta(extra, calls string) string {
	return `data: {"id":"c9","model":"gemini-x","choices":[{"index":0,"delta":{` + extra + `"tool_calls":[` + calls + `]}}]}` + "\n\n"
}

// Copilot sends parallel calls one after another, seconds apart. Each call goes
// to the client as soon as its arguments are complete, not at finish_reason.
func TestGeminiStreamToolsSentWhenComplete(t *testing.T) {
	deltas := []string{
		upDelta(`"reasoning_opaque":"SIG",`, `{"index":0,"id":"call_0","type":"function","function":{"name":"put","arguments":"{\"s\":\"a}\\\"{\"}"}}`),
		upDelta("", `{"index":1,"id":"call_1","type":"function","function":{"name":"put","arguments":"{\"s\":"}}`),
		upDelta("", `{"index":1,"function":{"arguments":"\"b\"}"}}`),
		upDelta("", `{"index":2,"id":"call_2","type":"function","function":{"name":"put","arguments":"{}"}}`),
		"data: {\"id\":\"c9\",\"choices\":[{\"index\":0,\"finish_reason\":\"tool_calls\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n",
	}
	f := newGemStream(&gemReq{}, false, "m", "r")
	want := []string{"call_0", "", "call_1", "call_2", ""} // call sent by each delta
	var all []byte
	for i, d := range deltas {
		out := f.feed([]byte(d))
		all = append(all, out...)
		evs := sseEvents(t, string(out))
		var ids []string
		for _, ev := range evs {
			for _, p := range partsOf(ev) {
				if fc, ok := p["functionCall"].(map[string]any); ok {
					ids = append(ids, fc["id"].(string))
				}
			}
		}
		if got := strings.Join(ids, ","); got != want[i] {
			t.Fatalf("delta %d sent %q, want %q:\n%s", i, got, want[i], out)
		}
	}
	all = append(all, f.flush(nil)...)
	evs := sseEvents(t, string(all))
	if len(evs) != 4 {
		t.Fatalf("want 3 call chunks + final: %s", all)
	}
	p0 := partsOf(evs[0])[0]
	if p0["thoughtSignature"] != "SIG" || p0["functionCall"].(map[string]any)["args"].(map[string]any)["s"] != `a}"{` {
		t.Fatalf("first call: %v", p0)
	}
	if _, ok := partsOf(evs[1])[0]["thoughtSignature"]; ok {
		t.Fatal("only the first call carries the signature")
	}
	if a := partsOf(evs[1])[0]["functionCall"].(map[string]any)["args"].(map[string]any); a["s"] != "b" {
		t.Fatalf("split args: %v", a)
	}
	last := evs[3]
	if last["candidates"].([]any)[0].(map[string]any)["finishReason"] != "STOP" || last["usageMetadata"] == nil {
		t.Fatalf("final: %v", last)
	}
	if _, ok := partsOf(last)[0]["thoughtSignature"]; ok {
		t.Fatal("signature used twice")
	}
	// split anywhere, the client still gets the same calls in the same order
	if got := checkSplits(t, strings.Join(deltas, ""), &gemReq{}, false); !strings.Contains(got, `"call_2"`) {
		t.Fatal(got)
	}
}

// Calls wait for finish_reason when their arguments never close, when an
// earlier call is still open, and whenever web search may need the whole set.
func TestGeminiStreamToolsHeld(t *testing.T) {
	cases := []struct {
		name  string
		g     *gemReq
		delta string
	}{
		{"garbage after object", &gemReq{}, upDelta("", `{"index":0,"id":"a","function":{"name":"f","arguments":"{} x"}}`)},
		{"array args", &gemReq{}, upDelta("", `{"index":0,"id":"a","function":{"name":"f","arguments":"[1]"}}`)},
		{"no name yet", &gemReq{}, upDelta("", `{"index":0,"id":"a","function":{"arguments":"{}"}}`)},
		{"earlier call open", &gemReq{}, upDelta("", `{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\":"}},{"index":1,"id":"b","function":{"name":"f","arguments":"{}"}}`)},
		{"web search on", &gemReq{searchName: "web_search"}, upDelta("", `{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}}`)},
	}
	for _, c := range cases {
		f := newGemStream(c.g, false, "m", "r")
		if out := f.feed([]byte(c.delta)); strings.Contains(string(out), "functionCall") {
			t.Fatalf("%s: sent early: %s", c.name, out)
		}
	}
}

// Arguments cut into three deltas at every pair of positions: the call goes
// out exactly once, in the delta holding the closing brace, with its args intact.
func TestGeminiStreamToolsArgSplits(t *testing.T) {
	args := `{"s":"a}\\\"{[","n":[1,{"k":"]"}],"u":"\u00e9"}`
	var want map[string]any
	if err := json.Unmarshal([]byte(args), &want); err != nil {
		t.Fatal(err)
	}
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	for i := 0; i <= len(args); i++ {
		for j := i; j <= len(args); j++ {
			parts := []string{args[:i], args[i:j], args[j:]}
			f := newGemStream(&gemReq{}, false, "m", "r")
			sentAt := -1
			var out []byte
			for k, p := range parts {
				calls := `{"index":0,"function":{"arguments":` + q(p) + `}}`
				if k == 0 {
					calls = `{"index":0,"id":"c","function":{"name":"f","arguments":` + q(p) + `}}`
				}
				o := f.feed([]byte(upDelta("", calls)))
				if strings.Contains(string(o), "functionCall") {
					if sentAt >= 0 {
						t.Fatalf("%d,%d: sent twice", i, j)
					}
					sentAt = k
				}
				out = append(out, o...)
			}
			last := 2
			for last > 0 && parts[last] == "" {
				last--
			}
			if sentAt != last {
				t.Fatalf("%d,%d: sent in delta %d, want %d", i, j, sentAt, last)
			}
			fc := partsOf(sseEvents(t, string(out))[0])[0]["functionCall"].(map[string]any)
			if got, _ := json.Marshal(fc["args"]); string(got) != func() string { b, _ := json.Marshal(want); return string(b) }() {
				t.Fatalf("%d,%d: args %s", i, j, got)
			}
		}
	}
}

// Held calls still come out at finish, after the ones already sent, in order.
func TestGeminiStreamToolsHeldThenFlushed(t *testing.T) {
	up := upDelta(`"reasoning_opaque":"S",`, `{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\":1}"}}`) +
		upDelta("", `{"index":1,"id":"b","function":{"name":"g","arguments":"{} junk"}}`) +
		upDelta("", `{"index":2,"id":"c","function":{"name":"h","arguments":"{\"y\":2}"}}`) +
		"data: {\"choices\":[{\"index\":0,\"finish_reason\":\"tool_calls\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"
	evs := sseEvents(t, runStream([]string{up}, &gemReq{}, false))
	var got []string
	for _, ev := range evs {
		for _, p := range partsOf(ev) {
			if fc, ok := p["functionCall"].(map[string]any); ok {
				a, _ := json.Marshal(fc["args"])
				got = append(got, fc["id"].(string)+string(a))
			}
		}
	}
	if strings.Join(got, " ") != `a{"x":1} b{} c{"y":2}` || len(evs) != 3 {
		t.Fatalf("%v (%d events)", got, len(evs))
	}
}

func TestGeminiCometVersion(t *testing.T) {
	up := "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"
	for _, ev := range sseEvents(t, runStream([]string{up}, &gemReq{}, false)) {
		if ev["cometVersion"] != buildVersion {
			t.Fatalf("no cometVersion: %v", ev)
		}
	}
	out, _, _ := gemConvertJSON(nil, []byte(`{"id":"r","model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"content":"hi"}}]}`), &gemReq{}, "m", "r")
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil || m["cometVersion"] != buildVersion {
		t.Fatalf("non-streaming: %v %s", err, out)
	}
}

func TestGeminiStreamSignatureWithoutTools(t *testing.T) {
	up := "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\",\"reasoning_opaque\":\"S2\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"finish_reason\":\"length\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"
	evs := sseEvents(t, checkSplits(t, up, &gemReq{}, false))
	last := evs[len(evs)-1]
	p := partsOf(last)
	if p[0]["thoughtSignature"] != "S2" || last["candidates"].([]any)[0].(map[string]any)["finishReason"] != "MAX_TOKENS" {
		t.Fatalf("%v", last)
	}
}

func TestGeminiStreamEndings(t *testing.T) {
	// truncated: no finish, no usage, then EOF
	evs := sseEvents(t, runStream([]string{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n"}, &gemReq{}, false))
	if e := evs[len(evs)-1]["error"].(map[string]any); e["status"] != "UNAVAILABLE" {
		t.Fatalf("%v", evs)
	}
	// refused: empty choices + usage, nothing produced
	evs = sseEvents(t, runStream([]string{"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n"}, &gemReq{}, false))
	if evs[0]["promptFeedback"] == nil {
		t.Fatalf("%v", evs)
	}
	// mid-stream upstream error
	evs = sseEvents(t, runStream([]string{"data: {\"error\":{\"message\":\"boom\"}}\n\n"}, &gemReq{}, false))
	if e := evs[0]["error"].(map[string]any); !strings.Contains(e["message"].(string), "boom") {
		t.Fatalf("%v", evs)
	}
	// empty finish_reason strings are not an ending; CRLF and comments tolerated
	out := runStream([]string{": c\r\ndata: {\"choices\":[{\"index\":0,\"finish_reason\":\"\",\"delta\":{\"content\":\"x\"}}]}\r\n\r\ndata: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\",\"delta\":{}}]}\r\n\r\ndata: [DONE]\r\n\r\n"}, &gemReq{}, false)
	evs = sseEvents(t, out)
	if len(evs) != 2 || partsOf(evs[0])[0]["text"] != "x" {
		t.Fatalf("%s", out)
	}
	// idle timeout error
	f := newGemStream(&gemReq{}, false, "m", "r")
	f.feed([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n"))
	if !strings.Contains(string(f.flush(errIdle)), "DEADLINE_EXCEEDED") {
		t.Fatal("idle")
	}
	// array form with no events at all
	if got := runStream(nil, &gemReq{}, true); !json.Valid([]byte(got)) {
		t.Fatalf("array empty: %q", got)
	}
}

func TestGeminiConvertJSON(t *testing.T) {
	body := `{"id":"r1","model":"gemini-x","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"hm","reasoning_opaque":"SIGX","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}},{"id":"c2","function":{"name":"g","arguments":"not json"}}]}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`
	out, u, ok := gemConvertJSON(nil, []byte(body), &gemReq{}, "m", "rid")
	if !ok || !u.ok {
		t.Fatal("convert")
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	p := partsOf(m)
	if p[0]["text"] != "hm" || p[1]["thoughtSignature"] != "SIGX" || len(p[2]["functionCall"].(map[string]any)["args"].(map[string]any)) != 0 {
		t.Fatalf("%s", out)
	}
	if m["responseId"] != "r1" || m["usageMetadata"].(map[string]any)["totalTokenCount"] != 7.0 {
		t.Fatalf("%s", out)
	}
	out, _, _ = gemConvertJSON(nil, []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"plain","reasoning_opaque":"S"}}]}`), &gemReq{}, "m", "rid")
	_ = json.Unmarshal(out, &m)
	if partsOf(m)[0]["thoughtSignature"] != "S" {
		t.Fatalf("sig on text: %s", out)
	}
}

// --- integration with the fake upstream ---

func gdo(t *testing.T, h *harness, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("x-goog-api-key", "gho_aaa")
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestGeminiEndToEndSignatureRoundTrip(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	turn1 := `{"contents":[{"role":"user","parts":[{"text":"weather?"}]}],"tools":[{"functionDeclarations":[{"name":"get","parameters":{"type":"OBJECT","properties":{"c":{"type":"STRING"}}}}]}]}`
	sse := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_opaque\":\"OPQ1\",\"tool_calls\":[{\"index\":0,\"id\":\"call_up\",\"function\":{\"name\":\"get\",\"arguments\":\"{\\\"c\\\":\\\"a\\\"}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"finish_reason\":\"tool_calls\",\"delta\":{}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n"
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{sse}})
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:streamGenerateContent?alt=sse", turn1, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	evs := sseEvents(t, out)
	call := partsOf(evs[0])[0]
	if call["thoughtSignature"] != "OPQ1" || call["functionCall"].(map[string]any)["id"] != "call_up" {
		t.Fatalf("turn 1: %s", out)
	}
	r1 := h.f.requests("/chat/completions")[0]
	if r1.header.Get("Accept") != "text/event-stream" || r1.header.Get("X-Initiator") != "user" || r1.header.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("headers %v", r1.header)
	}
	// turn 2: the client echoes the call (with its id and signature) and the result
	callJSON, _ := json.Marshal(call)
	turn2 := `{"contents":[{"role":"user","parts":[{"text":"weather?"}]},{"role":"model","parts":[` + string(callJSON) + `]},` +
		`{"role":"user","parts":[{"functionResponse":{"id":"call_up","name":"get","response":{"output":"sunny"}}}]}],` +
		`"tools":[{"functionDeclarations":[{"name":"get","parameters":{"type":"OBJECT","properties":{"c":{"type":"STRING"}}}}]}]}`
	h.f.push("gho_aaa", reply{status: 200, body: `{"id":"c2","choices":[{"finish_reason":"stop","message":{"content":"Sunny."}}],"usage":{"prompt_tokens":20,"completion_tokens":2}}`})
	resp, out = gdo(t, h, "/v1beta/models/gemini-x:generateContent", turn2, nil)
	if resp.StatusCode != 200 || !strings.Contains(out, `"text":"Sunny."`) || resp.Header.Get("Content-Length") == "" {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	reqs := h.f.requests("/chat/completions")
	r2 := reqs[len(reqs)-1]
	var body map[string]any
	_ = json.Unmarshal(r2.body, &body)
	ms := msgs(body)
	if ms[1]["reasoning_opaque"] != "OPQ1" || ms[1]["tool_calls"].([]any)[0].(map[string]any)["id"] != "call_up" || ms[2]["tool_call_id"] != "call_up" {
		t.Fatalf("turn 2 upstream body: %s", r2.body)
	}
	if r2.header.Get("X-Initiator") != "agent" {
		t.Fatal("initiator")
	}
}

func TestGeminiErrors(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	h.f.push("gho_aaa", reply{status: 400, body: `{"error":{"message":"bad schema","code":"invalid"}}`})
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 400 || !strings.Contains(out, `"status":"INVALID_ARGUMENT"`) || !strings.Contains(out, "bad schema") {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	h.f.push("gho_aaa", reply{status: 402, body: `quota`})
	resp, out = gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 429 || !strings.Contains(out, "RESOURCE_EXHAUSTED") {
		t.Fatalf("402: %d %s", resp.StatusCode, out)
	}
	h.f.push("gho_aaa", reply{status: 429, body: `{"error":{"message":"slow down"}}`})
	resp, out = gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil)
	if resp.StatusCode != 429 || !strings.Contains(out, "slow down") {
		t.Fatalf("429: %d %s", resp.StatusCode, out)
	}
	resp, out = gdo(t, h, "/v1beta/models/gpt-x:generateContent", body, nil)
	if resp.StatusCode != 400 || !strings.Contains(out, "/v1/responses") {
		t.Fatalf("mismatch: %d %s", resp.StatusCode, out)
	}
	resp, _ = gdo(t, h, "/v1beta/models/gemini-x:embedContent", body, nil)
	if resp.StatusCode != 404 {
		t.Fatal("unsupported method")
	}
}

func TestGeminiAuthModelsCount(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	for _, c := range []struct {
		path string
		hdr  map[string]string
		want int
	}{
		{"/v1beta/models/gemini-x:generateContent?key=gho_aaa", map[string]string{"X-Goog-Api-Key": ""}, 200},
		{"/v1/models/gemini-x:generateContent", map[string]string{"X-Goog-Api-Key": "", "Authorization": "Bearer gho_aaa"}, 200},
		{"/v1beta/models/gemini-x:generateContent", map[string]string{"X-Goog-Api-Key": "nope"}, 401},
		{"/v1beta/models/gemini-x:generateContent?key=nope", map[string]string{"X-Goog-Api-Key": ""}, 401},
	} {
		resp, out := gdo(t, h, c.path, body, c.hdr)
		if resp.StatusCode != c.want {
			t.Fatalf("%s: %d %s", c.path, resp.StatusCode, out)
		}
	}
	if strings.Contains(h.logs.String(), "gho_aaa") || strings.Contains(h.logs.String(), "nope") {
		t.Fatal("key leaked into logs")
	}
	get := func(path string, hdr map[string]string) (int, string) {
		req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, _ := http.DefaultClient.Do(req)
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	st, out := get("/v1beta/models", map[string]string{"x-goog-api-key": "gho_aaa"})
	if st != 200 || !strings.Contains(out, `"models/gemini-x"`) || strings.Contains(out, "gpt-x") {
		t.Fatalf("%d %s", st, out)
	}
	if st, out = get("/v1/models?key=gho_aaa", nil); st != 200 || !strings.HasPrefix(out, `{"models":`) {
		t.Fatalf("/v1/models with key: %s", out)
	}
	if st, out = get("/v1/models", map[string]string{"Authorization": "Bearer gho_aaa"}); st != 200 || !strings.HasPrefix(out, `{"object":"list"`) {
		t.Fatalf("/v1/models openai: %d %s", st, out)
	}
	if st, _ = get("/v1beta/models/gemini-x", map[string]string{"x-goog-api-key": "gho_aaa"}); st != 200 {
		t.Fatal("single model")
	}
	if st, out = get("/v1beta/models/nope", map[string]string{"x-goog-api-key": "gho_aaa"}); st != 404 || !strings.Contains(out, "NOT_FOUND") {
		t.Fatalf("missing model: %d %s", st, out)
	}
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:countTokens", body, nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(out, `{"totalTokens":`) {
		t.Fatalf("count: %s", out)
	}
}

func TestGeminiStreamArrayAndKeepalive(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.Keepalive = 40 * 1e6 })
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n", "data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\",\"delta\":{}}]}\n\ndata: [DONE]\n\n"}, gap: 150 * 1e6})
	resp, out := gdo(t, h, "/v1beta/models/gemini-x:streamGenerateContent", `{"contents":[{"parts":[{"text":"x"}]}]}`, nil)
	var arr []map[string]any
	if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &arr) != nil || len(arr) != 2 {
		t.Fatalf("array stream: %q", out)
	}
	h.f.push("gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n", "data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\",\"delta\":{}}]}\n\ndata: [DONE]\n\n"}, gap: 150 * 1e6})
	_, out = gdo(t, h, "/v1beta/models/gemini-x:streamGenerateContent?alt=sse", `{"contents":[{"parts":[{"text":"x"}]}]}`, nil)
	if strings.Contains(out, ": ping") || strings.Count(out, `"text":""`) < 2 {
		t.Fatalf("SSE keepalive should be an empty text chunk: %q", out)
	}
	sseEvents(t, out)
}

// patternPNGB64 is a 16x16 PNG (over minToolImageBytes) whose base64 contains
// "/", so escaped slashes are exercised.
func patternPNGB64(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 37 % 251)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	s := base64.StdEncoding.EncodeToString(buf.Bytes())
	if !strings.Contains(s, "/") || buf.Len() < minToolImageBytes {
		t.Fatalf("fixture: %d bytes, slash=%v", buf.Len(), strings.Contains(s, "/"))
	}
	return s
}

func TestGeminiToolResultDataURLImages(t *testing.T) {
	png := patternPNGB64(t)
	esc := strings.ReplaceAll(png, "/", `\/`)
	// one data URL as a plain field, one inside a serialised JSON string (escaped twice)
	body := `{"contents":[
	 {"role":"user","parts":[{"text":"look"}]},
	 {"role":"model","parts":[{"functionCall":{"id":"c1","name":"view_image","args":{}}}]},
	 {"role":"user","parts":[{"functionResponse":{"id":"c1","name":"view_image","response":{"image":"data:image/png;base64,` + esc + `","note":"[{\"image_url\":\"data:image\\/png;base64,` + strings.ReplaceAll(png, "/", `\\/`) + `\"}]"}}}]}]}`
	if !json.Valid([]byte(body)) {
		t.Fatal("test body invalid")
	}
	out, _, gerr := translateGemini([]byte(body), nil, gemOpts{upModel: "gpt-x"})
	if gerr != nil {
		t.Fatal(gerr.msg)
	}
	s := string(out)
	if !json.Valid(out) || strings.Contains(s, "data:image/png;base64,"+png+`\"`) || !strings.Contains(s, "[image 1 attached]") || !strings.Contains(s, "[image 2 attached]") {
		t.Fatalf("%s", out)
	}
	if strings.Count(s, `"image_url":{"url":"data:image/png;base64,`+png+`"}`) != 2 {
		t.Fatalf("images not attached: %s", out)
	}
}

// Data URL literals in source code a tool returned stay text: too small, or
// not an image (internal proxy, 2026-12-03).
func TestGeminiToolResultDataURLLiteralsKept(t *testing.T) {
	pngB := patternPNGB64(t)
	pngRaw, _ := base64.StdEncoding.DecodeString(pngB)
	b64 := base64.StdEncoding.EncodeToString
	for _, c := range []struct{ mime, data string }{
		{"png", "iVBORw0KGgo="}, // bare PNG signature
		{"gif", "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"},                     // complete 1x1 GIF, too small
		{"png", b64(bytes.Repeat([]byte("not an image "), 64))},                                 // large, not an image
		{"png", b64(append(append([]byte{}, pngRaw[:16]...), bytes.Repeat([]byte{0}, 400)...))}, // PNG signature, no size
		{"webp", b64(append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), 0, 0, 0, 0))},               // header only, too small
	} {
		src := `static final String X = \"data:image/` + c.mime + `;base64,` + c.data + `\";`
		in := []byte(`{"content":"` + src + `"}`)
		out, imgs := extractDataURLImages(in)
		if len(imgs) != 0 || !bytes.Equal(out, in) {
			t.Errorf("%s %.24s moved: %s", c.mime, c.data, out)
		}
	}
	// a paletted PNG with 256 colours: PLTE lies beyond the decoded prefix
	pal := make(color.Palette, 256)
	for i := range pal {
		pal[i] = color.RGBA{uint8(i), uint8(255 - i), uint8(i * 7), 255}
	}
	pimg := image.NewPaletted(image.Rect(0, 0, 200, 200), pal)
	for i := range pimg.Pix {
		pimg.Pix[i] = uint8(i * 31)
	}
	var pbuf bytes.Buffer
	if err := png.Encode(&pbuf, pimg); err != nil {
		t.Fatal(err)
	}
	if _, imgs := extractDataURLImages([]byte(`{"a":"data:image/png;base64,` + b64(pbuf.Bytes()) + `"}`)); len(imgs) != 1 {
		t.Errorf("paletted png not moved")
	}
	// a HEIC screenshot (DetectContentType does not know it) still moves
	heic := b64(append([]byte("\x00\x00\x00\x18ftypheic"), bytes.Repeat([]byte{1}, 400)...))
	if _, imgs := extractDataURLImages([]byte(`{"a":"data:image/heic;base64,` + heic + `"}`)); len(imgs) != 1 {
		t.Errorf("heic not moved")
	}
}

func TestGeminiInlineImageWithoutMime(t *testing.T) {
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n0000000000000000IHDR"))
	for _, mt := range []string{`"mimeType":"",`, `"mimeType":"application/octet-stream",`, ``} {
		body := `{"contents":[{"role":"user","parts":[{"inlineData":{` + mt + `"data":"` + png + `"}},{"text":"what"}]}]}`
		out, _, gerr := translateGemini([]byte(body), nil, gemOpts{upModel: "gpt-x", stripParts: true})
		if gerr != nil {
			t.Fatal(gerr.msg)
		}
		if !strings.Contains(string(out), `"url":"data:image/png;base64,`+png+`"`) {
			t.Fatalf("%s: %s", mt, out)
		}
	}
}

// Non-image parts of functionResponse.parts (text files, unsupported-media notes)
// follow the tool result instead of being dropped.
func TestFunctionResponseFileParts(t *testing.T) {
	txt := base64.StdEncoding.EncodeToString([]byte("plain file body"))
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))
	body := `{"contents":[{"role":"user","parts":[{"text":"read"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"ok":true},"parts":[` +
		`{"inlineData":{"mimeType":"text/plain","data":"` + txt + `"}},` +
		`{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}]}}]}]}`
	m, _ := tr(t, body, gemOpts{stripParts: true})
	out, _ := json.Marshal(m)
	for _, want := range []string{"plain file body", textUnsupported + "application/pdf]", "[file from tool read]"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("lacks %q: %s", want, out)
		}
	}
	// without stripParts the PDF is still refused
	if _, _, err := translateGemini([]byte(body), nil, gemOpts{upModel: "gemini-x"}); err == nil || !strings.Contains(err.msg, "application/pdf") {
		t.Fatalf("want refusal, got %v", err)
	}
}
