package main

// The stream filters against the code they replaced (streamref_test.go): for
// every stream, split into chunks anywhere, the bytes written must be the
// same. Ids the pinner makes up (oi_<index>_<random>) are compared by order
// of first appearance, since each pinner draws its own.

import (
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

var madeUpID = regexp.MustCompile(`oi_[0-9]+_[0-9a-f]{16}`)

// idNormalizer replaces made-up ids with their order of first appearance,
// across all the chunks of one stream.
type idNormalizer map[string]string

func (n idNormalizer) norm(b []byte) string {
	return madeUpID.ReplaceAllStringFunc(string(b), func(id string) string {
		if r, ok := n[id]; ok {
			return r
		}
		r := fmt.Sprintf("oi_MADE_UP_%d", len(n))
		n[id] = r
		return r
	})
}

// splitAt cuts s into chunks at random places (sometimes one byte at a time,
// sometimes whole).
func splitAt(rng *rand.Rand, s string) []string {
	var out []string
	maxLen := 1 + rng.Intn(len(s)+1)
	if rng.Intn(8) == 0 {
		maxLen = 1
	}
	for len(s) > 0 {
		n := 1 + rng.Intn(maxLen)
		n = min(n, len(s))
		out = append(out, s[:n])
		s = s[n:]
	}
	return out
}

// runFilter feeds chunks to f and returns what it wrote, chunk by chunk and
// flushed, made-up ids normalized.
func runFilter(f streamFilter, chunks []string) []string {
	n := idNormalizer{}
	var out []string
	for _, c := range chunks {
		out = append(out, n.norm(f.feed([]byte(c))))
	}
	return append(out, n.norm(f.flush(nil)))
}

// checkPinnerEquiv runs the stream through the new and the old pinner: with
// the same chunks the output of every feed must match, and with other chunks
// the whole output must.
func checkPinnerEquiv(t *testing.T, rng *rand.Rand, stream string) bool {
	t.Helper()
	return checkFilterEquiv(t, rng, stream,
		func() streamFilter { return newIDPinner() },
		func() streamFilter { return newRefIDPinner() })
}

func checkFilterEquiv(t *testing.T, rng *rand.Rand, stream string, newF, refF func() streamFilter) bool {
	t.Helper()
	chunks := splitAt(rng, stream)
	got, want := runFilter(newF(), chunks), runFilter(refF(), chunks)
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("stream %q\nchunks %q\nfeed %d:\n got %q\nwant %q", stream, chunks, i, got[i], want[i])
			return false
		}
	}
	other := splitAt(rng, stream)
	if g, w := strings.Join(runFilter(newF(), other), ""), strings.Join(want, ""); g != w {
		t.Errorf("stream %q\nchunks %q:\n got %q\nwant %q", stream, other, g, w)
		return false
	}
	return true
}

func sseData(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	return b.String()
}

var pinnerCases = []string{
	// the shapes of unit_test.go's TestIDPinner and TestIDPinnerSnapshot
	"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_A\",\"type\":\"message\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"msg_B\",\"delta\":\"hi\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_C\",\"type\":\"message\"}}\n\n" +
		"data: [DONE]\n\n",
	sseData(`{"type":"response.created","response":{"id":"resp_1","output":[]}}`,
		`{"type":"response.in_progress","response":{"id":"resp_2","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_B","delta":"hi"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_C","type":"message"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"cmp_A","type":"compaction"}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"cmp_B","type":"compaction","encrypted_content":"one"}}`,
		`{"type":"response.completed","response":{"id":"resp_3","output":[{"id":"msg_D","type":"message"},{"id":"cmp_C","type":"compaction","encrypted_content":"two"}]}}`),
	// escapes: in the type, in ids (an escaped id equal to the pinned one is not rewritten)
	sseData(`{"type":"response.output_item.\u0061dded","output_index":0,"item":{"id":"msg_\u0041","type":"message"}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_A","delta":"x"}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_\u0042","delta":"x"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_\"q\"","type":"message"}}`),
	// pinned ids that need escaping when written back
	sseData(`{"type":"response.output_item.added","output_index":0,"item":{"id":"m<&>\"\\\u00e9\u2028","type":"message"}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"other","delta":"x"}`,
		`{"type":"response.created","response":{"id":"r\u003c1"}}`,
		`{"type":"response.done","response":{"id":"r2"}}`),
	// empty ids, empty items, insertion into an empty object and before members
	sseData(`{"type":"response.created","response":{"id":"","output":[{},{ },{"type":"message"},1,"x",null]}}`,
		`{"type":"response.in_progress","response":{"id":"r1","output":[{"id":""}]}}`,
		`{"type":"response.in_progress","response":{"id":"r2"}}`,
		`{"type":"response.output_item.added","output_index":7,"item":{}}`,
		`{"type":"response.output_item.added","output_index":8,"item":{ "type" : "message" }}`,
		`{"type":"response.output_text.delta","output_index":7,"item_id":"x","delta":"x"}`,
		`{"type":"response.output_text.delta","output_index":8,"item_id":"x","delta":"x"}`),
	// output_index and item_id of the wrong kind; item not an object
	sseData(`{"type":"response.output_item.added","output_index":"0","item":{"id":"a"}}`,
		`{"type":"response.output_item.added","output_index":-1,"item":{"id":"a"}}`,
		`{"type":"response.output_item.added","output_index":1.5,"item":{"id":"a"}}`,
		`{"type":"response.output_item.added","output_index":12345678901234567890,"item":{"id":"a"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":"msg"}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"a"}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":5}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":null}`,
		`{"type":"response.output_text.delta","output_index":0}`,
		`{"type":"response.output_text.delta","output_index":3,"item_id":"b"}`,
		`{"type":7,"output_index":0,"item_id":"b"}`,
		`{"output_index":0,"item_id":"b"}`),
	// compaction: kept from done, applied in later done and snapshot; not from added
	sseData(`{"type":"response.output_item.added","output_index":0,"item":{"id":"c","type":"compaction","encrypted_content":"A"}}`,
		`{"type":"response.completed","response":{"id":"r","output":[{"id":"c","type":"compaction","encrypted_content":"B"}]}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"c2","type":"compaction","encrypted_content":"C"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"c3","type":"compaction","encrypted_content":"D"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","encrypted_content":"E"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","encrypted_content":5}}`,
		`{"type":"response.completed","response":{"id":"r9","output":[{"type":"compaction","encrypted_content":"F","id":"z"}]}}`),
	// lines the filter must not touch, and spacing variants
	"event: response.output_item.added\n: comment output_index\nid: 1\n" +
		"data:{\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"a\"}}\n" +
		"data:   {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"b\"}   \r\n" +
		"data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"b\"}\r\n\r\n" +
		"data: \"response\"\n" + "data: [DONE]\n" + "data:\n" + "data: response output_index\n" +
		"xdata: {\"output_index\":0,\"item_id\":\"b\"}\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"\\\"output_index\\\":0\"}\n",
	// malformed JSON
	sseData(`{"type":"response.output_item.added","output_index":0,"item":{"id":"a"}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"b"`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"b"}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"b",}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"b}`,
		`{"type":"response.created","response":{"id":"r","output":[{"id":"x"`,
		`{"type":"response.created","response":{"id":"r","output":[{"id":"x"},]}}`,
		`["output_index"]`, `{"response"`, `{`),
	// a stream ending in the middle of a line
	sseData(`{"type":"response.output_item.added","output_index":0,"item":{"id":"a"}}`) + `data: {"type":"response.output_text.delta","output_index":0,"item_id":"b"}`,
}

func TestIDPinnerEquivCases(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(2))
	for _, c := range pinnerCases {
		for k := 0; k < 50; k++ {
			if !checkPinnerEquiv(t, rng, c) {
				break
			}
		}
	}
}

// eventGen makes Responses events of every kind the pinner looks at, with
// ids from a small pool so they repeat, match and differ.
type eventGen struct{ rng *rand.Rand }

func (g eventGen) pick(xs ...string) string { return xs[g.rng.Intn(len(xs))] }

func (g eventGen) sp() string { return g.pick("", "", "", " ") }

func (g eventGen) str(prefix string) string {
	n := g.rng.Intn(3)
	switch g.rng.Intn(12) {
	case 0:
		return `""`
	case 1:
		return fmt.Sprintf(`"%s_\u003%d"`, prefix, n) // escaped digit: equals "<prefix>_<n>"
	case 2:
		return fmt.Sprintf(`"%s_\"%d"`, prefix, n)
	case 3:
		return fmt.Sprintf(`"%s_é%d"`, prefix, n)
	}
	return fmt.Sprintf(`"%s_%d"`, prefix, n)
}

func (g eventGen) idx() string {
	switch g.rng.Intn(16) {
	case 0:
		return g.pick(`"0"`, "-1", "1.5", "null", "12345678901234567890", "01")
	}
	return fmt.Sprint(g.rng.Intn(4))
}

// obj joins members in random order.
func (g eventGen) obj(members ...string) string {
	g.rng.Shuffle(len(members), func(i, j int) { members[i], members[j] = members[j], members[i] })
	var b strings.Builder
	b.WriteString("{" + g.sp())
	first := true
	for _, m := range members {
		if m == "" {
			continue
		}
		if !first {
			b.WriteString("," + g.sp())
		}
		first = false
		b.WriteString(m)
	}
	b.WriteString(g.sp() + "}")
	return b.String()
}

func (g eventGen) kv(k, v string) string { return `"` + k + `":` + g.sp() + v }

func (g eventGen) maybe(m string) string {
	if g.rng.Intn(3) == 0 {
		return ""
	}
	return m
}

func (g eventGen) item() string {
	switch g.rng.Intn(10) {
	case 0:
		return g.pick(`"x"`, "1", "null", "[]")
	case 1:
		return "{}"
	case 2, 3:
		return g.obj(g.maybe(g.kv("id", g.str("cmp"))), g.kv("type", `"compaction"`),
			g.maybe(g.kv("encrypted_content", g.pick(`"enc_A"`, `"enc_B"`, `"enc_C"`, `"enc_\u0041"`, "7"))))
	}
	id := g.kv("id", g.str("msg"))
	if g.rng.Intn(4) == 0 {
		id = g.kv("id", g.pick("1", "null", `{"x":1}`))
	}
	return g.obj(g.maybe(id), g.kv("type", g.pick(`"message"`, `"reasoning"`, `"function_call"`)),
		g.maybe(g.kv("content", `[{"type":"output_text","text":"output_index \"response\""}]`)))
}

func (g eventGen) event() string {
	typ := func(t string) string {
		if g.rng.Intn(20) == 0 {
			t = strings.Replace(t, "a", `\u0061`, 1)
		}
		return g.kv("type", `"`+t+`"`)
	}
	seq := g.maybe(g.kv("sequence_number", fmt.Sprint(g.rng.Intn(100))))
	switch g.rng.Intn(10) {
	case 0, 1:
		var items []string
		for k := g.rng.Intn(4); k > 0; k-- {
			items = append(items, g.item())
		}
		output := g.kv("output", "["+strings.Join(items, ","+g.sp())+"]")
		if g.rng.Intn(8) == 0 {
			output = g.kv("output", g.pick("null", "{}", `"x"`))
		}
		resp := g.obj(g.maybe(g.kv("id", g.str("resp"))), g.kv("status", `"in_progress"`), g.maybe(output))
		if g.rng.Intn(10) == 0 {
			resp = g.pick("null", `"resp_1"`, "[]")
		}
		return g.obj(typ(g.pick("response.created", "response.in_progress", "response.completed", "response.incomplete")), seq, g.kv("response", resp))
	case 2, 3, 4:
		item := g.kv("item", g.item())
		return g.obj(typ(g.pick("response.output_item.added", "response.output_item.done")), seq, g.maybe(g.kv("output_index", g.idx())), g.maybe(item))
	case 5:
		return g.pick(`{"type":"ping"}`, `{"type":"error","message":"response output_index"}`, `[DONE]`, `[1,2]`, `"response"`)
	}
	itemID := g.kv("item_id", g.str("msg"))
	if g.rng.Intn(10) == 0 {
		itemID = g.kv("item_id", g.pick("1", "null"))
	}
	return g.obj(typ(g.pick("response.output_text.delta", "response.function_call_arguments.delta", "response.reasoning_summary_text.delta", "response.content_part.added")),
		seq, g.maybe(itemID), g.kv("output_index", g.idx()), g.maybe(g.kv("content_index", "0")),
		g.kv("delta", g.pick(`"hi"`, `"\"output_index\":1"`, `"a\\nb"`, `""`)))
}

func (g eventGen) stream() string {
	var b strings.Builder
	for k := 1 + g.rng.Intn(12); k > 0; k-- {
		js := g.event()
		if g.rng.Intn(12) == 0 { // malformed: cut short
			js = js[:g.rng.Intn(len(js)+1)]
		}
		if g.rng.Intn(3) == 0 {
			b.WriteString("event: x\n")
		}
		if g.rng.Intn(15) == 0 {
			b.WriteString(": keepalive output_index\n")
		}
		b.WriteString(g.pick("data: ", "data: ", "data:", "data:  ") + js + g.pick("", "", " ") + g.pick("\n\n", "\n\n", "\r\n\r\n", "\n"))
	}
	if g.rng.Intn(5) == 0 { // ends inside a line
		ev := "data: " + g.event()
		b.WriteString(ev[:g.rng.Intn(len(ev)+1)])
	}
	return b.String()
}

func TestIDPinnerEquivRandom(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(3))
	g := eventGen{rng}
	n := rounds(20000)
	for i := 0; i < n; i++ {
		if !checkPinnerEquiv(t, rng, g.stream()) {
			return
		}
	}
}

// A delta whose item_id is rewritten to the pinned id, as Copilot sends them
// on every chunk, costs no allocation once the pinner's buffers have grown.
func TestIDPinnerDeltaNoAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under -race")
	}
	p := newIDPinner()
	p.feed([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n"))
	delta := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_2\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hello, world\"}\n\n")
	want := strings.Replace(string(delta), "msg_2", "msg_1", 1)
	for i := 0; i < 3; i++ {
		if got := string(p.feed(delta)); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	if n := testing.AllocsPerRun(1000, func() { p.feed(delta) }); n != 0 {
		t.Errorf("rewritten delta: %v allocs per line, want 0", n)
	}
	// a delta split over two chunks
	half := len(delta) / 2
	if n := testing.AllocsPerRun(1000, func() {
		p.feed(delta[:half])
		p.feed(delta[half:])
	}); n != 0 {
		t.Errorf("rewritten delta in two chunks: %v allocs per line, want 0", n)
	}
	// a response event with another id
	ev := []byte("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_2\",\"output\":[]}}\n\n")
	p.feed(ev)
	if n := testing.AllocsPerRun(1000, func() { p.feed(ev) }); n != 0 {
		t.Errorf("rewritten response id: %v allocs per line, want 0", n)
	}
}
