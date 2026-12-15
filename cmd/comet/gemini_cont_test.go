package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const contPath = "/v1beta/models/gemini-x:streamGenerateContent?alt=sse"

const contReq = `{"contents":[{"role":"user","parts":[{"text":"describe the sea"}]}],"generationConfig":{"maxOutputTokens":8192,"thinkingConfig":{"includeThoughts":true}}}`

func cDelta(id, field, s string) string {
	b, _ := json.Marshal(s)
	return `{"id":"` + id + `","model":"m-` + id + `","choices":[{"index":0,"delta":{"` + field + `":` + string(b) + `}}]}`
}

func cText(id, s string) string { return cDelta(id, "content", s) }

func cFinish(id string, prompt, completion, cached int) string {
	b, _ := json.Marshal(map[string]any{"id": id, "choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "delta": map[string]any{}}},
		"usage": map[string]any{"prompt_tokens": prompt, "completion_tokens": completion, "prompt_tokens_details": map[string]any{"cached_tokens": cached}}})
	return string(b)
}

// cBroken is a stream Copilot resets after these lines.
func cBroken(lines ...string) reply {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("data: " + l + "\n\n")
	}
	return reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{b.String()}, abort: true}
}

type contOut struct {
	text, thoughts string
	finishes       []string
	errs           int
	usage          map[string]any
	ids            map[string]bool
	calls          int
}

func parseContOut(t *testing.T, out string) contOut {
	t.Helper()
	o := contOut{ids: map[string]bool{}}
	for _, ev := range sseEvents(t, out) {
		if ev["error"] != nil {
			o.errs++
			continue
		}
		o.ids[ev["responseId"].(string)+"/"+ev["modelVersion"].(string)] = true
		if u, ok := ev["usageMetadata"].(map[string]any); ok {
			o.usage = u
		}
		c := ev["candidates"].([]any)[0].(map[string]any)
		if f, _ := c["finishReason"].(string); f != "" {
			o.finishes = append(o.finishes, f)
		}
		for _, p := range partsOf(ev) {
			switch {
			case p["functionCall"] != nil:
				o.calls++
			case p["thought"] == true:
				o.thoughts += p["text"].(string)
			default:
				o.text += p["text"].(string)
			}
		}
	}
	return o
}

func contHarness(t *testing.T, models string) *harness {
	return newHarness(t, []string{"gho_aaa"}, func(c *Config) {
		c.StreamContinue, c.StreamContinueModels = true, models
	})
}

func init() { contRetryWait = 10 * time.Millisecond }

// lastAssistant is the content of the trailing assistant message of a chat body, "" if none.
func lastAssistant(t *testing.T, body []byte) (string, map[string]any) {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("body: %v %s", err, body)
	}
	msgs := req["messages"].([]any)
	m := msgs[len(msgs)-1].(map[string]any)
	if m["role"] != "assistant" {
		return "", req
	}
	return m["content"].(string), req
}

func TestStreamContinueJoins(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	h.f.push("gho_aaa",
		cBroken(cDelta("c1", "reasoning_text", "think"), cText("c1", "The waves crash "), cText("c1", "while")),
		sse(cDelta("c2", "reasoning_text", "again"), cDelta("c2", "reasoning_opaque", "SIG2"), cText("c2", "while below,"), cText("c2", " the sea."),
			cFinish("c2", 1000, 20, 900)))
	resp, out := gdo(t, h, contPath, contReq, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	o := parseContOut(t, out)
	if o.text != "The waves crash while below, the sea." || o.errs != 0 || o.thoughts != "think" || len(o.finishes) != 1 || o.finishes[0] != "STOP" {
		t.Fatalf("%+v\n%s", o, out)
	}
	if len(o.ids) != 1 || !o.ids["c1/m-c1"] {
		t.Fatalf("ids %v", o.ids)
	}
	if !strings.Contains(out, `"thoughtSignature":"SIG2"`) {
		t.Fatalf("signature: %s", out)
	}
	// prompt 1000 - high(The waves crash)=5; candidates low(The waves crash while)=3
	// + 20 - high(while)=2; cached stays under the prompt
	u := o.usage
	if u["promptTokenCount"] != 995.0 || u["candidatesTokenCount"] != 21.0 || u["cachedContentTokenCount"] != 900.0 || u["totalTokenCount"] != 1016.0 {
		t.Fatalf("usage %v", u)
	}
	chats := h.f.requests("/chat/completions")
	if len(chats) != 2 {
		t.Fatalf("requests %d", len(chats))
	}
	pre, req := lastAssistant(t, chats[1].body)
	if pre != "The waves crash" || req["max_tokens"] != 8189.0 {
		t.Fatalf("continuation body %s", chats[1].body)
	}
	if a, _ := lastAssistant(t, chats[0].body); a != "" {
		t.Fatal("first request has a prefill")
	}
	if chats[1].header.Get("X-Initiator") != "agent" {
		t.Fatal("continuation must be an agent turn")
	}
	if logs := h.logs.String(); !strings.Contains(logs, "cont=joined_overlap") || !strings.Contains(logs, "tries=2") || !strings.Contains(logs, "stream continuation") {
		t.Fatalf("logs %s", logs)
	}
	if st := h.s.stats.streamConts.snapshot(); st["gemini joined_overlap"] != 1 || st["gemini sent"] != 1 {
		t.Fatalf("stats %v", st)
	}
}

// With the feature off, and on for a request it never continues, the client
// gets the same bytes as before; streams that do not break are the same with
// it on.
func TestStreamContinueOffUnchanged(t *testing.T) {
	t.Parallel()
	toolCall := `{"id":"c1","choices":[{"index":0,"delta":{"reasoning_opaque":"S","tool_calls":[{"index":0,"id":"call_1","function":{"name":"get","arguments":"{\"q\":1}"}}]}}]}`
	for _, sc := range []struct {
		name   string
		reply  func() reply
		breaks bool
	}{
		{"broken text", func() reply { return cBroken(cText("c1", "The waves crash "), cText("c1", "while")) }, true},
		{"broken call", func() reply { return cBroken(cText("c1", "Checking."), toolCall) }, true},
		{"text", func() reply {
			return sse(cDelta("c1", "reasoning_text", "t"), cText("c1", "Hello "), cText("c1", "there."), cFinish("c1", 10, 3, 0))
		}, false},
		{"call", func() reply {
			return sse(cText("c1", "Checking."), toolCall, `{"choices":[{"index":0,"finish_reason":"tool_calls","delta":{}}],"usage":{"prompt_tokens":9,"completion_tokens":4}}`)
		}, false},
	} {
		run := func(on bool, models string) string {
			h := newHarness(t, []string{"gho_aaa"}, func(c *Config) { c.StreamContinue, c.StreamContinueModels = on, models })
			h.f.push("gho_aaa", sc.reply())
			body := `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[{"name":"get","parameters":{"type":"OBJECT"}}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`
			_, out := gdo(t, h, contPath, body, map[string]string{"X-Request-Id": "req-1"})
			if n := len(h.f.requests("/chat/completions")); n != 1 {
				t.Fatalf("%s: %d requests", sc.name, n)
			}
			return out
		}
		off := run(false, "*")
		if got := run(true, "other-model"); got != off {
			t.Errorf("%s: denied model differs\noff %q\non  %q", sc.name, off, got)
		}
		if !sc.breaks {
			if got := run(true, "*"); got != off {
				t.Errorf("%s: unbroken stream differs\noff %q\non  %q", sc.name, off, got)
			}
		} else if !strings.Contains(off, `{"error":{"code":502`) {
			t.Errorf("%s: no error event: %s", sc.name, off)
		}
	}
}

func TestStreamContinueMismatchRetries(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	h.f.push("gho_aaa",
		cBroken(cText("c1", "The se"), cText("c1", "a is rest"), cText("c1", "le")),
		sse(cText("c2", "calm today."), cFinish("c2", 100, 5, 0)),
		sse(cText("c3", "ss and wide."), cFinish("c3", 100, 5, 0)))
	_, out := gdo(t, h, contPath, contReq, nil)
	o := parseContOut(t, out)
	if o.text != "The sea is restless and wide." || o.errs != 0 || len(o.finishes) != 1 {
		t.Fatalf("%+v\n%s", o, out)
	}
	chats := h.f.requests("/chat/completions")
	if len(chats) != 3 {
		t.Fatalf("requests %d", len(chats))
	}
	if p, _ := lastAssistant(t, chats[1].body); p != "The sea is" {
		t.Fatalf("overlap prefill %q", p)
	}
	if p, _ := lastAssistant(t, chats[2].body); p != "The sea is restle" {
		t.Fatalf("exact prefill %q", p)
	}
	if !strings.Contains(h.logs.String(), "cont=mismatch,joined_exact") {
		t.Fatalf("logs %s", h.logs.String())
	}
}

// Complete calls went out: the stream ends as complete, without another request.
func TestStreamContinueFunctionCallEnds(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	h.f.push("gho_aaa", cBroken(cText("c1", "Checking."),
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get","arguments":"{\"q\":1}"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","function":{"name":"get","arguments":"{\"q\":"}}]}}]}`))
	body := `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[{"name":"get","parameters":{"type":"OBJECT"}}]}]}`
	_, out := gdo(t, h, contPath, body, nil)
	o := parseContOut(t, out)
	if o.errs != 0 || o.calls != 1 || len(o.finishes) != 1 || o.finishes[0] != "STOP" || o.usage == nil || o.usage["candidatesTokenCount"].(float64) < 1 {
		t.Fatalf("%+v\n%s", o, out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 1 {
		t.Fatalf("requests %d", n)
	}
	if !strings.Contains(h.logs.String(), "cont=fn_call_end") {
		t.Fatal(h.logs.String())
	}
}

// The model answered again from the top: the client gets the original error.
func TestStreamContinueRestart(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	answer := "The sea is wide and blue and the waves roll in slowly."
	h.f.push("gho_aaa",
		cBroken(cText("c1", answer[:43])),
		sse(cText("c2", answer), cFinish("c2", 100, 5, 0)),
		sse(cText("c3", answer), cFinish("c3", 100, 5, 0)))
	_, out := gdo(t, h, contPath, contReq, nil)
	o := parseContOut(t, out)
	if o.text != answer[:43] || o.errs != 1 || len(o.finishes) != 0 || !strings.Contains(out, "upstream stream failed") {
		t.Fatalf("%+v\n%s", o, out)
	}
	if !strings.Contains(h.logs.String(), "cont=mismatch,restart") {
		t.Fatal(h.logs.String())
	}
}

// At most contMax continuations; then the client gets the error.
func TestStreamContinueLimit(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	h.f.push("gho_aaa",
		cBroken(cText("c1", "One two ")),
		cBroken(cText("c2", "three four ")),
		cBroken(cText("c3", "five six ")))
	_, out := gdo(t, h, contPath, contReq, nil)
	o := parseContOut(t, out)
	if o.text != "One two three four five six " || o.errs != 1 {
		t.Fatalf("%+v\n%s", o, out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 3 {
		t.Fatalf("requests %d", n)
	}
	if p, _ := lastAssistant(t, h.f.requests("/chat/completions")[2].body); p != "One two three four" {
		t.Fatalf("prefill %q", p)
	}
	if !strings.Contains(h.logs.String(), "cont=joined_exact,joined_exact,limit") {
		t.Fatal(h.logs.String())
	}
}

// Continuation requests that fail count as continuations; the error the
// client gets is the break's.
func TestStreamContinueUpstreamFails(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	h.f.push("gho_aaa", cBroken(cText("c1", "One two ")),
		reply{status: 500, body: `{"error":{"message":"boom"}}`}, reply{status: 503, body: `{"error":{"message":"busy"}}`})
	_, out := gdo(t, h, contPath, contReq, nil)
	o := parseContOut(t, out)
	if o.text != "One two " || o.errs != 1 || !strings.Contains(out, "upstream stream failed") {
		t.Fatalf("%+v\n%s", o, out)
	}
	if n := len(h.f.requests("/chat/completions")); n != 3 {
		t.Fatalf("requests %d", n)
	}
	if !strings.Contains(h.logs.String(), "cont=upstream_fail") {
		t.Fatal(h.logs.String())
	}
}

func TestStreamContinueRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, models, body, event string
	}{
		{"structured", "*", `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"responseMimeType":"application/json"}}`, "structured"},
		{"model", "gemini-4-neon", contReq, "model"},
	} {
		h := contHarness(t, tc.models)
		h.f.push("gho_aaa", cBroken(cText("c1", "One two ")))
		_, out := gdo(t, h, contPath, tc.body, nil)
		if o := parseContOut(t, out); o.errs != 1 || len(h.f.requests("/chat/completions")) != 1 {
			t.Fatalf("%s: %+v", tc.name, o)
		}
		if !strings.Contains(h.logs.String(), "cont="+tc.event) {
			t.Fatalf("%s: %s", tc.name, h.logs.String())
		}
	}
}

// Upstream went silent after complete calls: the stream ends as complete
// once the idle timeout cuts it.
func TestStreamContinueIdleAfterCall(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) {
		c.StreamContinue, c.StreamContinueModels, c.IdleTimeout = true, "*", 200*time.Millisecond
	})
	r := cBroken(cText("c1", "Checking."),
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get","arguments":"{\"q\":1}"}}]}}]}`)
	r.abort, r.hold = false, make(chan struct{})
	h.f.push("gho_aaa", r)
	body := `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[{"name":"get","parameters":{"type":"OBJECT"}}]}]}`
	_, out := gdo(t, h, contPath, body, nil)
	o := parseContOut(t, out)
	if o.errs != 0 || o.calls != 1 || len(o.finishes) != 1 || o.finishes[0] != "STOP" {
		t.Fatalf("%+v\n%s", o, out)
	}
}

// A continuation that ends without adding anything is not an end: the client
// gets the break's error, not a truncated answer marked complete.
func TestStreamContinueEmptyIsNotEnd(t *testing.T) {
	t.Parallel()
	for name, cont := range map[string]reply{
		"finish only":     sse(cFinish("c2", 100, 0, 0)),
		"overlap only":    sse(cText("c2", "rest"), cFinish("c2", 100, 1, 0)),
		"whitespace only": sse(cText("c2", "rest  "), cFinish("c2", 100, 1, 0)),
	} {
		h := contHarness(t, "*")
		h.f.push("gho_aaa", cBroken(cText("c1", "The sea is rest")), cont)
		_, out := gdo(t, h, contPath, contReq, nil)
		o := parseContOut(t, out)
		if o.errs != 1 || len(o.finishes) != 0 || strings.TrimSpace(o.text) != "The sea is rest" {
			t.Fatalf("%s: %+v\n%s", name, o, out)
		}
		if !strings.Contains(h.logs.String(), "empty") {
			t.Fatalf("%s: %s", name, h.logs.String())
		}
	}
}

// A server error event breaks the stream like a reset; the usage that comes
// in the chunk that settles the seam is still rewritten with the overlap.
func TestStreamContinueErrorEventAndUsageInSeamChunk(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	errEv := reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"},
		chunks: []string{"data: " + cText("c1", "The waves crash while") + "\n\n" + `data: {"error":{"message":"boom","code":500}}` + "\n\n"},
		hold:   make(chan struct{})} // left open: comet must not wait for it
	last := `{"id":"c2","choices":[{"index":0,"delta":{"content":"while below."},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":20}}`
	h.f.push("gho_aaa", errEv, sse(last))
	_, out := gdo(t, h, contPath, contReq, nil)
	o := parseContOut(t, out)
	if o.text != "The waves crash while below." || o.errs != 0 {
		t.Fatalf("%+v\n%s", o, out)
	}
	// candidates: low(The waves crash while)=3 + 20 - high(while)=2
	if o.usage["candidatesTokenCount"] != 21.0 || o.usage["promptTokenCount"] != 995.0 {
		t.Fatalf("usage %v", o.usage)
	}
}

// Over COMET_STREAM_CONTINUE_BUDGET the body is not held and the stream
// behaves as with the feature off.
func TestStreamContinueBudget(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) {
		c.StreamContinue, c.StreamContinueModels, c.StreamContinueBudget = true, "*", 10
	})
	h.f.push("gho_aaa", cBroken(cText("c1", "One two ")))
	_, out := gdo(t, h, contPath, contReq, nil)
	if o := parseContOut(t, out); o.errs != 1 || len(h.f.requests("/chat/completions")) != 1 {
		t.Fatalf("%+v", o)
	}
	if !strings.Contains(h.logs.String(), "cont=budget") || h.s.contHeld.Load() != 0 {
		t.Fatalf("held %d: %s", h.s.contHeld.Load(), h.logs.String())
	}
	// within it: held while streaming, given back after
	h2 := contHarness(t, "*")
	h2.f.push("gho_aaa", cBroken(cText("c1", "One two ")), sse(cText("c2", "three."), cFinish("c2", 10, 2, 0)))
	_, out = gdo(t, h2, contPath, contReq, nil)
	if o := parseContOut(t, out); o.errs != 0 || h2.s.contHeld.Load() != 0 {
		t.Fatalf("%+v held %d", o, h2.s.contHeld.Load())
	}
}

// No new continuation while draining.
func TestStreamContinueDraining(t *testing.T) {
	t.Parallel()
	h := contHarness(t, "*")
	h.s.draining.Store(true)
	h.f.push("gho_aaa", cBroken(cText("c1", "One two ")))
	_, out := gdo(t, h, contPath, contReq, nil)
	if o := parseContOut(t, out); o.errs != 1 || len(h.f.requests("/chat/completions")) != 1 || !strings.Contains(h.logs.String(), "cont=draining") {
		t.Fatalf("%+v %s", o, h.logs.String())
	}
}
