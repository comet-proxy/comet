package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const histPlaceholder = `"content":"(no result: this tool call was not completed)"}`

func histCall(id, name string) string {
	return `{"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":"{}"}}`
}

func histPlace(id string) string {
	return `{"role":"tool","tool_call_id":"` + id + `",` + histPlaceholder
}

func TestRepairToolHistory(t *testing.T) {
	u := `{"role":"user","content":"hi"}`
	asst := func(calls ...string) string {
		return `{"role":"assistant","content":null,"tool_calls":[` + strings.Join(calls, ",") + `]}`
	}
	tool := func(id, content string) string {
		return `{"role":"tool","tool_call_id":"` + id + `","content":"` + content + `"}`
	}
	cases := []struct {
		name, in, want string // want "" = unchanged
		added, orphans int
		raw            bool // in is not valid JSON: pass the array on its own
	}{
		{name: "no tools", in: `[` + u + `,{"role":"assistant","content":"yo"},` + u + `]`},
		{name: "valid", in: `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("c1", "ok") + `,` + u + `]`},
		{name: "valid parallel, results out of order",
			in: `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g")) + `,` + tool("c2", "b") + `,` + tool("c1", "a") + `]`},
		{name: "valid with odd whitespace",
			in: "[ " + u + " ,\n " + asst(histCall("c1", "f")) + "\t,\n" + tool("c1", "ok") + " ]"},
		{name: "call still open at the end",
			in:   `[` + u + `,` + asst(histCall("c1", "f")) + `]`,
			want: `[` + u + `,` + asst(histCall("c1", "f")) + `,` + histPlace("c1") + `]`, added: 1},
		{name: "unanswered call, then the user speaks",
			in:    `[` + u + `,` + asst(histCall("c1", "ask")) + `,{"role":"user","content":"never mind"}]`,
			want:  `[` + u + `,` + asst(histCall("c1", "ask")) + `,` + histPlace("c1") + `,{"role":"user","content":"never mind"}]`,
			added: 1},
		{name: "prefix before the first change keeps its bytes",
			in:    "[ " + u + " ,\n" + asst(histCall("c1", "ask")) + " ,\n" + u + " ,\n" + u + " ]",
			want:  "[ " + u + " ,\n" + asst(histCall("c1", "ask")) + `,` + histPlace("c1") + `,` + u + `,` + u + `]`,
			added: 1},
		{name: "parallel calls, some answered",
			in:    `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g"), histCall("c3", "h")) + `,` + tool("c2", "b") + `,` + u + `]`,
			want:  `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g"), histCall("c3", "h")) + `,` + tool("c2", "b") + `,` + histPlace("c1") + `,` + histPlace("c3") + `,` + u + `]`,
			added: 2},
		{name: "orphan result",
			in:      `[` + u + `,` + tool("gone", "42") + `,` + u + `]`,
			want:    `[` + u + `,{"role":"user","content":"[tool result gone] 42"},` + u + `]`,
			orphans: 1},
		{name: "orphan result first and last",
			in:      `[` + tool("a", "1") + `,` + u + `,` + tool("b", "2") + `]`,
			want:    `[{"role":"user","content":"[tool result a] 1"},` + u + `,{"role":"user","content":"[tool result b] 2"}]`,
			orphans: 2},
		{name: "id mismatch: the call gets a placeholder, the result stays as text after it",
			in:    `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("other", "42") + `,` + u + `]`,
			want:  `[` + u + `,` + asst(histCall("c1", "f")) + `,` + histPlace("c1") + `,{"role":"user","content":"[tool result other] 42"},` + u + `]`,
			added: 1, orphans: 1},
		{name: "orphan between parallel results moves behind them",
			in:      `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g")) + `,` + tool("c1", "a") + `,` + tool("x", "?") + `,` + tool("c2", "b") + `,` + u + `]`,
			want:    `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g")) + `,` + tool("c1", "a") + `,` + tool("c2", "b") + `,{"role":"user","content":"[tool result x] ?"},` + u + `]`,
			orphans: 1},
		{name: "second result for the same call",
			in:      `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("c1", "a") + `,` + tool("c1", "again") + `]`,
			want:    `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("c1", "a") + `,{"role":"user","content":"[tool result f] again"}]`,
			orphans: 1},
		{name: "result after the user spoke",
			in:    `[` + u + `,` + asst(histCall("c1", "f")) + `,` + u + `,` + tool("c1", "late") + `]`,
			want:  `[` + u + `,` + asst(histCall("c1", "f")) + `,` + histPlace("c1") + `,` + u + `,{"role":"user","content":"[tool result f] late"}]`,
			added: 1, orphans: 1},
		{name: "orphan content kept as is: escapes, name label, parts, null, other JSON",
			in: `[{"role":"tool","tool_call_id":"a\"b","content":"line\n\"q\" \u00e9"},` +
				`{"role":"tool","name":"lookup","tool_call_id":"z","content":[{"type":"text","text":"p1"},{"type":"text","text":"p2"}]},` +
				`{"role":"tool","tool_call_id":"n","content":null},{"role":"tool","tool_call_id":"e","content":[]},` +
				`{"role":"tool","tool_call_id":"o","content":{"rows":[1,"two"]}},{"role":"tool","tool_call_id":"i","content":42}]`,
			want: `[{"role":"user","content":"[tool result a\"b] line\n\"q\" \u00e9"},` +
				`{"role":"user","content":[{"type":"text","text":"[tool result lookup]"},{"type":"text","text":"p1"},{"type":"text","text":"p2"}]},` +
				`{"role":"user","content":"[tool result n]"},{"role":"user","content":[{"type":"text","text":"[tool result e]"}]},` +
				`{"role":"user","content":"[tool result o] {\"rows\":[1,\"two\"]}"},{"role":"user","content":"[tool result i] 42"}]`,
			orphans: 6},
		{name: "calls split over two assistant messages, answered together",
			in: `[` + u + `,` + asst(histCall("c1", "f")) + `,` + asst(histCall("c2", "g")) + `,` + tool("c1", "a") + `,` + tool("c2", "b") + `,` + u + `]`},
		{name: "assistant between a call and its result",
			in: `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g")) + `,` + tool("c1", "a") + `,` + asst(histCall("c3", "h")) + `,` + tool("c2", "b") + `,` + tool("c3", "c") + `]`},
		{name: "system and developer messages between parallel results",
			in: `[` + u + `,` + asst(histCall("c1", "f"), histCall("c2", "g")) + `,` + tool("c1", "a") + `,{"role":"system","content":"note"},{"role":"developer","content":"note"},` + tool("c2", "b") + `,` + u + `]`},
		{name: "open call, an assistant message, then the user",
			in:    `[` + u + `,` + asst(histCall("c1", "f")) + `,{"role":"assistant","content":"hm"},` + u + `]`,
			want:  `[` + u + `,` + asst(histCall("c1", "f")) + `,{"role":"assistant","content":"hm"},` + histPlace("c1") + `,` + u + `]`,
			added: 1},
		{name: "split calls, one never answered",
			in:    `[` + u + `,` + asst(histCall("c1", "f")) + `,` + asst(histCall("c2", "g")) + `,` + tool("c2", "b") + `,` + u + `]`,
			want:  `[` + u + `,` + asst(histCall("c1", "f")) + `,` + asst(histCall("c2", "g")) + `,` + tool("c2", "b") + `,` + histPlace("c1") + `,` + u + `]`,
			added: 1},
		{name: "orphan stays where it was when no call is open",
			in:      `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("c1", "a") + `,` + tool("x", "?") + `,{"role":"assistant","content":"done"},` + u + `]`,
			want:    `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("c1", "a") + `,{"role":"user","content":"[tool result x] ?"},{"role":"assistant","content":"done"},` + u + `]`,
			orphans: 1},
		{name: "orphan waits while a call is open",
			in:      `[` + u + `,` + asst(histCall("c1", "f")) + `,` + tool("x", "?") + `,` + asst(histCall("c2", "g")) + `,` + tool("c1", "a") + `,` + tool("c2", "b") + `,` + u + `]`,
			want:    `[` + u + `,` + asst(histCall("c1", "f")) + `,` + asst(histCall("c2", "g")) + `,` + tool("c1", "a") + `,` + tool("c2", "b") + `,{"role":"user","content":"[tool result x] ?"},` + u + `]`,
			orphans: 1},
		{name: "duplicate keys: the last one counts, as upstream",
			in: `[` + u + `,{"role":"user","content":null,"tool_calls":[` + histCall("c1", "f") + `],"role":"assistant"},` +
				`{"role":"user","tool_call_id":"zz","content":"ok","role":"tool","tool_call_id":"c1"},{"role":"tool","tool_call_id":"q","role":"user","content":"x"}]`},
		{name: "a message that is not a well-formed object: hands off",
			in: `[` + u + `,` + asst(histCall("c1", "f")) + `,{"role":"user" "content":"x"}]`},
		{name: "array that does not parse to its end: hands off",
			in: `[` + asst(histCall("c1", "f")) + `,{"role":"user","content":"q"},,{"role":"user","content":"z"}]`, raw: true},
		{name: "trailing comma: hands off",
			in: `[` + asst(histCall("c1", "f")) + `,{"role":"user","content":"q"},]`, raw: true},
		{name: "ids that are not strings: hands off",
			in: `[` + u + `,{"role":"assistant","tool_calls":[{"id":1,"type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":2,"content":"x"},` + u + `]`},
		{name: "null call id: hands off",
			in: `[` + u + `,{"role":"assistant","tool_calls":[{"id":null,"type":"function","function":{"name":"f","arguments":"{}"}}]},` + u + `]`},
		{name: "empty call id: hands off",
			in: `[` + u + `,` + asst(histCall("", "f")) + `,` + u + `]`},
		{name: "tool message without an id: hands off",
			in: `[` + u + `,{"role":"tool","content":"x"},` + asst(histCall("c1", "f")) + `,` + u + `]`},
		{name: "ids compared by value, not by spelling",
			in: `[` + u + `,` + asst(histCall(`c/1`, "f")) + `,` + tool("c/1", "ok") + `]`},
		{name: "role not the first key",
			in:    `[{"content":"hi","role":"user"},{"tool_calls":[` + histCall("c1", "f") + `],"content":"","role":"assistant"},{"content":"x","role":"user"}]`,
			want:  `[{"content":"hi","role":"user"},{"tool_calls":[` + histCall("c1", "f") + `],"content":"","role":"assistant"},` + histPlace("c1") + `,{"content":"x","role":"user"}]`,
			added: 1},
		{name: "empty and null tool_calls", in: `[` + u + `,{"role":"assistant","content":"a","tool_calls":[]},{"role":"assistant","content":"b","tool_calls":null},` + u + `]`},
		{name: "not an array", in: `"text"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := []byte(`{"messages":` + c.in + `,"model":"gemini-x"}`)
			var m [1]member
			if c.raw {
				b = []byte(c.in)
				m[0].value = span{0, len(b)}
			} else if !scanTop(b, m[:], "messages") {
				t.Fatal("scan")
			}
			before := string(b)
			got, fix := repairToolHistory(b, m[0].value)
			if string(b) != before {
				t.Fatal("input modified")
			}
			if c.want == "" {
				if got != nil {
					t.Fatalf("valid history rewritten:\n%s", got)
				}
				return
			}
			if string(got) != c.want {
				t.Fatalf("got\n%s\nwant\n%s", got, c.want)
			}
			if fix.added != c.added || fix.orphans != c.orphans {
				t.Fatalf("counts %+v, want added=%d orphans=%d", fix, c.added, c.orphans)
			}
			if !json.Valid(got) {
				t.Fatal("output is not JSON")
			}
			// a repaired history is valid: repairing it again changes nothing
			if again, _ := repairToolHistory(got, span{0, len(got)}); again != nil {
				t.Fatalf("not idempotent:\n%s", again)
			}
			// and it gives the same bytes every time
			if twice, _ := repairToolHistory(b, m[0].value); string(twice) != string(got) {
				t.Fatal("not deterministic")
			}
		})
	}
}

// The gate is part of the scan every chat request gets: it must only fire on
// messages that take part in tool calling, whatever the text says.
func TestToolHistoryGate(t *testing.T) {
	for body, want := range map[string]bool{
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`:                                                              false,
		`{"model":"m","messages":[{"role":"user","content":"say \"tool_calls\" and \"role\":\"tool\""}]}`:                        false,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"{\"role\":\"tool\"}"}]}]}`:                    false,
		`{"model":"m","messages":[{"role":"assistant","content":"a"},{"role":"assistant","tool_calls":[]}]}`:                     false,
		`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"x","content":"y"}]}`:             true,
		`{"model":"m","messages":[{"content":"y","tool_call_id":"x","role":"tool"}]}`:                                            true,
		`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[` + histCall("c", "f") + `]}]}`:               true,
		`{"model":"m","messages":[{"content":null,"tool_calls":[` + histCall("c", "f") + `],"role":"assistant"}],"stream":true}`: true,
		// duplicate keys: the last one counts
		`{"model":"m","messages":[{"role":"tool","tool_call_id":"x","content":"y","role":"user"}]}`: false,
		`{"model":"m","messages":[{"role":"user","content":"y","role":"tool"}]}`:                    true,
		`{"model":"m","messages":"x"}`: false,
		`{"model":"m"}`:                false,
	} {
		ri := &reqInfo{ep: epChat}
		if err := scanRequest([]byte(body), ri, ""); err != nil {
			t.Fatal(err)
		}
		if ri.toolTurns != want {
			t.Errorf("toolTurns=%v, want %v: %s", ri.toolTurns, want, body)
		}
	}
	// other protocols have their own shapes and are not looked at
	ri := &reqInfo{ep: epMessages}
	_ = scanRequest([]byte(`{"model":"m","messages":[{"role":"tool","content":"x"}]}`), ri, "")
	if ri.toolTurns {
		t.Fatal("gate fired outside chat")
	}
}

func featureStat(t *testing.T, h *harness, name string) float64 {
	t.Helper()
	r, err := http.Get(h.srv.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return mustJSON(t, b)["features"].(map[string]any)[name].(float64)
}

// The case seen in production: the model called an interactive tool, the user
// typed a new message instead of answering, and the client sent the call
// without a result.
func TestChatToolHistoryRepaired(t *testing.T) {
	const secret = "PRIVATE-USER-TEXT"
	head := `{"role":"user","content":"start"},{"role":"assistant","content":null,"tool_calls":[` + histCall("call_1", "ask_user") + `]}`
	tail := `{"role":"user","content":"` + secret + `"}`
	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			h := newHarness(t, []string{"gho_aaa"}, nil)
			body := `{"model":"gemini-x","stream":` + stream + `,"messages":[` + head + `,` + tail + `],"tools":[{"type":"function","function":{"name":"ask_user"}}]}`
			resp, out := h.do(t, "/chat/completions", body, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, out)
			}
			want := `{"model":"gemini-x","stream":` + stream + `,"messages":[` + head + `,` + histPlace("call_1") + `,` + tail + `],"tools":[{"type":"function","function":{"name":"ask_user"}}]}`
			if got := string(h.f.requests("/chat/completions")[0].body); got != want {
				t.Fatalf("upstream got\n%s\nwant\n%s", got, want)
			}
			if n := featureStat(t, h, "chat_history_repaired"); n != 1 {
				t.Fatalf("chat_history_repaired=%v", n)
			}
			if n := featureStat(t, h, "chat_tool_results_added"); n != 1 {
				t.Fatalf("chat_tool_results_added=%v", n)
			}
			r, _ := http.Get(h.srv.URL + "/metrics")
			mb, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if !strings.Contains(string(mb), `comet_feature_total{event="chat_history_repaired"} 1`) {
				t.Fatalf("metrics:\n%s", mb)
			}
			logs := h.logs.String()
			if !strings.Contains(logs, `event="chat tool history repaired"`) || !strings.Contains(logs, "model=gemini-x results_added=1 orphan_results=0") {
				t.Fatalf("no repair log line:\n%s", logs)
			}
			if strings.Contains(logs, secret) || strings.Contains(logs, "ask_user") || strings.Contains(logs, "call_1") {
				t.Fatalf("log line carries request content:\n%s", logs)
			}

			// the client sends what comet sent upstream (another proxy repaired
			// it, or the same turn is replayed): nothing left to do
			resp, out = h.do(t, "/chat/completions", want, nil)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, out)
			}
			if got := string(h.f.requests("/chat/completions")[1].body); got != want {
				t.Fatalf("repaired history changed again:\n%s", got)
			}
			if n := featureStat(t, h, "chat_history_repaired"); n != 1 {
				t.Fatalf("counted a repair for a valid history: %v", n)
			}
		})
	}
}

func TestChatToolHistoryThroughProxy(t *testing.T) {
	u := `{"role":"user","content":"hi"}`
	calls := `{"role":"assistant","content":null,"tool_calls":[` + histCall("c1", "f") + `,` + histCall("c2", "g") + `]}`
	broken := `[` + u + `,` + calls + `,{"role":"tool","tool_call_id":"c2","content":"b"},{"role":"tool","tool_call_id":"zz","content":"stray"},` + u + `]`
	fixed := `[` + u + `,` + calls + `,{"role":"tool","tool_call_id":"c2","content":"b"},` + histPlace("c1") + `,{"role":"user","content":"[tool result zz] stray"},` + u + `]`
	valid := `[` + u + `, ` + calls + `, {"role":"tool","tool_call_id":"c1","content":"a"}, {"role":"tool","tool_call_id":"c2","content":"b"}, ` + u + `]`

	send := func(t *testing.T, h *harness, body string) string {
		t.Helper()
		n := len(h.f.requests("/chat/completions"))
		resp, out := h.do(t, "/chat/completions", body, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
		return string(h.f.requests("/chat/completions")[n].body)
	}

	t.Run("gemini repaired", func(t *testing.T) {
		h := newHarness(t, []string{"gho_aaa"}, nil)
		if got, want := send(t, h, `{"messages":`+broken+`,"model":"gemini-x"}`), `{"messages":`+fixed+`,"model":"gemini-x"}`; got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
		if a, o := featureStat(t, h, "chat_tool_results_added"), featureStat(t, h, "chat_orphan_tool_results"); a != 1 || o != 1 {
			t.Fatalf("added=%v orphans=%v", a, o)
		}
	})
	t.Run("gemini valid history is forwarded byte for byte", func(t *testing.T) {
		h := newHarness(t, []string{"gho_aaa"}, nil)
		for _, body := range []string{
			`{"messages":` + valid + `,"model":"gemini-x","stream":true}`,
			`{"messages":` + valid + `,"model":"gemini-x"}`,
			`{"model":"gemini-x","messages":[` + u + `,{"role":"assistant","content":"yo"},` + u + `]}`,
		} {
			if got := send(t, h, body); got != body {
				t.Fatalf("got\n%s\nwant\n%s", got, body)
			}
		}
		if n := featureStat(t, h, "chat_history_repaired"); n != 0 {
			t.Fatalf("chat_history_repaired=%v", n)
		}
		if strings.Contains(h.logs.String(), "history repaired") {
			t.Fatal("logged a repair")
		}
	})
	t.Run("other model families are left alone", func(t *testing.T) {
		// Claude reads a trailing assistant message as a prefill and reports
		// its own, precise errors; GPT models have different rules
		h := newHarness(t, []string{"gho_aaa"}, nil)
		for _, model := range []string{"claude-sonnet-4.5", "chat-m"} {
			body := `{"messages":` + broken + `,"model":"` + model + `"}`
			if got := send(t, h, body); got != body {
				t.Fatalf("%s: got\n%s", model, got)
			}
		}
		if n := featureStat(t, h, "chat_history_repaired"); n != 0 {
			t.Fatalf("chat_history_repaired=%v", n)
		}
	})
	t.Run("alias to a gemini model", func(t *testing.T) {
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ModelMap = "fast=gemini-x" })
		if got, want := send(t, h, `{"model":"fast","messages":`+broken+`}`), `{"model":"gemini-x","messages":`+fixed+`}`; got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
	})
	t.Run("switch off", func(t *testing.T) {
		h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.ChatToolHistory = false })
		body := `{"messages":` + broken + `,"model":"gemini-x"}`
		if got := send(t, h, body); got != body {
			t.Fatalf("got\n%s", got)
		}
	})
	t.Run("together with part stripping", func(t *testing.T) {
		h := newHarness(t, []string{"gho_aaa"}, nil)
		body := `{"model":"gemini-x","messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]},` +
			calls + `,` + u + `]}`
		got := send(t, h, body)
		var doc struct {
			Messages []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"tool_call_id"`
				Content    any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(got), &doc); err != nil {
			t.Fatalf("%v: %s", err, got)
		}
		if strings.Contains(got, "input_audio") || len(doc.Messages) != 5 ||
			doc.Messages[2].Role != "tool" || doc.Messages[2].ToolCallID != "c1" ||
			doc.Messages[3].Role != "tool" || doc.Messages[3].ToolCallID != "c2" || doc.Messages[4].Role != "user" {
			t.Fatalf("got\n%s", got)
		}
	})
}

func FuzzRepairToolHistory(f *testing.F) {
	f.Add(`[{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"f","arguments":"{}"}}]},{"role":"user","content":"x"}]`)
	f.Add(`[{"role":"tool","tool_call_id":"a","content":[{"type":"text","text":"x"}]},{"role":"tool","content":null}]`)
	f.Add(`[{"role":"assistant","tool_calls":[{"id":"a"},{"id":"a\\"}]},{"role":"tool","tool_call_id":"a"},{"role":"tool","tool_call_id":7}]`)
	f.Add(`[00`)
	f.Add(`[{]`)
	f.Fuzz(func(t *testing.T, d string) {
		b := []byte(d)
		chatTail(b, span{0, len(b)})                    // must not panic on anything
		got, _ := repairToolHistory(b, span{0, len(b)}) // nor this
		if got == nil || !json.Valid(b) {
			return
		}
		if !json.Valid(got) {
			t.Fatalf("invalid output %q for %q", got, d)
		}
		if again, _ := repairToolHistory(got, span{0, len(got)}); again != nil {
			t.Fatalf("not idempotent: %q -> %q -> %q", d, got, again)
		}
	})
}

// The gate rides on the walk over the messages the scan already did for the
// initiator: on a tool-less body it adds one role lookup per message.
func BenchmarkToolHistoryGate5MB(b *testing.B) {
	body := benchBody(5 << 20)
	var m [1]member
	scanTop(body, m[:], "messages")
	b.Run("walk", func(b *testing.B) { // what the scan did before the gate existed
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, n := arrayEnds(body, m[0].value); n != 4 {
				b.Fatal(n)
			}
		}
	})
	b.Run("walk+gate", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, hit := chatTail(body, m[0].value); hit {
				b.Fatal("false positive")
			}
		}
	})
}

// A valid agent history of 200 tool rounds: what a Gemini chat request with
// tools pays for the check when nothing needs repair.
func BenchmarkRepairToolHistoryValid(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`[{"role":"user","content":"go"}`)
	res := strings.Repeat("output line\\n", 400)
	for i := 0; i < 200; i++ {
		id := "call_" + itoa(i)
		sb.WriteString(`,{"role":"assistant","content":null,"tool_calls":[` + histCall(id, "run") + `]},{"role":"tool","tool_call_id":"` + id + `","content":"` + res + `"}`)
	}
	sb.WriteString(`]`)
	body := []byte(sb.String())
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if rep, _ := repairToolHistory(body, span{0, len(body)}); rep != nil {
			b.Fatal("changed")
		}
	}
}
