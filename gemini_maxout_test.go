package main

import (
	"fmt"
	"testing"
)

// maxOutOf reads the output limit of a chat / responses / messages body with
// a scan of its top level. handleGemini used it on every translated body; the
// translator now reports the limit it wrote (gemResult.maxOut). Kept here as
// the reference.
func maxOutOf(b []byte) int64 {
	var m [3]member
	if !scanTop(b, m[:], "max_tokens", "max_completion_tokens", "max_output_tokens") {
		return 0
	}
	for i := range m {
		if v, ok := intValue(b, m[i].value); ok {
			return v
		}
	}
	return 0
}

// The limit the translator reports is what a scan of its output finds: on
// the golden corpus (hand-written cases and their mutations, every option
// set) and on generationConfig values of every kind.
func TestGeminiMaxOutMatchesScan(t *testing.T) {
	t.Parallel()
	cases := gemGoldenCases(t)
	for _, v := range []string{`100`, `0`, `8192`, `999999999999999999`, `1234567890123456789`, `12.5`, `-3`, `"64"`, `null`, `1e3`, `[1]`, `{}`, `true`, `007`} {
		for _, key := range []string{"maxOutputTokens", "max_output_tokens"} {
			for _, cfg := range []string{"generationConfig", "generation_config"} {
				cases = append(cases, gemCase{name: "maxout " + v, body: []byte(fmt.Sprintf(
					`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],%q:{"temperature":1,%q:%s}}`, cfg, key, v))})
			}
		}
	}
	cases = append(cases, gemCase{name: "maxout twice", body: []byte(
		`{"contents":[{"parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":5,"max_output_tokens":70}}`)})
	checked, limited := 0, 0
	for _, set := range gemGoldenOptSets() {
		for _, c := range cases {
			out, res, gerr := translateGemini(c.body, nil, set.opts(c.body))
			if gerr != nil {
				continue
			}
			checked++
			want := maxOutOf(out)
			if want > 0 {
				limited++
			}
			if res.maxOut != want {
				t.Fatalf("%s/%s: translator reports %d, the body holds %d\nin  %s\nout %s", set.name, c.name, res.maxOut, want, c.body, out)
			}
		}
	}
	if checked < 100 || limited < 8 {
		t.Fatalf("too few cases: %d checked, %d with a limit", checked, limited)
	}
}

// One tool object naming several built-in tools: the error names the same
// one every time (the members are held in a map).
func TestGeminiBuiltinToolErrorStable(t *testing.T) {
	body := []byte(`{"contents":[{"parts":[{"text":"hi"}]}],"tools":[{"urlContext":{},"codeExecution":{},"googleMaps":{},"fileSearch":{}}]}`)
	want := ""
	for i := 0; i < 200; i++ {
		_, _, gerr := translateGemini(body, nil, gemOpts{upModel: "gpt-5-mini", clientModel: "g"})
		if gerr == nil {
			t.Fatal("built-in tools accepted")
		}
		if want == "" {
			want = gerr.msg
		}
		if gerr.msg != want {
			t.Fatalf("error changes between runs: %q, %q", want, gerr.msg)
		}
	}
}
