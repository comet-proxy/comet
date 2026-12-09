package main

// Golden outputs of the Gemini response transcoder (gemStream): upstream chat
// completion streams, hand-written and mutated, fed whole and in pieces, with
// several request states. Same idea as gemini_golden_test.go.
//
// Regenerate (only when the output is meant to change):
//
//	COMET_UPDATE_GEMINI_GOLDEN=1 go test -run TestGeminiStreamGolden ./cmd/comet

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const gemStreamGoldenFile = "testdata/gemini_golden/stream.txt"

func gemStreamGoldenCases() []gemCase {
	var cs []gemCase
	ev := func(s string) string { return "data: " + s + "\n\n" }
	add := func(name string, evs ...string) {
		cs = append(cs, gemCase{name: name, body: []byte(strings.Join(evs, ""))})
	}
	ch := func(c string) string { return `{"id":"chat1","model":"gemini-x","choices":[` + c + `]}` }
	usage := ev(`{"id":"chat1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":7,"total_tokens":17,"completion_tokens_details":{"reasoning_tokens":3},"prompt_tokens_details":{"cached_tokens":4}}}`)
	done := "data: [DONE]\n\n"

	add("text", ev(ch(`{"index":0,"delta":{"role":"assistant","content":"Hel"}}`)), ev(ch(`{"index":0,"delta":{"content":"lo \"x\"\n"}}`)),
		ev(ch(`{"index":0,"delta":{},"finish_reason":"stop"}`)), usage, done)
	add("reasoning", ev(ch(`{"index":0,"delta":{"reasoning_text":"think","reasoning_opaque":"OPQ"}}`)),
		ev(ch(`{"index":0,"delta":{"content":"answer","reasoning_opaque":"OPQ2"}}`)), ev(ch(`{"index":0,"delta":{},"finish_reason":"length"}`)), done)
	add("tools", ev(`{"choices":[],"id":"","prompt_filter_results":[]}`),
		ev(ch(`{"index":0,"delta":{"content":"Let me check.","role":"assistant"}}`)),
		ev(ch(`{"index":0,"delta":{"reasoning_opaque":"OPQ1","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"_1st_tool","arguments":""}}]}}`)),
		ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"c\":"}}]}}`)),
		ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a\"}"}},{"index":1,"id":"call_b","function":{"name":"get","arguments":"{}"}}]}}`)),
		ev(ch(`{"index":0,"finish_reason":"tool_calls","delta":{}}`)), usage, done)
	add("tools-noid", ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"web_search","arguments":"{\"q\":1}"}}]}}`)),
		ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":"x","arguments":"{"}},{"index":1,"function":{"arguments":"}"}}]}}`)),
		ev(ch(`{"index":0,"delta":{},"finish_reason":"tool_calls"}`)), done)
	add("dup-keys", ev(`{"id":"chat1","choices":[{"index":0,"index":1,"delta":{"content":"a","content":"b"},"delta":{"content":"c","reasoning_text":"r","reasoning_text":"r2"}}]}`),
		ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":0,"index":2,"id":"i1","id":"i2","function":{"name":"a","name":"b","arguments":"{}"},"function":{"name":"c","arguments":"{\"k\":1}"}}]},"finish_reason":"stop","finish_reason":null}`)), done)
	add("spaces", "data:   {\"id\" : \"c\" , \"choices\" : [ { \"index\" : 1 , \"delta\" : { \"content\" : \"x\" , \"tool_calls\" : [ { \"index\" : 0 , \"id\" : \"k\" , \"function\" : { \"name\" : \"f\" , \"arguments\" : \"{}\" } } ] } , \"finish_reason\" : \"stop\" } ] }  \r\n\r\n", done)
	add("malformed", ev(ch(`{"index":0,"delta":{"content":"a",}}`)), ev(ch(`{"index":0,"delta":{"content" "b"}}`)), ev(ch(`{"index":"x","delta":"str"}`)),
		ev(ch(`"notobject"`)), ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":"{}"},}]}}`)),
		ev(ch(`{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"g" "arguments":"{}"}}]}}`)),
		ev(ch(`{"index":0,"delta":{"tool_calls":["x",{"index":1,"id":"z","function":"y"}]}}`)),
		ev(ch(`{"index":0,"finish_reason":"stop","delta":{},}`)), ev(ch(`{"index":0,"delta":{"content":"tail"},"finish_reason":"content_filter"}`)), done)
	add("error", ev(ch(`{"index":0,"delta":{"content":"a"}}`)), ev(`{"error":{"message":"boom","code":1}}`))
	add("no-done", ev(ch(`{"index":0,"delta":{"content":"partial"}}`)), "data: {\"id\":\"chat1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cut")
	add("two-choices", ev(`{"id":"c","choices":[{"index":0,"delta":{"content":"a"}},{"index":1,"delta":{"content":"b","tool_calls":[{"index":0,"id":"q","function":{"name":"f","arguments":"{}"}}]}}]}`),
		ev(ch(`{"index":1,"delta":{},"finish_reason":"tool_calls"}`)), done)
	return cs
}

var gemRandIDRE = regexp.MustCompile(`call_[0-9a-f]{24}`)

func gemStreamRun(body []byte, g gemReq, array, collect bool, cuts []int) string {
	f := newGemStream(&g, array, "fallback-model", "rid")
	f.collect = collect
	var out []byte
	prev := 0
	for _, c := range cuts {
		if c > prev && c < len(body) {
			out = append(out, f.feed(append([]byte(nil), body[prev:c]...))...)
			prev = c
		}
	}
	out = append(out, f.feed(append([]byte(nil), body[prev:]...))...)
	out = append(out, f.flush(nil)...)
	return gemRandIDRE.ReplaceAllString(string(out), "call_RANDOM")
}

func TestGeminiStreamGolden(t *testing.T) {
	hand := gemStreamGoldenCases()
	cs := append([]gemCase(nil), hand...)
	for i, c := range hand {
		cs = append(cs, gemGoldenMutants(c, 30, int64(9000+i))...)
	}
	type state struct {
		name           string
		g              gemReq
		array, collect bool
	}
	states := []state{
		{"sse", gemReq{}, false, false},
		{"thoughts-array", gemReq{includeThoughts: true, names: map[string]string{"_1st_tool": "1st.tool"}}, true, false},
		{"collect", gemReq{includeThoughts: true}, true, true},
		{"search", gemReq{searchName: "web_search"}, false, false},
	}
	var lines []string
	for _, c := range cs {
		r := rand.New(rand.NewSource(int64(len(c.body))))
		var cuts []int
		for p := 0; p < len(c.body); p += 1 + r.Intn(23) {
			cuts = append(cuts, p)
		}
		for _, st := range states {
			whole := gemStreamRun(c.body, st.g, st.array, st.collect, nil)
			split := gemStreamRun(c.body, st.g, st.array, st.collect, cuts)
			rec := c.name + "\t" + st.name + "\t"
			if len(whole) <= 600 && !c.mutant {
				rec += strconv.Quote(whole)
			} else {
				h := sha256.Sum256([]byte(whole))
				rec += fmt.Sprintf("len=%d sha256=%s", len(whole), hex.EncodeToString(h[:16]))
			}
			if split != whole {
				h := sha256.Sum256([]byte(split))
				rec += fmt.Sprintf("\tsplit len=%d sha256=%s", len(split), hex.EncodeToString(h[:16]))
			}
			lines = append(lines, rec)
		}
	}
	got := strings.Join(lines, "\n") + "\n"
	if os.Getenv("COMET_UPDATE_GEMINI_GOLDEN") != "" {
		if err := os.WriteFile(gemStreamGoldenFile, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d records", len(lines))
		return
	}
	want, err := os.ReadFile(gemStreamGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) == got {
		return
	}
	wl := strings.Split(strings.TrimSuffix(string(want), "\n"), "\n")
	bad := 0
	for i := 0; i < min(len(wl), len(lines)); i++ {
		if wl[i] != lines[i] {
			if bad < 12 {
				t.Errorf("record %d differs:\n  want %s\n  got  %s", i, wl[i], lines[i])
			}
			bad++
		}
	}
	t.Errorf("%d of %d records differ (golden has %d) from %s", bad, len(lines), len(wl), gemStreamGoldenFile)
}
