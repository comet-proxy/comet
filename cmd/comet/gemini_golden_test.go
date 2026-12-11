package main

// Golden outputs of translateGemini. Every request body the other tests feed
// the translator (captured into testdata/gemini_golden/captured), the shapes of
// the benchmark and budget bodies, hand-written variants of the cases the
// translator distinguishes, and random byte-level mutations of those, each
// translated with several option sets. The record of a case is the output
// bytes (or their sha256 when long), the gemResult fields and the error. A
// change in how the translator computes its output must leave every record as
// it is.
//
// Regenerate (only when the output is meant to change):
//
//	COMET_UPDATE_GEMINI_GOLDEN=1 go test -run TestGeminiGolden ./cmd/comet

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const gemGoldenFile = "testdata/gemini_golden/golden.txt"

type gemCase struct {
	name   string
	body   []byte
	mutant bool
}

type gemOptSet struct {
	name string
	opts func(body []byte) gemOpts
}

func gemGoldenOptSets() []gemOptSet {
	attach := &server{cfg: &Config{DocxText: true}, stats: newStats()}
	return []gemOptSet{
		{"plain", func([]byte) gemOpts { return gemOpts{upModel: "gemini-x", clientModel: "g"} }},
		{"strip", func([]byte) gemOpts {
			return gemOpts{upModel: "gpt-5-mini", clientModel: "gemini-2.5-pro", stream: true, stripParts: true}
		}},
		{"attach", func([]byte) gemOpts {
			return gemOpts{upModel: "claude-sonnet-4.5", clientModel: "g", stripParts: true, keepToolURLs: true, search: true, attach: attach}
		}},
		{"media", func(b []byte) gemOpts {
			return gemOpts{upModel: "gemini-2.5-pro", clientModel: "m", stripParts: true, search: true, attach: attach, media: gemGoldenMedia(b)}
		}},
	}
}

// gemGoldenMedia stands in for prepareMedia: every other part that starts
// with an inlineData or fileData member gets a prepared replacement.
func gemGoldenMedia(b []byte) map[int][]cpart {
	m := map[int][]cpart{}
	n := 0
	for i := 0; i < len(b); i++ {
		if b[i] != '{' {
			continue
		}
		r := b[i+1:]
		if !(bytes.HasPrefix(r, []byte(`"inlineData"`)) || bytes.HasPrefix(r, []byte(`"inline_data"`)) ||
			bytes.HasPrefix(r, []byte(`"fileData"`)) || bytes.HasPrefix(r, []byte(`"file_data"`))) {
			continue
		}
		switch n % 3 {
		case 0:
			m[i] = []cpart{{img: true, mime: "image/png", data: []byte("QUJD")}}
		case 1:
			m[i] = []cpart{{text: []byte(`[prepared \"media\"]`)}, {img: true, mime: "image/jpeg", data: []byte("REVG")}}
		}
		n++
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// gemGoldenPNG is a real PNG large enough to count as a tool-result image.
func gemGoldenPNG() string {
	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			img.Set(x, y, color.NRGBA{uint8(x*37 ^ y*11), uint8(y * 53), uint8(x*y + 7), 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func gemGoldenHandCases() []gemCase {
	var cs []gemCase
	add := func(name, body string) { cs = append(cs, gemCase{name: name, body: []byte(body)}) }
	doc := func(contents ...string) string { return `{"contents":[` + strings.Join(contents, ",") + `]}` }
	user := func(parts ...string) string { return `{"role":"user","parts":[` + strings.Join(parts, ",") + `]}` }
	model := func(parts ...string) string { return `{"role":"model","parts":[` + strings.Join(parts, ",") + `]}` }
	call := func(name, args string) string {
		if args == "" {
			return `{"functionCall":{"name":"` + name + `"}}`
		}
		return `{"functionCall":{"name":"` + name + `","args":` + args + `}}`
	}
	callID := func(name, id, args string) string {
		return `{"functionCall":{"name":"` + name + `","id":"` + id + `","args":` + args + `}}`
	}
	resp := func(name, response string) string {
		if response == "" {
			return `{"functionResponse":{"name":"` + name + `"}}`
		}
		return `{"functionResponse":{"name":"` + name + `","response":` + response + `}}`
	}
	respID := func(name, id, response string) string {
		return `{"functionResponse":{"name":"` + name + `","id":"` + id + `","response":` + response + `}}`
	}
	inline := func(mime, data string) string {
		return `{"inlineData":{"mimeType":"` + mime + `","data":"` + data + `"}}`
	}
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	pngB64 := gemGoldenPNG()
	svg := b64(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="5" height="5"/></svg>`)
	text := func(s string) string { return `{"text":"` + s + `"}` }

	// keys, spellings, duplicates
	add("text-one", doc(user(text("hi"))))
	add("text-many", doc(user(text("a"), text(""), text(`b \"q\" \\ \n   <&>`))))
	add("no-role", `{"contents":[{"parts":[{"text":"x"}]}]}`)
	add("role-legacy", doc(`{"role":"function","parts":[{"text":"f"}]}`, `{"role":"tool","parts":[{"text":"t"}]}`))
	add("snake", `{"system_instruction":{"parts":[{"text":"s"}]},"contents":[{"role":"user","parts":[{"text":"go"}]},`+
		`{"role":"model","parts":[{"function_call":{"name":"f","args":{"x":1}},"thought_signature":"c2ln"}]},`+
		`{"role":"user","parts":[{"function_response":{"name":"f","response":{"result":"ok"}}}]},`+
		`{"role":"user","parts":[{"inline_data":{"mime_type":"image/png","data":"QUJD"}},{"file_data":{"mime_type":"application/pdf","file_uri":"gs://x"}}]}]}`)
	add("both-spellings", doc(user(text("go")),
		model(`{"function_call":{"name":"snake","args":{}},"functionCall":{"name":"camel","args":{"a":1}},"thought_signature":"snake","thoughtSignature":"camel"}`),
		user(`{"function_response":{"name":"snake","response":{"output":"s"}},"functionResponse":{"name":"camel","response":{"output":"c"}}}`),
		user(`{"inline_data":{"mime_type":"text/plain","data":"`+b64("snake")+`"},"inlineData":{"mimeType":"text/plain","data":"`+b64("camel")+`"}}`)))
	add("dup-role", doc(`{"role":"model","parts":[{"text":"m"}],"role":"user"}`, `{"role":"user","role":"model","parts":[{"text":"u"}]}`))
	add("dup-parts", doc(`{"role":"user","parts":[{"text":"first"}],"parts":[{"text":"second"}]}`))
	add("dup-part-keys", doc(user(`{"text":"a","text":"b"}`), model(`{"text":"m1","text":"m2","thought":true,"thought":false}`)))
	add("dup-call-keys", doc(user(text("go")),
		model(`{"functionCall":{"name":"a","args":{"x":1}},"functionCall":{"name":"b","name":"c","args":{"y":2},"args":{"z":3},"id":"i1","id":"i2"}}`),
		user(`{"functionResponse":{"name":"c","id":"x","id":"i2","response":{"output":"r"},"response":{"result":"r2"}}}`)))
	add("empty-sig-camel", doc(user(text("go")), model(`{"thoughtSignature":"","thought_signature":"c25ha2U=","text":"t"}`)))
	add("escaped-keys", doc(`{"role":"model","parts":[{"text":"x"}]}`, user(`{"text":"y","functionCall":{"name":"f"}}`)))
	add("whitespace", "\n{ \"contents\" : [ { \"role\" : \"model\" , \"parts\" : [ { \"text\" : \"a\" } , { \"functionCall\" : { \"name\" : \"f\" , \"args\" : { } } } ] } , { \"parts\" : [ { \"functionResponse\" : { \"name\" : \"f\" , \"response\" : { \"output\" : \"o\" } } } ] } ] }\n")

	// parts with several kinds of member at once
	add("multi-model", doc(user(text("go")),
		model(`{"text":"t","functionCall":{"name":"f","args":{"a":1}},"thoughtSignature":"s1"}`,
			`{"text":"after","thought":true,"thoughtSignature":"s2"}`, `{"text":"visible","thoughtSignature":"s3"}`)))
	add("multi-user", doc(user(`{"text":"t","inlineData":{"mimeType":"image/png","data":"QUJD"}}`,
		`{"inlineData":{"mimeType":"image/png","data":"QUJD"},"fileData":{"mimeType":"video/mp4","fileUri":"x"}}`,
		`{"functionResponse":{"name":"f","response":{"output":"o"}},"text":"lost"}`,
		`{"text":7,"inlineData":{"mimeType":"text/plain","data":"`+b64("hello")+`"}}`)))

	// thoughts and signatures
	add("thoughts", doc(user(text("go")),
		model(`{"text":"thinking","thought":true}`, `{"text":"answer"}`),
		model(`{"text":"more","thought":"true"}`, `{"thought":true,"thoughtSignature":"only-sig"}`)))
	add("sig-on-text-then-call", doc(user(text("go")),
		model(`{"text":"a","thoughtSignature":"text-sig"}`, `{"functionCall":{"name":"f","args":{}},"thoughtSignature":"call-sig"}`,
			`{"functionCall":{"name":"g","args":{}},"thoughtSignature":"call-sig2"}`),
		user(resp("f", `{"output":"1"}`), resp("g", `{"output":"2"}`))))
	add("sig-escaped", doc(user(text("go")), model(`{"text":"a","thoughtSignature":"ab\/cd+=="}`)))
	add("consecutive-model", doc(user(text("go")),
		model(`{"text":"one","thoughtSignature":"s1"}`), model(`{"functionCall":{"name":"f","args":{}}}`, `{"text":"two"}`),
		model(`{"functionCall":{"name":"f","args":{"k":"v"}},"thoughtSignature":"s3"}`)))

	// nameless call fragments
	add("nameless-merge", doc(user(text("go")), model(call("f", ""), `{"functionCall":{"args":{"x":"y"}}}`), user(resp("f", `{"output":"o"}`))))
	add("nameless-merge-empty-args", doc(user(text("go")), model(call("f", `{}`), `{"functionCall":{"args":{"x":1}}}`, `{"functionCall":{"args":{"x":2}}}`)))
	add("nameless-no-merge-space", doc(user(text("go")), model(call("f", `{ }`), `{"functionCall":{"args":{"x":1}}}`)))
	add("nameless-first", doc(user(text("go")), model(`{"functionCall":{"args":{"x":1}}}`, `{"functionCall":{"name":"","args":{}}}`), user(resp("", `{"output":"o"}`))))
	add("nameless-nonobject", doc(user(text("go")), model(call("f", ""), `{"functionCall":{"args":[1]}}`, `{"functionCall":{"args":"str"}}`, `{"functionCall":"x"}`)))
	add("args-kinds", doc(user(text("go")), model(call("a", `null`), call("b", `[1,2]`), call("c", `"s"`),
		call("d", `{"q":"he said \"hi\"\n","n":[1,{"x":null}],"u":"é<&>"}`))))

	// function responses
	add("resp-string", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `"plain \"text\""`))))
	add("resp-output", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":"o\nline"}`))))
	add("resp-result", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"result":"r"}`))))
	add("resp-content", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"content":"c"}`))))
	add("resp-other-key", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"answer":"a"}`))))
	add("resp-output-nonstring", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":{"a":1}}`))))
	add("resp-multi", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":"o","extra":true}`))))
	add("resp-dup-output", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":"o1","output":"o2"}`))))
	add("resp-missing", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", ""))))
	add("resp-null-num-arr", doc(user(text("go")), model(call("f", `{}`), call("g", `{}`), call("h", `{}`)),
		user(resp("f", `null`), resp("g", `42`), resp("h", `[1,"x"]`))))
	add("resp-empty-obj", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{}`))))
	add("resp-broken-inner", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":"o",}`))))
	add("resp-escapes", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":"tab\there \"q\" \\   </script>"}`))))
	add("resp-raw-ctrl", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", "{\"a\":\"x\ty\"}"))))
	add("resp-nonobject-fr", doc(user(text("go")), model(call("f", `{}`)), user(`{"functionResponse":"str"}`, `{"functionResponse":[1]}`, `{"functionResponse":null}`)))

	// ids and pairing
	add("ids-match", doc(user(text("go")), model(callID("f", "c1", `{}`), callID("f", "c2", `{}`)),
		user(respID("f", "c2", `{"output":"2"}`), respID("f", "c1", `{"output":"1"}`))))
	add("ids-invalid", doc(user(text("go")), model(callID("f", "id with spaces<&>", `{}`), callID("f", strings.Repeat("x", 70), `{}`)),
		user(respID("f", "id with spaces<&>", `{"output":"1"}`), respID("f", strings.Repeat("x", 70), `{"output":"2"}`))))
	add("ids-escaped", doc(user(text("go")), model(`{"functionCall":{"name":"f","id":"abc","args":{}}}`, `{"functionCall":{"name":"f","id":"q\"x","args":{}}}`),
		user(`{"functionResponse":{"name":"f","id":"abc","response":{"output":"1"}}}`, `{"functionResponse":{"name":"f","id":"q\"x","response":{"output":"2"}}}`)))
	add("ids-mismatch-synth", doc(user(text("go")), model(call("f", `{}`), callID("f", "cid", `{}`)),
		user(respID("f", "nope", `{"output":"1"}`), respID("f", "nope2", `{"output":"2"}`))))
	add("no-ids-by-name", doc(user(text("go")), model(call("a", `{}`), call("b", `{}`), call("a", `{"n":2}`)),
		user(resp("b", `{"output":"b"}`), resp("a", `{"output":"a1"}`), resp("a", `{"output":"a2"}`))))
	add("name-is-id", doc(user(text("go")), model(callID("f", "call_9", `{}`)), user(resp("call_9", `{"output":"x"}`))))
	add("orphan", doc(user(text("go")), user(resp("lost", `{"output":"o"}`), text("and text"))))
	add("orphan-escaped-name", doc(user(text("go")), user(`{"functionResponse":{"name":"we\"ird\\n","response":{"a":1}}}`)))
	add("unanswered", doc(user(text("go")), model(call("f", `{}`), call("g", `{}`)), user(text("never mind")), model(text("ok"))))
	add("unanswered-end", doc(user(text("go")), model(call("f", `{}`))))
	add("partial-answer", doc(user(text("go")), model(call("f", `{}`), call("g", `{}`)), user(resp("g", `{"output":"g"}`)), model(call("h", `{}`))))
	add("resp-and-text", doc(user(text("go")), model(call("f", `{}`)), user(resp("f", `{"output":"o"}`), text("now this"))))
	add("names-sanitized", doc(user(text("go")),
		model(call("my.tool", `{}`), call("my_tool", `{}`), call("9lives", `{}`), call(strings.Repeat("n", 70), `{}`), call("a<b>&c", `{}`), call(`name`, `{}`)),
		user(resp("my.tool", `{"output":"1"}`), resp("my_tool", `{"output":"2"}`), resp("9lives", `{"output":"3"}`),
			resp(strings.Repeat("n", 70), `{"output":"4"}`), resp("a<b>&c", `{"output":"5"}`), resp("name", `{"output":"6"}`))))
	add("names-decl", `{"tools":[{"functionDeclarations":[{"name":"my.tool","description":"d","parameters":{"type":"OBJECT","properties":{"a":{"type":"STRING"}}}},{"name":"x-y"}]}],`+
		`"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["my.tool"]}},"contents":[`+
		user(text("go"))+`,`+model(call("my.tool", `{"a":"b"}`))+`,`+user(resp("my.tool", `{"output":"o"}`))+`]}`)

	// files inside functionResponse.parts, data URL images in tool results
	add("fr-parts", doc(user(text("go")), model(call("shot", `{}`)),
		user(`{"functionResponse":{"name":"shot","response":{"output":"see image"},"parts":[`+
			inline("image/png", pngB64)+`,`+inline("text/plain", b64("file text"))+`,`+inline("application/pdf", "JVBE")+`,`+
			inline("image/svg+xml", svg)+`,{"text":"ignored"},"notanobject",`+inline("image/png", "")+`]}}`)))
	add("fr-parts-snake", doc(user(text("go")), model(call("shot", `{}`)),
		user(`{"function_response":{"name":"shot","response":{"result":"r"},"parts":[{"inline_data":{"mime_type":"image/jpeg","data":"/9j/"}}]}}`)))
	add("dataurl-once", doc(user(text("go")), model(call("shot", `{}`)),
		user(resp("shot", `{"output":"before data:image/png;base64,`+pngB64+` after"}`))))
	add("dataurl-escaped-once", doc(user(text("go")), model(call("shot", `{}`)),
		user(resp("shot", `{"output":"x data:image\/png;base64,`+strings.ReplaceAll(pngB64, "/", `\/`)+`\" y"}`))))
	add("dataurl-escaped-twice", doc(user(text("go")), model(call("shot", `{}`)),
		user(resp("shot", `{"img":"data:image\\\/png;base64,`+strings.ReplaceAll(pngB64, "/", `\\\/`)+`","n":1}`))))
	add("dataurl-small", doc(user(text("go")), model(call("shot", `{}`)),
		user(resp("shot", `{"output":"data:image/png;base64,iVBORw0KGgo= and data:text/plain;base64,QUJD"}`))))
	add("dataurl-orphan", doc(user(text("go")), user(resp("shot", `{"output":"data:image/png;base64,`+pngB64+`"}`))))

	// inlineData of each mime class
	add("mimes", doc(user(text("go"),
		inline("image/png", "QUJD"), inline("IMAGE/JPEG", "QUJD"), inline("image/webp", ""), inline("image/svg+xml", svg),
		inline("image/svg+xml", b64("<svg><script>x</script></svg>")), inline("text/plain", b64("hello\nworld \"q\"")),
		inline("text/csv", "!!notbase64"), inline("application/json", b64(`{"a":1}`)), inline("application/pdf", "JVBE"),
		inline("audio/mp3", "QUJD"), inline("video/mp4", "QUJD"), inline("application/octet-stream", pngB64),
		inline("", b64("not an image")), inline("application/vnd.openxmlformats-officedocument.wordprocessingml.document", b64("not a docx")),
		`{"inlineData":{"mimeType":"image/png","data":"QU\/J"}}`, `{"inlineData":{"data":"`+pngB64+`"}}`, `{"inlineData":{}}`, `{"inlineData":"x"}`,
		`{"fileData":{"mimeType":"application/pdf","fileUri":"https://x/y.pdf"}}`, `{"fileData":{}}`, `{"file_data":{"mime_type":"image/png"}}`,
		`{"executableCode":{"code":"x"}}`, `{"codeExecutionResult":{"output":"y"}}`, `{}`)))
	add("only-image", doc(user(inline("image/png", "QUJD"))))
	add("unsupported-model-side", doc(user(text("go")), model(inline("application/pdf", "JVBE"), text("t"))))

	// malformed elements
	add("bad-part-member", doc(user(`{"text":"a",}`, `{"text" "b"}`, `{"text":"c"`+"\x00"+`}`, `{"text":"d"}`)))
	add("bad-part-kinds", doc(user(`"str"`, `123`, `null`, `[]`, `true`, `{"text":"ok"}`)))
	add("bad-content-kinds", doc(`"str"`, `1`, `[]`, `null`, user(text("ok"))))
	add("bad-content-member", doc(`{"role":"model","parts":[{"text":"m"}],}`, `{"role":"model" "parts":[{"text":"m2"}]}`, user(text("u"))))
	add("bad-model-part", doc(user(text("go")), model(`{"functionCall":{"name":"f","args":{}},"thoughtSignature":"s",}`, `{"text":"t"`+"\x01"+`}`)))
	add("bad-fr-member", doc(user(text("go")), model(call("f", `{}`)), user(`{"functionResponse":{"name":"f","response":{"output":"o"},}}`)))
	add("bad-fr-member2", doc(user(text("go")), model(call("f", `{}`)), user(`{"functionResponse":{"name":"f" "response":{"output":"o"}}}`)))
	add("bad-call-member", doc(user(text("go")), model(`{"functionCall":{"name":"f","args":{},}}`, `{"functionCall":{"name":"g" "args":{}}}`)))
	add("bad-inline-member", doc(user(`{"inlineData":{"mimeType":"image/png","data":"QUJD",}}`, `{"inlineData":{"mimeType":"text/plain" "data":"QUJD"}}`)))
	add("parts-not-array", doc(`{"role":"user","parts":{"text":"x"}}`, `{"role":"model","parts":"x"}`, user(text("ok"))))
	add("trailing-junk-elem", `{"contents":[{"role":"user","parts":[{"text":"a"} x]},{"parts":[{"text":"b"}]}]}`)
	add("mismatched-brackets", `{"contents":[{"role":"user","parts":[{"text":"a"]}]}`)
	add("truncated", `{"contents":[{"role":"user","parts":[{"text":"a`)
	add("truncated-inner", `{"contents":[{"role":"user","parts":[{"text":"a"},{"text":"b`+`"}]}]`)
	add("not-object", `["contents"]`)
	add("empty", ``)
	add("contents-missing", `{"systemInstruction":"s"}`)
	add("contents-empty", `{"contents":[]}`)
	add("deep", `{"contents":[{"role":"user","parts":[{"text":"x","extra":`+strings.Repeat("[", 300)+strings.Repeat("]", 300)+`}]}]}`)

	// top level and config (not the subject of the work, kept for coverage)
	add("system-forms", `{"systemInstruction":{"text":"t","parts":[{"text":"p1"},{"text":""},{"inlineData":{}},{"text":"p2"}],"role":"system"},"contents":[`+user(text("go"))+`]}`)
	add("system-string", `{"systemInstruction":"just a string","contents":[`+model(text("m"))+`]}`)
	add("gen-config", `{"contents":[`+user(text("go"))+`],"generationConfig":{"temperature":0.5,"topP":null,"maxOutputTokens":10,"stopSequences":"END",`+
		`"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{"a":{"type":"STRING"}}},"thinkingConfig":{"thinkingBudget":100,"includeThoughts":true}}}`)
	add("gen-json-hint-system", `{"systemInstruction":"s","contents":[`+user(text("go"))+`],"generationConfig":{"responseMimeType":"application/json"}}`)
	add("search-tool", `{"tools":[{"googleSearch":{}}],"contents":[`+user(text("go"))+`]}`)
	add("cached", `{"cachedContent":"x","contents":[`+user(text("go"))+`]}`)
	add("tail-no-text", doc(user(inline("image/png", "QUJD")), model(call("f", `{}`)), user(resp("f", `{"output":""}`))))
	add("tail-model-last", doc(user(text("go")), model(text("done"))))
	add("tail-nothing", doc(model(`{"thought":true,"text":"x"}`)))

	// shapes of the benchmark and budget bodies, small
	{
		img := strings.Repeat("QUJD", 512)
		add("bench-translate", `{"systemInstruction":{"parts":[{"text":"you are helpful"}]},"contents":[`+
			`{"role":"user","parts":[{"text":"describe"},{"inlineData":{"mimeType":"image/png","data":"`+img+`"}}]},`+
			`{"role":"model","parts":[{"text":"ok"}]},{"role":"user","parts":[{"text":"thanks"}]}],"generationConfig":{"temperature":0.3}}`)
		var sb strings.Builder
		sb.WriteString(`{"tools":[{"functionDeclarations":[{"name":"run","parameters":{"type":"OBJECT","properties":{"cmd":{"type":"STRING"}}}}]}],"contents":[{"role":"user","parts":[{"text":"go"}]}`)
		res := strings.Repeat("output line\\n", 25)
		for i := 0; i < 12; i++ {
			sb.WriteString(`,{"role":"model","parts":[{"functionCall":{"name":"run","args":{"cmd":"go test ./... \"-run\" X` + strconv.Itoa(i) + `"}}}]}` +
				`,{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"` + res + `--- FAIL: \"x\"\tdone\\path"}}}]}`)
		}
		sb.WriteString(`]}`)
		add("bench-real-tools", sb.String())
		sb.Reset()
		sb.WriteString(`{"contents":[{"role":"user","parts":[{"text":"go"}]}`)
		txt := strings.Repeat("some words here ", 20)
		for i := 0; i < 10; i++ {
			sb.WriteString(`,{"role":"model","parts":[{"text":"` + txt + `"}]},{"role":"user","parts":[{"text":"` + txt + `"}]}`)
		}
		sb.WriteString(`]}`)
		add("budget-text", sb.String())
		add("budget-media", `{"contents":[{"role":"user","parts":[{"text":"look"},{"inlineData":{"mimeType":"image/png","data":"`+strings.Repeat("QUJD", 300)+`"}}]}]}`)
	}
	return cs
}

// gemGoldenMutants makes deterministic byte-level mutations of a body.
func gemGoldenMutants(c gemCase, n int, seed int64) []gemCase {
	if len(c.body) < 4 {
		return nil
	}
	r := rand.New(rand.NewSource(seed))
	// mostly mutations that keep strings and brackets balanced, so the
	// top-level object stays readable and the damage is inside an element
	const soft = `,: x0t`
	const hard = `{}[]"\`
	var out []gemCase
	for k := 0; k < n; k++ {
		b := append([]byte(nil), c.body...)
		pos := 1 + r.Intn(len(b)-2)
		switch op := r.Intn(20); {
		case op < 4: // delete one byte
			if b[pos] == '"' || b[pos] == '{' || b[pos] == '}' || b[pos] == '[' || b[pos] == ']' || b[pos] == '\\' {
				if r.Intn(3) != 0 {
					b[pos] = soft[r.Intn(len(soft))]
					break
				}
			}
			b = append(b[:pos], b[pos+1:]...)
		case op < 9: // insert a byte
			ins := soft[r.Intn(len(soft))]
			if op == 8 {
				ins = hard[r.Intn(len(hard))]
			}
			b = append(b[:pos], append([]byte{ins}, b[pos:]...)...)
		case op < 15: // duplicate a range that starts at a member or element
			for pos < len(b)-1 && b[pos] != ',' {
				pos++
			}
			l := 1 + r.Intn(min(60, len(b)-pos))
			b = append(b[:pos+l], append(append([]byte(nil), b[pos:pos+l]...), b[pos+l:]...)...)
		case op < 16: // truncate
			b = b[:pos]
		default: // replace with any structural byte
			b[pos] = (soft + hard)[r.Intn(len(soft)+len(hard))]
		}
		out = append(out, gemCase{name: c.name + "~" + strconv.Itoa(k), body: b, mutant: true})
	}
	return out
}

func gemGoldenCases(t *testing.T) []gemCase {
	var cs []gemCase
	files, err := filepath.Glob("testdata/gemini_golden/captured/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no captured bodies: %v", err)
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		cs = append(cs, gemCase{name: "captured/" + strings.TrimSuffix(filepath.Base(f), ".json"), body: b})
	}
	hand := gemGoldenHandCases()
	cs = append(cs, hand...)
	for i, c := range hand {
		cs = append(cs, gemGoldenMutants(c, 24, int64(1000+i))...)
	}
	for i, c := range cs[:len(files)] {
		if len(c.body) <= 8<<10 {
			cs = append(cs, gemGoldenMutants(c, 6, int64(5000+i))...)
		}
	}
	return cs
}

func gemGoldenRecord(c gemCase, set string, out []byte, res gemResult, gerr *gemError) string {
	var sb strings.Builder
	sb.WriteString(c.name)
	sb.WriteByte('\t')
	sb.WriteString(set)
	sb.WriteByte('\t')
	if gerr != nil {
		fmt.Fprintf(&sb, "err %d %q", gerr.status, gerr.msg)
		return sb.String()
	}
	g := res.g
	fmt.Fprintf(&sb, "init=%s vision=%t sess=%x action=%d sse=%t thoughts=%t search=%q msgsEnd=%d names=",
		res.initiator, res.vision, res.sess, g.action, g.sse, g.includeThoughts, g.searchName, g.msgsEnd)
	keys := make([]string, 0, len(g.names))
	for k := range g.names {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&sb, "%q:%q,", k, g.names[k])
	}
	sb.WriteByte('\t')
	if len(out) <= 400 && !c.mutant {
		sb.WriteString(strconv.Quote(string(out)))
	} else {
		h := sha256.Sum256(out)
		fmt.Fprintf(&sb, "len=%d sha256=%s", len(out), hex.EncodeToString(h[:16]))
	}
	return sb.String()
}

func gemGoldenRun(c gemCase, set gemOptSet) string {
	dst := make([]byte, 0, 64)
	out, res, gerr := translateGemini(c.body, dst, set.opts(c.body))
	return gemGoldenRecord(c, set.name, out, res, gerr)
}

func TestGeminiGolden(t *testing.T) {
	t.Parallel()
	sets := gemGoldenOptSets()
	var lines []string
	for _, c := range gemGoldenCases(t) {
		for i, set := range sets {
			if c.mutant && i%2 == 1 {
				continue // mutants: two option sets are enough
			}
			rec := gemGoldenRun(c, set)
			if again, third := gemGoldenRun(c, set), gemGoldenRun(c, set); rec != again || rec != third {
				// map iteration order leaks into the output (tools with
				// several keys in one object): not comparable
				rec = c.name + "\t" + set.name + "\tnondeterministic"
			}
			lines = append(lines, rec)
		}
	}
	got := strings.Join(lines, "\n") + "\n"
	if os.Getenv("COMET_UPDATE_GEMINI_GOLDEN") != "" {
		if err := os.WriteFile(gemGoldenFile, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d records", len(lines))
		return
	}
	want, err := os.ReadFile(gemGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) == got {
		return
	}
	wl := strings.Split(strings.TrimSuffix(string(want), "\n"), "\n")
	if len(wl) != len(lines) {
		t.Errorf("golden has %d records, the run produced %d", len(wl), len(lines))
	}
	bad := 0
	for i := 0; i < min(len(wl), len(lines)); i++ {
		if wl[i] != lines[i] {
			if bad < 12 {
				t.Errorf("record %d differs:\n  want %s\n  got  %s", i, wl[i], lines[i])
			}
			bad++
		}
	}
	t.Errorf("%d of %d records differ from %s", bad, len(lines), gemGoldenFile)
}
