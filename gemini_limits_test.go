package main

// The limits of DESIGN.md 13.18: the counts readGemini makes before
// translating, the translator's memory and work at and past them, and the
// changes that keep its loops linear.

import (
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// allocOf is the bytes f allocates, the least of runs runs (buffer pools
// may need a few), with the collector off: then nothing is freed while f
// runs, so this also bounds the heap f holds at its peak.
func allocOf(runs int, f func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	best := ^uint64(0)
	for range runs {
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		f()
		runtime.ReadMemStats(&b)
		best = min(best, b.TotalAlloc-a.TotalAlloc)
	}
	runtime.GC()
	return best
}

func joinN(item string, n int) string {
	return strings.TrimSuffix(strings.Repeat(item+",", n), ",")
}

// translatorCount is what the translator reads from the contents array at
// sp: the loop of contents (readContent, and readContentSkipping where the
// descent meets an odd token), every part contentParts yields and every
// element of the parts of the functionResponse user reads.
func translatorCount(b []byte, sp span) convCount {
	var c convCount
	t := &gtr{b: b}
	arr := b[:sp.end]
	i := sp.start + 1
	for {
		i = skipWS(arr, i)
		if i < len(arr) && arr[i] == ',' {
			i = skipWS(arr, i+1)
		}
		if i >= len(arr) || arr[i] == ']' {
			break
		}
		var cm [2]span
		d := descent{b: arr}
		end, ok := t.readContent(&d, i, &cm)
		if d.odd {
			if end, ok = skipValue(arr, i); ok {
				t.readContentSkipping(span{i, end}, &cm)
			}
		}
		if !ok {
			break
		}
		c.contents++
		t.cur = curContent{arr: arr, parts: cm[1], skipping: d.odd}
		for _, r := range t.contentParts {
			c.parts++
			forEachElem(b, pick(&r.m, &r.fr, kPartFR).m[2], func(span) bool {
				c.parts++
				return true
			})
		}
		i = end
	}
	return c
}

// limitsRandContents builds a contents array, mostly of the shapes the
// translator reads, with random fragments (odd tokens, missing commas,
// stray colons and brackets) in places.
func limitsRandContents(r *rand.Rand) []byte {
	var b strings.Builder
	frag := func() {
		if r.Intn(6) == 0 {
			b.WriteString(walkFrags[r.Intn(len(walkFrags))])
		}
	}
	sep := func(i int) {
		if i > 0 {
			switch r.Intn(12) {
			case 0: // none
			case 1:
				b.WriteString(" ")
			default:
				b.WriteString(",")
			}
		}
		frag()
	}
	var part func(depth int)
	part = func(depth int) {
		switch r.Intn(9) {
		case 0:
			b.WriteString("{}")
		case 1:
			b.WriteString("0")
		case 2:
			b.WriteString(`"s"`)
		case 3:
			b.WriteString(`{"text":"x"}`)
		case 4, 5:
			key := []string{"functionResponse", "function_response", "functionCall", "parts"}[r.Intn(4)]
			b.WriteString(`{"` + key + `":{"name":"a",`)
			frag()
			b.WriteString(`"parts":[`)
			for i, n := 0, r.Intn(5); i < n; i++ {
				sep(i)
				if depth < 3 {
					part(depth + 1)
				} else {
					b.WriteString("1")
				}
			}
			b.WriteString("]}}")
		case 6:
			b.WriteString(`[1,{"parts":[2]}]`)
		case 7:
			b.WriteString(`{"inlineData":{"data":"QQ=="},"text":"y"}`)
		default:
			b.WriteString(walkFrags[r.Intn(len(walkFrags))])
		}
	}
	b.WriteString("[")
	for i, n := 0, r.Intn(6); i < n; i++ {
		sep(i)
		switch r.Intn(6) {
		case 0:
			b.WriteString(walkFrags[r.Intn(len(walkFrags))])
		case 1:
			b.WriteString(`{"role":"model"}`)
		default:
			b.WriteString(`{"role":"user",`)
			frag()
			for k, nk := 0, 1+r.Intn(2); k < nk; k++ { // a second "parts" replaces the first
				if k > 0 {
					b.WriteString(",")
				}
				b.WriteString(`"parts":[`)
				for j, np := 0, r.Intn(8); j < np; j++ {
					sep(j)
					part(0)
				}
				b.WriteString("]")
				frag()
			}
			b.WriteString("}")
		}
	}
	frag()
	b.WriteString("]")
	return []byte(b.String())
}

// checkSkipContents: skipContents gives skipValue's end and ok, and,
// unless it found an odd token, counts at least what the translator reads;
// so does convCountWalk, always.
func checkSkipContents(t *testing.T, b []byte) {
	t.Helper()
	end, ok, c := skipContents(b, 0)
	wend, wok := skipValue(b, 0)
	if end != wend || ok != wok {
		t.Fatalf("skipContents(%q) = %d, %t; skipValue gives %d, %t", b, end, ok, wend, wok)
	}
	if !ok || b[0] != '[' {
		return
	}
	tc := translatorCount(b, span{0, end})
	if !c.odd && (c.contents < tc.contents || c.parts < tc.parts) {
		t.Fatalf("skipContents(%q) counts %+v; the translator reads %+v", b, c, tc)
	}
	if wc := convCountWalk(b, span{0, end}, 1<<30); wc.contents < tc.contents || wc.parts < tc.parts {
		t.Fatalf("convCountWalk(%q) counts %+v; the translator reads %+v", b, wc, tc)
	}
}

func TestSkipContentsCountsWhatTranslatorReads(t *testing.T) {
	n := 30000
	if testing.Short() || raceEnabled {
		n = 3000
	}
	r := rand.New(rand.NewSource(1))
	odd := 0
	for range n {
		b := limitsRandContents(r)
		checkSkipContents(t, b)
		if _, ok, c := skipContents(b, 0); ok && c.odd {
			odd++
		}
		checkSkipContents(t, walkRandDoc(r))
	}
	if odd == 0 || odd == n {
		t.Fatalf("%d of %d documents had an odd token: the generator no longer covers both paths", odd, n)
	}
	// the golden requests and their mutants
	for _, c := range gemGoldenCases(t) {
		var m [gkN]member
		if _, ok := scanGeminiTop(c.body, &m); ok && isArray(c.body, m[gkContents].value) {
			sp := m[gkContents].value
			checkSkipContents(t, c.body[:sp.end][sp.start:])
		}
	}
}

func FuzzSkipContents(f *testing.F) {
	for _, s := range []string{`[]`, `[{}]`, `[{"parts":[{},0,"s"]}]`, `[{"parts":[{"functionResponse":{"parts":[1,2]}}]}]`,
		`[{"parts":[1"x",2]}]`, `[{"parts":[t{]}]`, `[{"parts":[1:2,3]}]`, `[{"a":1 "parts":[1]}]`, `[{"parts":[{}{}]}]`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) == 0 || s[0] != '[' {
			return
		}
		checkSkipContents(t, []byte(s))
	})
}

// scanGeminiTop is scanTop with the Gemini keys, on any input.
func TestScanGeminiTopMatchesScanTop(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	keys := append(gemTopKeys[:], "model", "x")
	for range 20000 {
		var b strings.Builder
		b.WriteString("{")
		for i, n := 0, r.Intn(5); i < n; i++ {
			if i > 0 && r.Intn(10) > 0 {
				b.WriteString(",")
			}
			b.WriteString(strconv.Quote(keys[r.Intn(len(keys))]) + ":")
			switch r.Intn(4) {
			case 0:
				b.Write(limitsRandContents(r))
			case 1:
				b.Write(walkRandDoc(r))
			case 2:
				b.WriteString(walkFrags[r.Intn(len(walkFrags))])
			default:
				b.WriteString(`{"a":[1,2]}`)
			}
		}
		if r.Intn(10) > 0 {
			b.WriteString("}")
		}
		in := []byte(b.String())
		var got [gkN]member
		var want [gkN]member
		cc, ok := scanGeminiTop(in, &got)
		if wok := scanTop(in, want[:], gemTopKeys[:]...); ok != wok || got != want {
			t.Fatalf("scanGeminiTop(%q) = %v %v; scanTop gives %v %v", in, got, ok, want, wok)
		}
		if sp := got[gkContents].value; ok && isArray(in, sp) {
			if _, _, c := skipContents(in, sp.start); c != cc {
				t.Fatalf("scanGeminiTop(%q) counted %+v; skipContents on its contents %+v", in, cc, c)
			}
		}
	}
}

// Every content goes through contentParts, a part at a time: the golden
// records must not change.
func TestGeminiGoldenStreamed(t *testing.T) {
	sets := gemGoldenOptSets()
	cases := gemGoldenCases(t)
	var want []string
	for _, c := range cases {
		for _, set := range sets {
			want = append(want, gemGoldenRun(c, set)+"\n"+gemGoldenRun(c, set))
		}
	}
	defer func(k int) { partsKept = k }(partsKept)
	for _, k := range []int{0, 1, 3} {
		partsKept = k
		i := 0
		for _, c := range cases {
			for _, set := range sets {
				w := want[i]
				i++
				a, b, _ := strings.Cut(w, "\n")
				if a != b {
					continue // nondeterministic (see TestGeminiGolden)
				}
				if got := gemGoldenRun(c, set); got != a {
					t.Fatalf("partsKept=%d: %s/%s:\n  want %s\n  got  %s", k, c.name, set.name, a, got)
				}
			}
		}
	}
	partsKept = 0
	if recs := gemLargeRecords(); !strings.HasPrefix(recs, "large session") || shaHex(recs) != gemLargeRecordsSHA {
		t.Fatal("partsKept=0: the large requests translate differently")
	}
}

// The contents, parts and schema values readGemini counts, at and one past
// each limit, in each place they are counted.
func TestGeminiLimits(t *testing.T) {
	P, V := gemMaxParts, gemMaxSchemaValues
	user := func(parts string) string { return `{"contents":[{"role":"user","parts":[` + parts + `]}]}` }
	x := `,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`
	cases := []struct {
		name string
		body func(n int) string // n: the count
		max  int
	}{
		{"parts {}", func(n int) string { return user(joinN("{}", n-1)) }, P},
		{"parts 0", func(n int) string { return user(joinN("0", n-1)) }, P},
		{"parts, two parts members", func(n int) string {
			return `{"contents":[{"role":"user","parts":[` + joinN("0", n/2) + `],"parts":[` + joinN("0", n-1-n/2) + `]}]}`
		}, P},
		{"contents", func(n int) string { return `{"contents":[` + joinN(`{"role":"model"}`, n) + `]}` }, P},
		{"functionResponse parts", func(n int) string {
			return user(`{"function_response":{"name":"f","parts":[` + joinN(`{"text":"r"}`, n-2) + `]}}`)
		}, P},
		{"systemInstruction parts", func(n int) string {
			return `{"system_instruction":{"parts":[` + joinN(`{"text":"s"}`, n-3) + `]},"contents":[{"parts":[{"text":"x"}]}]}`
		}, P},
		{"odd token (counted by the walk)", func(n int) string { return user(`1"x",` + joinN("{}", n-2)) }, P},
		{"tool default", func(n int) string {
			return `{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"default":[` + joinN("0", n-7) + `]}}]}]` + x
		}, V},
		{"responseSchema enum", func(n int) string {
			return `{"generationConfig":{"responseSchema":{"enum":[` + joinN(`"e"`, n-3) + `]}}` + x
		}, V},
		{"declarations", func(n int) string { return `{"tools":[{"functionDeclarations":[` + joinN("{}", n-2) + `]}]` + x }, V},
		{"tools", func(n int) string { return `{"tools":[` + joinN("{}", n) + `]` + x }, V},
		{"generationConfig members", func(n int) string {
			var b strings.Builder
			for i := range n {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"k` + strconv.Itoa(i) + `":0`)
			}
			return `{"generation_config":{` + b.String() + `}` + x
		}, V},
		{"allowedFunctionNames", func(n int) string {
			return `{"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":[` + joinN(`"f"`, n-2) + `]}}` + x
		}, V},
	}
	for _, c := range cases {
		if _, gerr := readGemini([]byte(c.body(c.max))); gerr != nil {
			t.Errorf("%s: %d is within the limit, got %v", c.name, c.max, gerr)
		}
		_, gerr := readGemini([]byte(c.body(c.max + 1)))
		if gerr == nil || gerr.status != 400 || !strings.Contains(gerr.msg, "at most "+strconv.Itoa(c.max)+" ") {
			t.Errorf("%s: %d is past the limit, got %v", c.name, c.max+1, gerr)
		}
	}
}

// An over-limit request is answered 400 INVALID_ARGUMENT before any work on
// its body: nothing goes upstream and serving it allocates a small, fixed
// amount (translating this body allocated 962 MB before the limits).
func TestGeminiOverLimitServed(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := `{"contents":[{"role":"user","parts":[` + joinN("{}", 1<<18) + `]}]}`
	serve := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-x:generateContent", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+h.tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.s.ServeHTTP(rec, req)
		return rec
	}
	rec := serve()
	var e struct {
		Error struct {
			Code    int
			Message string
			Status  string
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || rec.Code != 400 || e.Error.Status != "INVALID_ARGUMENT" ||
		!strings.Contains(e.Error.Message, "at most "+strconv.Itoa(gemMaxParts)) {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if n := len(h.f.requests("/chat/completions")); n != 0 {
		t.Fatalf("%d requests went upstream", n)
	}
	if raceEnabled {
		return // sync.Pool drops buffers at random
	}
	serve()
	got := allocOf(3, func() { serve() })
	t.Logf("%d-byte request over the limit: %d bytes allocated", len(body), got)
	if got > 64<<10 {
		t.Fatalf("serving a %d-byte request over the limit allocated %d bytes", len(body), got)
	}
}

// What translating allocates at the limits, per contents element or part
// and per schema value; with the collector off that is also the most the
// translator holds. Past the limits nothing is translated.
func TestGeminiTranslateAllocAtLimits(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	P, V := gemMaxParts, gemMaxSchemaValues
	opts := gemOpts{upModel: "gemini-x", clientModel: "g", stripParts: true}
	cases := []struct {
		name    string
		body    string
		units   int
		perUnit uint64 // bytes
	}{
		// a part kept costs a 688-byte record, grown by appending
		{"parts {}", `{"contents":[{"role":"user","parts":[` + joinN("{}", P-1) + `]}]}`, P, 16},
		{"parts text", `{"contents":[{"role":"user","parts":[` + joinN(`{"text":"x"}`, P-1) + `]}]}`, P, 800},
		{"contents", `{"contents":[` + joinN(`{"role":"user","parts":[{"text":"x"}]}`, P/2) + `]}`, P, 800},
		{"tool default", `{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"object","properties":{"a":{"type":"array","default":[` + joinN("0", V-20) + `]}}}}]}],"contents":[{"parts":[{"text":"x"}]}]}`, V, 256},
		{"responseSchema enum", `{"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"string","enum":[` + joinN(`"a"`, V-20) + `]}},"contents":[{"parts":[{"text":"x"}]}]}`, V, 320},
	}
	for _, c := range cases {
		in := []byte(c.body)
		dst := make([]byte, 0, len(in)+len(in)/8+4096) // as handleGemini
		var gerr *gemError
		got := allocOf(1, func() { _, _, gerr = translateGemini(in, dst[:0], opts) })
		if gerr != nil {
			t.Fatalf("%s: %v", c.name, gerr)
		}
		t.Logf("%-20s %6d units: %9d bytes, %4d per unit", c.name, c.units, got, got/uint64(c.units))
		if got > uint64(c.units)*c.perUnit {
			t.Errorf("%s: translating %d units allocated %d bytes, %d per unit; at most %d", c.name, c.units, got, got/uint64(c.units), c.perUnit)
		}
	}
	// four times as many: refused after counting, nothing built
	for _, c := range []struct{ name, body string }{
		{"parts {}", `{"contents":[{"role":"user","parts":[` + joinN("{}", 4*P) + `]}]}`},
		{"tool default", `{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"default":[` + joinN("0", 4*V) + `]}}]}],"contents":[]}`},
		{"responseSchema enum", `{"generationConfig":{"responseSchema":{"enum":[` + joinN("0", 4*V) + `]}},"contents":[]}`},
	} {
		in := []byte(c.body)
		var gerr *gemError
		got := allocOf(1, func() { _, _, gerr = translateGemini(in, nil, opts) })
		if gerr == nil || got > 4<<10 {
			t.Errorf("%s past the limit: %v, allocated %d bytes", c.name, gerr, got)
		}
	}
}

// The propertyOrdering and prefixItems rules do work linear in the
// properties and items: the units of schemaWork they take (one per name and
// property placed, one per node written) stay within a few per node.
func TestSchemaRuleLoopsLinear(t *testing.T) {
	const n = 40000
	var props, order, items strings.Builder
	for i := range n {
		if i > 0 {
			props.WriteByte(',')
			order.WriteByte(',')
			items.WriteByte(',')
		}
		props.WriteString(`"p` + strconv.Itoa(i) + `":{}`)
		order.WriteString(`"p` + strconv.Itoa(n-1-i) + `"`)
		items.WriteString(`{"const":` + strconv.Itoa(i%(n/2)) + `}`) // each one twice
	}
	clean := func(s string, gemini bool) (string, int) {
		nd, ok := parseONode([]byte(s), span{0, len(s)}, 0)
		if !ok {
			t.Fatal("parse")
		}
		w := schemaWork{left: 1 << 40}
		cleanSchemaIn(nd, gemini, &w)
		return string(nd.bytes()), 1<<40 - w.left
	}
	out, used := clean(`{"type":"object","properties":{`+props.String()+`},"propertyOrdering":[`+order.String()+`]}`, false)
	t.Logf("propertyOrdering, %d properties: %d units", n, used)
	if used > 8*n {
		t.Errorf("propertyOrdering over %d properties took %d units of work", n, used)
	}
	if want := `"p` + strconv.Itoa(n-1) + `":{},"p` + strconv.Itoa(n-2) + `":{}`; !strings.Contains(out, `"properties":{`+want) {
		t.Errorf("propertyOrdering: the properties are not in the listed order: %.80s", out)
	}
	out, used = clean(`{"type":"array","prefixItems":[`+items.String()+`]}`, true)
	t.Logf("prefixItems, %d items: %d units", n, used)
	if used > 8*n {
		t.Errorf("prefixItems of %d items took %d units of work", n, used)
	}
	if want := `"items":{"anyOf":[{"const":0},{"const":1},`; !strings.HasPrefix(out, `{"type":"array",`+want) ||
		strings.Count(out, `"const"`) != n/2 {
		t.Errorf("prefixItems: not the distinct items in order: %.80s", out)
	}
}

// A schema that a rule turns into a graph (items_beside_any_of puts the same
// items in each branch) doubles per level when walked and written: cleaning
// stops at gemSchemaWork units with a 400, its cost bounded.
func TestSchemaWorkBounded(t *testing.T) {
	nest := func(d int) string {
		s := `{"type":"string"}`
		for range d {
			s = `{"items":` + s + `,"anyOf":[{},{}]}`
		}
		return `{"type":"object","properties":{"a":` + s + `}}`
	}
	// within the budget: as cleaning without one
	s := nest(10)
	a, _ := parseONode([]byte(s), span{0, len(s)}, 0)
	b, _ := parseONode([]byte(s), span{0, len(s)}, 0)
	cleanSchema(a, true)
	w := schemaWork{left: gemSchemaWork}
	cleanSchemaIn(b, true, &w)
	if got, want := b.bytesIn(&w), a.bytes(); w.spent() || string(got) != string(want) {
		t.Fatalf("depth 10: cleaned with a budget %.100s, without %.100s", got, want)
	}
	// 2^18 copies of the leaf when walked
	in := []byte(`{"tools":[{"functionDeclarations":[{"name":"f","parameters":` + nest(18) + `}]}],"contents":[{"parts":[{"text":"x"}]}]}`)
	opts := gemOpts{upModel: "gemini-x", clientModel: "g"}
	var gerr *gemError
	run := func() { _, _, gerr = translateGemini(in, nil, opts) }
	var got uint64
	if raceEnabled {
		run()
	} else {
		got = allocOf(1, run)
	}
	if gerr != errSchemaWork {
		t.Fatalf("depth 18: got %v, want %v", gerr, errSchemaWork)
	}
	t.Logf("depth 18: %d bytes allocated", got)
	if got > 64<<20 {
		t.Fatalf("depth 18: allocated %d bytes", got)
	}
}

// pair and fillPending on pendQueue do what they did on the scanned slice.
func TestPendQueueMatchesScan(t *testing.T) {
	// the code pendQueue replaced
	refPair := func(q *[]pendCall, id, name string) (pendCall, bool) {
		idx := -1
		if id != "" {
			id = normCallID(id)
			for i, p := range *q {
				if p.id == id {
					idx = i
					break
				}
			}
			if idx < 0 {
				for i, p := range *q {
					if p.name == name && !p.clientID {
						idx = i
						break
					}
				}
			}
		} else {
			for i, p := range *q {
				if p.name == name {
					idx = i
					break
				}
			}
		}
		if idx < 0 && len(*q) > 0 {
			idx = 0
		}
		if idx < 0 {
			return pendCall{}, false
		}
		p := (*q)[idx]
		*q = append((*q)[:idx], (*q)[idx+1:]...)
		return p, true
	}
	r := rand.New(rand.NewSource(3))
	indexed := 0
	for round := range 3000 {
		tr := &gtr{}
		var ref []pendCall
		seq := 0
		ids := 1 + r.Intn(40)
		names := 1 + r.Intn(5)
		adds := 40 + r.Intn(40) // percent of the operations
		for op := range 200 {
			if tr.pending.lists[0] != nil {
				indexed++
			}
			switch k := r.Intn(100); {
			case k < adds:
				seq++
				p := pendCall{id: "c" + strconv.Itoa(r.Intn(ids)), name: "f" + strconv.Itoa(r.Intn(names)), clientID: r.Intn(2) == 0, seq: seq}
				tr.pending.add(p)
				ref = append(ref, p)
			case k == 99:
				tr.msgs = tr.msgs[:0]
				tr.fillPending()
				var got, want []int
				for _, m := range tr.msgs {
					got = append(got, m.seq)
				}
				for _, p := range ref {
					want = append(want, p.seq)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("round %d op %d: fillPending answered %v, want %v", round, op, got, want)
				}
				ref = ref[:0]
			default:
				id := ""
				if r.Intn(3) > 0 {
					id = "c" + strconv.Itoa(r.Intn(ids+3))
				}
				name := "f" + strconv.Itoa(r.Intn(names+1))
				want, wok := refPair(&ref, id, name)
				got, gok := tr.pair(id, name)
				got.done, got.next = false, [3]int32{}
				if got != want || gok != wok || tr.pending.left != len(ref) {
					t.Fatalf("round %d op %d: pair(%q, %q) = %+v %v, want %+v %v", round, op, id, name, got, gok, want, wok)
				}
			}
		}
	}
	if indexed < 3000*200/4 {
		t.Fatalf("the calls were indexed in %d of %d operations: the test no longer covers the index", indexed, 3000*200)
	}
}

// Pairing n calls with n results in the reverse order, by name or by id,
// looks at a few calls per result (the scan it replaced looked at n/2 on
// average).
func TestPairLinear(t *testing.T) {
	const n = 20000
	var calls, byName, byID strings.Builder
	for i := range n {
		if i > 0 {
			calls.WriteByte(',')
			byName.WriteByte(',')
			byID.WriteByte(',')
		}
		calls.WriteString(`{"functionCall":{"name":"f` + strconv.Itoa(i) + `","id":"c` + strconv.Itoa(i) + `"}}`)
		byName.WriteString(`{"functionResponse":{"name":"f` + strconv.Itoa(n-1-i) + `"}}`)
		byID.WriteString(`{"functionResponse":{"name":"f","id":"c` + strconv.Itoa(n-1-i) + `"}}`)
	}
	for _, resp := range []string{byName.String(), byID.String()} {
		in := []byte(`{"contents":[{"role":"model","parts":[` + calls.String() + `]},{"role":"user","parts":[` + resp + `]}]}`)
		g, gerr := readGemini(in)
		if gerr != nil {
			t.Fatal(gerr)
		}
		tr := &gtr{b: in, o: gemOpts{upModel: "gemini-x"}, names: newNameMap(), nameCount: map[string]int{}}
		tr.contents(g.m[gkContents].value)
		if tr.err != nil || tr.pending.left != 0 {
			t.Fatalf("%v, %d calls left", tr.err, tr.pending.left)
		}
		t.Logf("%d results: %d calls looked at", n, tr.pending.seen)
		if tr.pending.seen > 4*n {
			t.Errorf("pairing %d results looked at %d calls", n, tr.pending.seen)
		}
	}
}

// nameMap gives the names the scan from _2 gave.
func TestNameMapMatchesScan(t *testing.T) {
	refGet := func(up, taken map[string]string, orig string) string {
		if u, ok := up[orig]; ok {
			return u
		}
		base := sanitizeToolName(orig)
		u := base
		for n := 2; ; n++ {
			if o, ok := taken[u]; !ok || o == orig {
				break
			}
			suf := "_" + strconv.Itoa(n)
			u = base
			if len(u)+len(suf) > 64 {
				u = u[:64-len(suf)]
			}
			u += suf
		}
		up[orig], taken[u] = u, orig
		return u
	}
	r := rand.New(rand.NewSource(4))
	long := strings.Repeat("y", 60)
	parts := []string{"a", "a.", "a_", "_2", "_3", "2", ".", "-", long, "b", "_1", "_10", "x"}
	for range 2000 {
		m := newNameMap()
		up, taken := map[string]string{}, map[string]string{}
		for range 60 {
			var b strings.Builder
			for k, nk := 0, 1+r.Intn(4); k < nk; k++ {
				b.WriteString(parts[r.Intn(len(parts))])
			}
			orig := b.String()
			if got, want := m.get(orig), refGet(up, taken, orig); got != want {
				t.Fatalf("get(%q) = %q, want %q", orig, got, want)
			}
		}
	}
}

// n names that are the same once cut to 64 characters: before, each one
// tried every suffix from _2 on, building a string per try.
func TestNameMapLinear(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	const n = 4000
	long := strings.Repeat("x", 64)
	names := make([]string, n)
	for i := range names {
		names[i] = long + strconv.Itoa(i)
	}
	got := allocOf(1, func() {
		m := newNameMap()
		for _, s := range names {
			m.get(s)
		}
	})
	t.Logf("%d colliding names: %d bytes allocated", n, got)
	if got > 8<<20 {
		t.Fatalf("naming %d colliding tools allocated %d bytes", n, got)
	}
}
