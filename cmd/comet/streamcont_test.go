package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSeamCut(t *testing.T) {
	for _, tc := range []struct {
		name, text       string
		exact            bool
		prefill, overlap string
	}{
		{"word boundary", "the waves crash while", false, "the waves crash", " while"},
		{"mid word", "the sea is restle", false, "the sea is", " restle"},
		{"trailing space", "the waves crash while ", false, "the waves crash while", " "},
		{"trailing newlines", "First paragraph.\n\n", false, "First", " paragraph.\n\n"},
		{"newline before last word", "line one\nline", false, "line one", "\nline"},
		{"several spaces", "a  b", false, "a", "  b"},
		{"code fence", "```go\nfunc main() {\n\tfmt.Println(\"hi", false, "```go\nfunc main() {", "\n\tfmt.Println(\"hi"},
		{"markdown list", "- item one\n- item tw", false, "- item one\n- item", " tw"},
		{"cjk no spaces", "这是一个很长的句子，没有空", false, "这是一个很长的句子，", "没有空"},
		{"cjk short", "好的", false, "好", "的"},
		{"cjk after space", "result 结果", false, "result", " 结果"},
		{"cjk then ascii word", "我们使用Pyth", false, "我们使用", "Pyth"},
		{"ascii then cjk", "use Python来处", false, "use Python", "来处"},
		{"cjk punctuation", "第一句。", false, "第", "一句。"},
		{"single word", "Hello", false, "Hello", ""},
		{"leading space only", "  Hello", false, "  Hello", ""},
		{"no boundary in window", "x " + strings.Repeat("a", seamWindow+50), false, "x " + strings.Repeat("a", seamWindow+50), ""},
		{"code fence, after a newline", "```py\ndef f():\n", false, "```py\ndef", " f():\n"},
		{"code fence closed, after a newline", "```py\nx = 1\n```\n", false, "```py\nx = 1", "\n```\n"},
		{"list, after a newline", "- a\n- item\n", false, "- a\n-", " item\n"},
		{"code fence, after a space", "```py\ndef ", false, "```py\ndef", " "},
		{"exact", "the sea is restle", true, "the sea is restle", ""},
		{"exact trailing space", "the sea \n", true, "the sea", " \n"},
		{"empty", "", false, "", ""},
		{"only space", " \n ", false, "", " \n "},
	} {
		cut := seamCut(tc.text, tc.exact)
		if got, rest := tc.text[:cut], tc.text[cut:]; got != tc.prefill || rest != tc.overlap {
			t.Errorf("%s: prefill %q overlap %q, want %q / %q", tc.name, got, rest, tc.prefill, tc.overlap)
		}
	}
}

func TestSeamJoin(t *testing.T) {
	ok, wait, bad := seamOK, seamWait, seamMismatch
	for _, tc := range []struct {
		name    string
		s       seam
		cont    string
		final   bool
		want    string // what goes out: sep + cont[skip:]
		verdict seamVerdict
	}{
		// joined: what follows the overlap goes out as is, with its own whitespace
		{"word boundary", seam{overlap: " while"}, "while below, the", false, " below, the", ok},
		{"mid word", seam{overlap: " restle"}, "restless sea", false, "ss sea", ok},
		{"exactly the overlap so far", seam{overlap: " while"}, "while", false, "", ok},
		{"newline", seam{overlap: "\nline"}, "line two\nline three", false, " two\nline three", ok},
		{"newline after the word", seam{overlap: " one"}, "one\n- item two", false, "\n- item two", ok},
		{"code fence", seam{overlap: "\n\tfmt.Println(\"hi"}, "fmt.Println(\"hi there\")\n}\n```", false, " there\")\n}\n```", ok},
		{"markdown list", seam{overlap: " tw"}, "two\n- item three", false, "o\n- item three", ok},
		{"cjk word after cjk", seam{overlap: "Pyth", prev: '用'}, "Python来处理", false, "on来处理", ok},
		{"model re-emits the boundary whitespace", seam{overlap: " while"}, " while below", false, " below", ok},
		{"whitespace differs inside the overlap", seam{overlap: "\n\tfmt.Println(\"hi"}, "fmt.Println(\"hi\")", false, "\")", ok},
		// whitespace at the overlap's end (cut after a newline in code): the indent goes out
		{"indent after the newline", seam{overlap: " f():\n"}, "f():\n    return 1", false, "    return 1", ok},
		{"no indent after the newline", seam{overlap: " 1\n"}, "1\ny = 2", false, "y = 2", ok},
		{"newline not seen yet", seam{overlap: " f():\n"}, "f():", false, "", wait},
		{"whitespace run may go on", seam{overlap: " f():\n"}, "f():\n  ", false, "", wait},
		{"other whitespace there", seam{overlap: " x\n"}, "x y", false, "y", ok},
		{"ends right there", seam{overlap: " f():\n"}, "f():", true, "", ok},
		// the overlap is whitespace only: it went out already
		{"trailing space", seam{overlap: " "}, "below,", false, "below,", ok},
		{"trailing newlines", seam{overlap: "\n\n"}, "Second paragraph.", false, "Second paragraph.", ok},
		{"trailing space, model repeats it", seam{overlap: " "}, "  below,", false, "below,", ok},
		{"trailing space, only whitespace so far", seam{overlap: " "}, " ", false, "", wait},
		// not enough yet
		{"partial overlap", seam{overlap: " restle"}, "rest", false, "", wait},
		{"nothing yet", seam{overlap: " while"}, "", false, "", wait},
		// mismatch
		{"mismatch", seam{overlap: " while"}, "as the tide", false, "", bad},
		{"mismatch after a common prefix", seam{overlap: " restle"}, "resting sea", false, "", bad},
		{"mismatch case", seam{overlap: " While"}, "while below", false, "", bad},
		{"ends inside the overlap", seam{overlap: " restle"}, "rest", true, "", bad},
		// the continuation ended without text: nothing to join
		{"final and empty", seam{overlap: " while"}, "", true, "", ok},
		{"final and empty, no overlap", seam{prev: 'e'}, "", true, "", ok},
		// no overlap (exact prefill, or a CJK boundary): the separator is guessed
		{"cjk", seam{prev: '空'}, "格的文字", false, "格的文字", ok},
		{"cjk then ascii", seam{prev: '用'}, "Python", false, "Python", ok},
		{"ascii then cjk", seam{prev: 'n'}, "来处理数据", false, "来处理数据", ok},
		{"word then word", seam{prev: 'e'}, "below, the", false, " below, the", ok},
		{"word then word, tight stream", seam{prev: 'e', tight: true}, "ss sea", false, "ss sea", ok},
		{"model gave its own whitespace", seam{prev: 'e', tight: true}, " below", false, " below", ok},
		{"model gave its own newline", seam{prev: '.'}, "\n\nNext", false, "\n\nNext", ok},
		{"after a comma", seam{prev: ','}, "the fish", false, " the fish", ok},
		{"after a full stop", seam{prev: '.'}, "The fish", false, " The fish", ok},
		{"decimal", seam{prev: '.'}, "5 metres", false, "5 metres", ok},
		{"before punctuation", seam{prev: 'e'}, ", and", false, ", and", ok},
		{"before a call paren", seam{prev: 'f'}, "(x) + 1", false, "(x) + 1", ok},
		{"list item", seam{prev: 'e'}, "- item two", false, "\n- item two", ok},
		{"numbered item", seam{prev: '.'}, "2. Then", false, "\n2. Then", ok},
		{"code fence opens", seam{prev: ':'}, "```go\nx", false, "\n```go\nx", ok},
		{"code fence closes", seam{prev: '}'}, "```", true, "\n```", ok},
		{"heading", seam{prev: '.'}, "## Next", false, "\n## Next", ok},
		{"too short to guess", seam{prev: 'e'}, "- ", false, "", wait},
		{"short but final", seam{prev: 'e'}, "ss", true, " ss", ok},
	} {
		sep, skip, v := seamJoin(tc.s, tc.cont, tc.final)
		got := ""
		if v == seamOK {
			got = sep + tc.cont[skip:]
		}
		if v != tc.verdict || got != tc.want {
			t.Errorf("%s: verdict %d emit %q, want %d %q", tc.name, v, got, tc.verdict, tc.want)
		}
	}
}

// A model that continues the prefill word for word (without leading whitespace) gives back
// the original text, wherever the stream broke and however the continuation is split.
func TestSeamRoundTrip(t *testing.T) {
	for _, full := range []string{
		"The waves crash while below, the restless sea keeps its own slow time.\n\nSecond paragraph, with  two spaces.",
		"Steps:\n- item one\n- item two\n  - nested item\n1. first\n2. second\n",
		"Here is the code:\n```go\nfunc main() {\n\tfmt.Println(\"hi there\")\n}\n```\nDone.",
		"这是一个很长的句子，没有空格。我们使用Python来处理数据，然后 输出 result 结果。",
		"| a | b |\n|---|---|\n| 1 | 2 |\n",
	} {
		for k := 1; k < len(full); k++ {
			sent := full[:k]
			if strings.ToValidUTF8(sent, "") != sent {
				continue // text deltas never split a rune
			}
			cut := seamCut(sent, false)
			if cut == 0 {
				continue
			}
			s := seam{overlap: sent[cut:]}
			if s.overlap == "" {
				continue // no overlap: the separator is guessed, tested elsewhere
			}
			if strings.TrimSpace(s.overlap) == "" && strings.TrimLeft(full[k:], " \t\n") != full[k:] {
				continue // cut inside whitespace, overlap only whitespace: the rest of it is lost
			}
			model := strings.TrimLeft(full[cut:], " \t\n")
			for _, chunk := range []int{1, 3, 1000} {
				got, joined, pend := sent, false, ""
				for i := 0; i < len(model); i += chunk {
					piece := model[i:min(i+chunk, len(model))]
					if joined {
						got += piece
						continue
					}
					pend += piece
					sep, skip, v := seamJoin(s, pend, false)
					if v == seamMismatch {
						t.Fatalf("mismatch at %d (chunk %d): overlap %q cont %q", k, chunk, s.overlap, pend)
					}
					if v == seamOK {
						got, joined = got+sep+pend[skip:], true
					}
				}
				if !joined {
					sep, skip, v := seamJoin(s, pend, true)
					if v != seamOK {
						t.Fatalf("not joined at %d (chunk %d): overlap %q cont %q", k, chunk, s.overlap, pend)
					}
					got += sep + pend[skip:]
				}
				if got != full {
					t.Fatalf("broken at %d (chunk %d):\n got %q\nwant %q", k, chunk, got, full)
				}
			}
		}
	}
}

func TestSeamRestarted(t *testing.T) {
	text := "The sea is wide and blue and the waves roll in slowly."
	for _, tc := range []struct {
		text, cont string
		final      bool
		want       seamVerdict
	}{
		{text, "The sea is", false, seamWait},
		{text, "The sea is wide and blue and the w", false, seamRestart},
		{text, "The  sea\nis wide and blue and the w", false, seamRestart}, // whitespace does not count
		{text, "The sea is wide", true, seamRestart},
		{text, "The sea is wide.", true, seamOK},
		{text, "The sea", true, seamOK}, // too few runes to tell
		{text, "Then", false, seamOK},
		{text, "waves", false, seamOK},
		{"Hi", "Hi there", false, seamRestart},
		{"", "anything", false, seamOK},
	} {
		if got := seamRestarted(tc.text, tc.cont, tc.final); got != tc.want {
			t.Errorf("%q / %q final=%v: %v, want %v", tc.text, tc.cont, tc.final, got, tc.want)
		}
	}
}

func TestContTokenEstimates(t *testing.T) {
	ru := strings.Repeat("Привет мир ", 2000)[:20000]
	for _, tc := range []struct {
		s      string
		lo, hi int64
	}{
		{"hello world!", 2, 2},
		{"a      b\n\n\t c", 0, 0}, // whitespace runs count once
		{strings.Repeat("я", 400), 80, 80},
		{strings.Repeat("한", 300), 100, 100},
		{strings.Repeat("中", 300), 150, 150},
		{ru, 1800, 2500}, // 20000 bytes of Cyrillic, about 11000 runes
	} {
		if got := tokensLow(tc.s); got < tc.lo || got > tc.hi {
			t.Errorf("tokensLow(%.20q...) = %d, want %d..%d", tc.s, got, tc.lo, tc.hi)
		}
	}
	if got := tokensHigh("abcdef中"); got != 3 {
		t.Fatalf("tokensHigh %d", got)
	}
}

func TestChatContinueBody(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		spent      int64
		want       string
	}{
		{"appends", `{"model":"m","messages":[{"role":"user","content":"q"}],"stream":true}`, 0,
			`{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a \"b\"\nc"}],"stream":true}`},
		{"max_tokens", `{"messages":[{"role":"user","content":"q"}],"max_tokens":8192}`, 300,
			`{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a \"b\"\nc"}],"max_tokens":7892}`},
		{"floor", `{"max_completion_tokens":2000,"messages":[ {"role":"user","content":"q"} ]}`, 1900,
			`{"max_completion_tokens":1024,"messages":[ {"role":"user","content":"q"} ,{"role":"assistant","content":"a \"b\"\nc"}]}`},
		{"small limit kept", `{"messages":[{"role":"user","content":"q"}],"max_tokens":500}`, 400,
			`{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a \"b\"\nc"}],"max_tokens":500}`},
	} {
		got, ok := chatContinueBody([]byte(tc.body), chatPrefillTurn("a \"b\"\nc"), tc.spent)
		if !ok || string(got) != tc.want || !json.Valid(got) {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	if _, ok := chatContinueBody([]byte(`{"prompt":"x"}`), chatPrefillTurn("a"), 0); ok {
		t.Fatal("no messages: no body")
	}
}

func TestChatStructured(t *testing.T) {
	for body, want := range map[string]bool{
		`{"messages":[]}`: false,
		`{"messages":[],"response_format":{"type":"text"}}`:                                               false,
		`{"messages":[],"response_format":{"type":"json_object"}}`:                                        true,
		`{"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{}}},"messages":[]}`: true,
		`{"messages":[{"content":"\"response_format\":{\"type\":\"json_object\"}"}]}`:                     false,
	} {
		if got := chatStructured([]byte(body)); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

func TestContUsageAdjust(t *testing.T) {
	// 400 bytes sent, estimated 100 tokens; the continuation's 200 bytes were
	// 20 tokens, so the sent text counts 40 by its ratio
	c := &streamCont{priorTok: 100, priorBytes: 400, contBytes: 200, prefillTok: 30, dropTok: 2}
	got := c.adjust(contUsage{prompt: 1000, cand: 20, cached: 990, thoughts: 7, total: 1027})
	want := contUsage{prompt: 970, cand: 58, cached: 970, thoughts: 7, total: 1035}
	if got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
	// the low estimate when it is lower; cached under the new prompt stays
	c = &streamCont{priorTok: 10, priorBytes: 400, contBytes: 200, prefillTok: 30}
	got = c.adjust(contUsage{prompt: 1000, cand: 20, cached: 500, total: 1020})
	if want := (contUsage{prompt: 970, cand: 30, cached: 500, total: 1000}); got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
}

func TestContModelOK(t *testing.T) {
	if !contModelOK(defContModels, "gemini-4-neon") || contModelOK(defContModels, "gemini-4") || !contModelOK(" a , * ", "x") || contModelOK("", "x") {
		t.Fatal("contModelOK")
	}
}
