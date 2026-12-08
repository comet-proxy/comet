package main

// Benchmarks with bodies shaped like real traffic, where the markers the
// gates look for are absent or sit at the very end (DESIGN.md 6.7, 6.8).
// BenchmarkScanRequest in bench_test.go has "image_url" near the front, so
// every gate returns at once there.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const benchProse = `The proxy reads each request body once and scans it by spans, so a large history costs about as much as copying it. ` +
	`When a "quoted phrase" or a path such as /usr/local/share/doc appears in the text, it is escaped by the client's encoder. ` +
	`We agreed to keep the public interface small: one binary, a handful of environment variables, and no configuration file.` + "\n" +
	`Yesterday's review raised two questions about backwards compatibility, which are answered in the design notes; ` +
	`a few of them (the awkward ones) will have to wait for the next release.` + "\n\n"

const benchCode = "$ go test ./... -run TestWalk -count=1\n" +
	"--- FAIL: TestWalk (0.02s)\n    walk_test.go:118: got {\"name\": \"alpha\", \"size\": 4096, \"type\": \"dir\"}, want {\"name\": \"alpha\", \"size\": 0}\n" +
	"func walk(root string, fn func(path string, d fs.DirEntry) error) error {\n\tentries, err := os.ReadDir(root)\n\tif err != nil {\n\t\treturn fmt.Errorf(\"walk %q: %w\", root, err)\n\t}\n" +
	"\tfor _, e := range entries {\n\t\tp := filepath.Join(root, e.Name())\n\t\tif e.IsDir() && !strings.HasPrefix(e.Name(), \".\") {\n\t\t\tif err := walk(p, fn); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t}\n\t}\n\treturn nil\n}\n" +
	"src/internal/walk/walk.go:42:17: undefined: fs.DirEntry\nsrc/internal/walk/walk_test.go\nsrc/cmd/tool/main.go\nhttps://example.com/docs/api/v2/reference#walk\n"

// benchText returns about n bytes of text as the inside of a JSON string.
func benchText(src string, n, salt int) string {
	var sb strings.Builder
	for i := 0; sb.Len() < n; i++ {
		off := (salt*31 + i*17) % (len(src) / 2)
		sb.WriteString(src[off:])
	}
	q, _ := json.Marshal(sb.String()[:n])
	return string(q[1 : len(q)-1])
}

type benchCase struct {
	name, path string
	ep         endpoint
	body       []byte
}

// realBodies builds one body of about size bytes per request shape. None
// holds an image, an unsupported part or an attachment, except "chat image
// last", whose only image is in the final message.
func realBodies(size int) []benchCase {
	build := func(head string, turn func(i int) string, tail string) []byte {
		var sb strings.Builder
		sb.WriteString(head)
		for i := 0; sb.Len() < size; i++ {
			sb.WriteString(turn(i))
		}
		sb.WriteString(tail)
		return []byte(sb.String())
	}
	chatText := build(`{"model":"chat-m","stream":true,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"go"}`,
		func(i int) string {
			return `,{"role":"assistant","content":"` + benchText(benchProse, 3000, i) + `"},{"role":"user","content":"` + benchText(benchProse, 900, i+7) + `"}`
		}, `]}`)
	chatTools := build(`{"model":"chat-m","stream":true,"tools":[{"type":"function","function":{"name":"run","description":"run a command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}}],"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"go"}`,
		func(i int) string {
			id := "call_" + itoa(i)
			return `,{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"run","arguments":"{\"cmd\":\"go test ./...\"}"}}]}` +
				`,{"role":"tool","tool_call_id":"` + id + `","content":"` + benchText(benchCode, 1200, i) + `"}`
		}, `]}`)
	chatImage := append([]byte(nil), chatText[:len(chatText)-2]...)
	chatImage = append(chatImage, `,{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}}]}]}`...)
	messages := build(`{"model":"claude-sonnet-4.5","max_tokens":100,"system":"be brief","messages":[{"role":"user","content":"go"}`,
		func(i int) string {
			id := "toolu_" + itoa(i)
			return `,{"role":"assistant","content":[{"type":"text","text":"` + benchText(benchProse, 300, i) + `"},{"type":"tool_use","id":"` + id + `","name":"run","input":{"cmd":"go test ./..."}}]}` +
				`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":[{"type":"text","text":"` + benchText(benchCode, 1200, i) + `"}]}]}`
		}, `]}`)
	responses := build(`{"model":"gpt-x","stream":true,"input":[{"role":"user","content":"go"}`,
		func(i int) string {
			id := "call_" + itoa(i)
			return `,{"type":"function_call","call_id":"` + id + `","name":"run","arguments":"{\"cmd\":\"go test ./...\"}"}` +
				`,{"type":"function_call_output","call_id":"` + id + `","output":"` + benchText(benchCode, 1200, i) + `"}`
		}, `]}`)
	gemini := build(`{"tools":[{"functionDeclarations":[{"name":"run","parameters":{"type":"OBJECT","properties":{"cmd":{"type":"STRING"}}}}]}],"contents":[{"role":"user","parts":[{"text":"go"}]}`,
		func(i int) string {
			return `,{"role":"model","parts":[{"functionCall":{"name":"run","args":{"cmd":"go test ./..."}}}]}` +
				`,{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"` + benchText(benchCode, 1200, i) + `"}}}]}`
		}, `]}`)
	return []benchCase{
		{"chat text", "/chat/completions", epChat, chatText},
		{"chat tools", "/chat/completions", epChat, chatTools},
		{"chat image last", "/chat/completions", epChat, chatImage},
		{"messages", "/v1/messages", epMessages, messages},
		{"responses", "/responses", epResponses, responses},
		{"gemini", "/v1beta/models/gemini-x:generateContent", epGemini, gemini},
	}
}

func benchName(c benchCase) string { return strings.ReplaceAll(c.name, " ", "_") }

// BenchmarkScanRequestReal: scanRequest alone on 5 MB bodies.
func BenchmarkScanRequestReal(b *testing.B) {
	for _, c := range realBodies(5 << 20) {
		if c.ep == epGemini {
			continue
		}
		b.Run(benchName(c), func(b *testing.B) {
			b.SetBytes(int64(len(c.body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ri := reqInfo{ep: c.ep}
				if err := scanRequest(c.body, &ri, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkServeReal: the whole handler, with a fake upstream that reads the
// body and drops it. Everything a request pays on the way in is included.
func BenchmarkServeReal(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"2KB", 2 << 10}, {"100KB", 100 << 10}, {"5MB", 5 << 20}} {
		for _, c := range realBodies(size.n) {
			b.Run(size.name+"/"+benchName(c), func(b *testing.B) {
				h := newHarnessB(b)
				h.f.discard = true
				b.SetBytes(int64(len(c.body)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					req := httptest.NewRequest(http.MethodPost, c.path, bytes.NewReader(c.body))
					req.Header.Set("Authorization", "Bearer "+h.tok)
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					h.s.ServeHTTP(rec, req)
					if rec.Code != 200 {
						b.Fatalf("%d %s", rec.Code, rec.Body.String())
					}
				}
			})
		}
	}
}
