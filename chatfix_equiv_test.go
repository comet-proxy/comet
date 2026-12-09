package main

// toolIndexer against the code it replaced (refToolIndexer in
// streamref_test.go), the same way streamequiv_test.go checks the pinner.

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func checkIndexerEquiv(t *testing.T, rng *rand.Rand, stream string) bool {
	t.Helper()
	return checkFilterEquiv(t, rng, stream,
		func() streamFilter { return newToolIndexer() },
		func() streamFilter { return newRefToolIndexer() })
}

var indexerCases = []string{
	// text block first: Copilot's first call has index 1
	sseData(`{"id":"c1","choices":[{"index":0,"delta":{"content":"Let me check."}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_a","type":"function","function":{"name":"f","arguments":""}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"a\":"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_b","function":{"name":"g"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"function":{"arguments":"1}"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + "data: [DONE]\n\n",
	// several calls on one line, a length change (9 -> 10 and beyond), spacing
	sseData(`{"choices":[{"delta":{"tool_calls":[{"index":5},{"index":3},{"index":5},{ "index" : 9 }]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":20},{"index":21},{"index":22},{"index":23},{"index":24},{"index":25},{"index":26},{"index":27},{"index":28},{"index":29},{"index":30}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":30},{"index":3}]}},{"delta":{"tool_calls":[{"index":9}]}}]}`),
	// indexes of the wrong kind, odd shapes, malformed lines
	sseData(`{"choices":[{"delta":{"tool_calls":[{"index":"1"},{"index":-1},{"index":1.5},{"index":null},{"index":1234567890123456789},{"index":123456789012345678}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":{"index":1}}}]}`,
		`{"choices":[{"delta":{"tool_calls":[1,"x",null,{}]}}]}`,
		`{"choices":{"delta":{"tool_calls":[{"index":1}]}}}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1}]}}]`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1},]}}]}`,
		`{"tool_calls":[{"index":1}]}`,
		`"tool_calls"`, `{`) +
		"data:{\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":7}]}}]}\r\n" +
		"data:   {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":7}]}}]}  \n" +
		": tool_calls\nevent: tool_calls\n" +
		`data: {"choices":[{"delta":{"content":"\"tool_calls\":[{\"index\":4}]"}}]}` + "\n",
	sseData(`{"choices":[{"delta":{"tool_calls":[{"index":1}]}}]}`) + `data: {"choices":[{"delta":{"tool_calls":[{"index":1}]}}]}`,
}

func TestToolIndexerEquivCases(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(4))
	for _, c := range indexerCases {
		for k := 0; k < 50; k++ {
			if !checkIndexerEquiv(t, rng, c) {
				break
			}
		}
	}
}

func (g eventGen) toolIndex() string {
	switch g.rng.Intn(16) {
	case 0:
		return g.pick(`"1"`, "-1", "1.5", "null", "1234567890123456789", "123456789012345678", "01")
	}
	return fmt.Sprint(g.rng.Intn(14))
}

func (g eventGen) chatEvent() string {
	switch g.rng.Intn(8) {
	case 0:
		return g.pick(`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`, `[DONE]`, `{"choices":[]}`,
			`{"choices":[{"delta":{"content":"tool_calls"}}]}`, `{"tool_calls":[{"index":3}]}`)
	}
	var choices []string
	for c := 1 + g.rng.Intn(2); c > 0; c-- {
		var calls []string
		for k := g.rng.Intn(4); k > 0; k-- {
			if g.rng.Intn(12) == 0 {
				calls = append(calls, g.pick("1", `"x"`, "null", "{}"))
				continue
			}
			calls = append(calls, g.obj(g.maybe(g.kv("index", g.toolIndex())), g.maybe(g.kv("id", g.str("call"))),
				g.kv("function", `{"arguments":"{\"index\":3}"}`)))
		}
		tc := g.kv("tool_calls", "["+strings.Join(calls, ","+g.sp())+"]")
		if g.rng.Intn(12) == 0 {
			tc = g.kv("tool_calls", g.pick("null", `{"index":1}`))
		}
		choices = append(choices, g.obj(g.kv("index", "0"), g.kv("delta", g.obj(g.maybe(g.kv("role", `"assistant"`)), tc))))
	}
	return g.obj(g.kv("id", `"c1"`), g.maybe(g.kv("model", `"claude"`)), g.kv("choices", "["+strings.Join(choices, ",")+"]"))
}

func (g eventGen) chatStream() string {
	var b strings.Builder
	for k := 1 + g.rng.Intn(12); k > 0; k-- {
		js := g.chatEvent()
		if g.rng.Intn(12) == 0 {
			js = js[:g.rng.Intn(len(js)+1)]
		}
		if g.rng.Intn(15) == 0 {
			b.WriteString(": tool_calls\n")
		}
		b.WriteString(g.pick("data: ", "data: ", "data:", "data:  ") + js + g.pick("", "", " ") + g.pick("\n\n", "\n\n", "\r\n\r\n", "\n"))
	}
	if g.rng.Intn(5) == 0 {
		ev := "data: " + g.chatEvent()
		b.WriteString(ev[:g.rng.Intn(len(ev)+1)])
	}
	return b.String()
}

func TestToolIndexerEquivRandom(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(5))
	g := eventGen{rng}
	n := rounds(10000)
	for i := 0; i < n; i++ {
		if !checkIndexerEquiv(t, rng, g.chatStream()) {
			return
		}
	}
}

// A renumbered tool call delta costs no allocation once the indexer's
// buffers have grown.
func TestToolIndexerNoAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under -race")
	}
	ti := newToolIndexer()
	line := []byte(`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"a\":"}},{"index":12}]}}]}` + "\n\n")
	want := strings.Replace(strings.Replace(string(line), `"index":1,`, `"index":0,`, 1), `"index":12}`, `"index":1}`, 1)
	for i := 0; i < 3; i++ {
		if got := string(ti.feed(line)); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	if n := testing.AllocsPerRun(1000, func() { ti.feed(line) }); n != 0 {
		t.Errorf("renumbered tool call: %v allocs per line, want 0", n)
	}
}
