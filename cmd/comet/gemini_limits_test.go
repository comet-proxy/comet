package main

// The limits of DESIGN.md 11.13: the counts readGemini makes before
// translating, the translator's memory and work at and past them, and the
// changes that keep its loops linear.

import (
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"regexp"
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

// translatorWeight weighs what the translator reads from the contents
// array at sp: the loop of contents (readContent, and readContentSkipping
// where the descent meets an odd token), each content's role as model() and
// user() see it (a model content right after one joins its message), every
// part contentParts yields, and in a user turn every element of the parts
// of the functionResponse user reads (with fields, as user reads them).
// merged counts the contents that continued a model turn.
func translatorWeight(b []byte, sp span) (w, merged int) {
	t := &gtr{b: b, keep: partsKept}
	arr := b[:sp.end]
	lastModel := false
	heavy := func(m *[kPartN]span) bool {
		for _, k := range [...]int{kPartFR, kPartFR2, kPartInline, kPartInline2, kPartFile, kPartFile2, kPartCall, kPartCall2} {
			if m[k].ok() {
				return true
			}
		}
		return false
	}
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
		model := strValue(arr, cm[0]) == "model"
		cw, pw := convContent, convPart
		if model {
			pw = convModelPart
			if lastModel {
				cw = convMerged
				merged++
			}
		}
		w += cw
		lastModel = model
		t.cur = curContent{arr: arr, parts: cm[1], skipping: d.odd}
		for _, r := range t.contentParts {
			if heavy(&r.m) {
				w += convHeavy
			} else {
				w += pw
			}
			if model {
				continue
			}
			forEachElem(b, pick(&r.m, &r.fr, kPartFR).m[2], func(q span) bool {
				var qm [kPartN]span
				fields(b, q, qm[:], partKeys[:]...)
				if heavy(&qm) {
					w += convHeavy
				} else {
					w += pw
				}
				return true
			})
		}
		i = end
	}
	return w, merged
}

// limitsRandContents builds a contents array, mostly of the shapes the
// translator reads, with random fragments (odd tokens, missing commas,
// stray colons and brackets) in places, and runs of model turns, roles
// spelt otherwise and content objects that are not strict JSON.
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
		switch r.Intn(11) {
		case 0:
			b.WriteString("{}")
		case 1:
			b.WriteString("0")
		case 2:
			b.WriteString(`"s"`)
		case 3, 4:
			b.WriteString(`{"text":"x"}`)
		case 5, 6:
			key := []string{"functionResponse", "function_response", "functionCall", "parts", "function_call", "text"}[r.Intn(6)]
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
		case 7:
			b.WriteString(`[1,{"parts":[2]}]`)
		case 8:
			b.WriteString([]string{`{"inlineData":{"data":"QQ=="},"text":"y"}`, `{"file_data":{}}`, `{"text":"t","fileData":1,"text":"u"}`}[r.Intn(3)])
		default:
			b.WriteString(walkFrags[r.Intn(len(walkFrags))])
		}
	}
	roles := []string{`"model"`, `"model"`, `"user"`, `"mod\u0065l"`, `1`, `{"a":"model"}`, `"model" `}
	b.WriteString("[")
	for i, n := 0, r.Intn(8); i < n; i++ {
		sep(i)
		switch r.Intn(8) {
		case 0:
			b.WriteString(walkFrags[r.Intn(len(walkFrags))])
		case 1:
			b.WriteString(`{"role":"model"}`)
		default:
			b.WriteString(`{`)
			members := []func(){
				func() { b.WriteString(`"role":` + roles[r.Intn(len(roles))]) },
				func() {
					b.WriteString(`"parts":[`)
					for j, np := 0, r.Intn(8); j < np; j++ {
						sep(j)
						part(0)
					}
					b.WriteString("]")
				},
			}
			if r.Intn(3) == 0 {
				members[0], members[1] = members[1], members[0]
			}
			for k, nk := 0, 1+r.Intn(3); k < nk; k++ { // a second "parts" or "role" replaces the first
				if k > 0 {
					// mostly a comma; else a member that is not strict JSON
					b.WriteString([]string{",", ",", ",", ",", ",", " ", ",,", ":"}[r.Intn(8)])
				}
				members[k%2]()
				frag()
			}
			b.WriteString([]string{"}", "}", "}", "}", ",}", "]"}[r.Intn(6)])
		}
	}
	frag()
	b.WriteString("]")
	return []byte(b.String())
}

// checkSkipContents: skipContents gives skipValue's end and ok, and,
// unless it found an odd token, weighs at least what the translator reads;
// so does convCountWalk, always. Both weigh at most 5 a byte (readGemini
// does not weigh bodies too small to reach the limit at that rate).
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
	tw, _ := translatorWeight(b, span{0, end})
	if !c.odd && c.weight < tw {
		t.Fatalf("skipContents(%q) weighs %d; what the translator reads, %d", b, c.weight, tw)
	}
	wc := convCountWalk(b, span{0, end}, 1<<30)
	if wc.weight < tw {
		t.Fatalf("convCountWalk(%q) weighs %d; what the translator reads, %d", b, wc.weight, tw)
	}
	if c.weight > 5*end || wc.weight > 5*end {
		t.Fatalf("%q, %d bytes: skipContents weighs %d, convCountWalk %d, more than 5 a byte", b, end, c.weight, wc.weight)
	}
}

func TestSkipContentsCountsWhatTranslatorReads(t *testing.T) {
	t.Parallel()
	n := rounds(30000)
	r := rand.New(rand.NewSource(1))
	odd, merged, bad := 0, 0, 0
	notStrict := regexp.MustCompile(`"model"( "|,,|:|,})`)
	for range n {
		b := limitsRandContents(r)
		checkSkipContents(t, b)
		if end, ok, c := skipContents(b, 0); ok && c.odd {
			odd++
		} else if ok {
			// how often a model turn continues, and a model content is not strict JSON
			if _, m := translatorWeight(b, span{0, end}); m > 0 {
				merged++
			}
			if notStrict.Match(b) {
				bad++
			}
		}
		checkSkipContents(t, walkRandDoc(r))
	}
	if odd == 0 || odd == n || merged < n/100 || bad < n/200 {
		t.Fatalf("of %d documents %d had an odd token, %d a continued model turn, %d a model content not strict JSON: "+
			"the generator no longer covers them", n, odd, merged, bad)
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
		`[{"parts":[1"x",2]}]`, `[{"parts":[t{]}]`, `[{"parts":[1:2,3]}]`, `[{"a":1 "parts":[1]}]`, `[{"parts":[{}{}]}]`,
		`[{"role":"model","parts":[0]},{"role":"model","parts":[0]}]`, `[{"role":"model","parts":[0],}]`,
		`[{"role":"model"},{"role":"model" "parts":[0,0]},{"role":"model","parts":[0]}]`} {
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
	t.Parallel()
	r := rand.New(rand.NewSource(2))
	keys := append(gemTopKeys[:], "model", "x")
	for range rounds(20000) {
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
				t.Fatalf("scanGeminiTop(%q) weighed %+v; skipContents on its contents %+v", in, cc, c)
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
	keeps := []int{-1, 1, 3} // -1: none kept
	if raceEnabled {
		keeps = keeps[:1]
	}
	for _, k := range keeps {
		i := 0
		for _, c := range cases {
			for _, set := range keepParts(sets, k) {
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
	if recs := gemLargeRecords(keepParts(sets, -1)); !strings.HasPrefix(recs, "large session") || shaHex(recs) != gemLargeRecordsSHA {
		t.Fatal("no part kept: the large requests translate differently")
	}
}

// keepParts is sets with gemOpts.partsKept k.
func keepParts(sets []gemOptSet, k int) []gemOptSet {
	out := make([]gemOptSet, len(sets))
	for i, set := range sets {
		out[i] = gemOptSet{set.name, func(b []byte) gemOpts {
			o := set.opts(b)
			o.partsKept = k
			return o
		}}
	}
	return out
}

// The weight of contents and systemInstruction, in each place and for each
// kind readGemini weighs, and the schema values it counts: at and one past
// each limit (not under the race detector: the bodies run to megabytes),
// and the weights exactly.
func TestGeminiLimits(t *testing.T) {
	t.Parallel()
	contents := func(cs string) string { return `{"contents":[` + cs + `]}` }
	user := func(parts string) string { return contents(`{"role":"user","parts":[` + parts + `]}`) }
	model := func(parts string) string { return contents(`{"role":"model","parts":[` + parts + `]}`) }
	const C, M, P, L, H = convContent, convMerged, convPart, convModelPart, convHeavy
	conv := []struct {
		name   string
		body   func(n int) string
		weight func(n int) int
	}{
		{"user parts {}", func(n int) string { return user(joinN("{}", n)) }, func(n int) int { return C + P*n }},
		{"user parts 0", func(n int) string { return user(joinN("0", n)) }, func(n int) int { return C + P*n }},
		{"user parts, two parts members", func(n int) string {
			return contents(`{"role":"user","parts":[` + joinN("0", n/2) + `],"parts":[` + joinN("0", n-n/2) + `]}`)
		}, func(n int) int { return C + P*n }},
		{"model parts", func(n int) string { return model(joinN("0", n)) }, func(n int) int { return C + L*n }},
		{"model turn kept chunk by chunk", func(n int) string {
			return contents(joinN(`{"role":"model","parts":[0]}`, n))
		}, func(n int) int { return C + L + (M+L)*(n-1) }},
		{"model contents without parts", func(n int) string { return contents(joinN(`{"role":"model"}`, n)) },
			func(n int) int { return C + M*(n-1) }},
		{"user contents", func(n int) string { return contents(joinN(`{"role":"user","parts":[0]}`, n)) },
			func(n int) int { return (C + P) * n }},
		{"contents that are not objects", func(n int) string { return contents(joinN(`0`, n)) }, func(n int) int { return C * n }},
		{"model role escaped: another turn", func(n int) string {
			return contents(joinN(`{"role":"mod\u0065l","parts":[0]}`, n))
		}, func(n int) int { return (C + P) * n }},
		{"model content not strict JSON: another turn", func(n int) string {
			return contents(joinN(`{"role":"model","parts":[0],}`, n))
		}, func(n int) int { return (C + P) * n }},
		{"functionCall parts", func(n int) string { return model(joinN(`{"functionCall":{}}`, n)) }, func(n int) int { return C + H*n }},
		{"inline_data parts", func(n int) string { return user(joinN(`{"inline_data":0}`, n)) }, func(n int) int { return C + H*n }},
		{"functionResponse parts", func(n int) string {
			return user(`{"function_response":{"name":"f","parts":[` + joinN(`0`, n) + `]}}`)
		}, func(n int) int { return C + H + P*n }},
		{"functionResponse fileData parts", func(n int) string {
			return user(`{"functionResponse":{"parts":[` + joinN(`{"fileData":0}`, n) + `]}}`)
		}, func(n int) int { return C + H + H*n }},
		{"systemInstruction parts", func(n int) string {
			return `{"system_instruction":{"parts":[` + joinN(`0`, n) + `]},"contents":[]}`
		}, func(n int) int { return C + P*n }},
		{"odd token (weighed by the walk)", func(n int) string { return user(`1"x",` + joinN("{}", n-1)) },
			func(n int) int { return C + P*n }},
	}
	weigh := func(body string) int {
		in := []byte(body)
		var m [gkN]member
		cc, ok := scanGeminiTop(in, &m)
		if !ok {
			t.Fatalf("%.80s: not an object", body)
		}
		if cc.odd {
			cc = convCountWalk(in, m[gkContents].value, 1<<40)
		}
		if sys := m[gkSys2]; sys.found() {
			cc.weight += systemWeight(in, sys.value)
		}
		return cc.weight
	}
	full := !raceEnabled && !testing.Short()
	for _, c := range conv {
		for _, n := range []int{2, 3, 50} {
			if got, want := weigh(c.body(n)), c.weight(n); got != want {
				t.Errorf("%s: %d weigh %d, want %d", c.name, n, got, want)
			}
		}
		if !full {
			continue
		}
		// the most within the limit
		n := 2
		for c.weight(n*2) <= gemMaxConv {
			n *= 2
		}
		for step := n / 2; step > 0; step /= 2 {
			if c.weight(n+step) <= gemMaxConv {
				n += step
			}
		}
		if _, gerr := readGemini([]byte(c.body(n))); gerr != nil {
			t.Errorf("%s: %d weigh %d, within the limit; got %v", c.name, n, c.weight(n), gerr)
		}
		if _, gerr := readGemini([]byte(c.body(n + 1))); gerr != errConvTooLarge {
			t.Errorf("%s: %d weigh %d, past the limit; got %v", c.name, n+1, c.weight(n+1), gerr)
		}
	}
	if !strings.Contains(errConvTooLarge.msg, "weigh more than "+strconv.Itoa(gemMaxConv)+",") {
		t.Errorf("the message does not give the limit: %s", errConvTooLarge.msg)
	}
	if 5*convCountFrom > gemMaxConv {
		t.Errorf("a body of %d bytes, not weighed, may weigh %d (5 a byte), past the limit", convCountFrom, 5*convCountFrom)
	}

	V := gemMaxSchemaValues
	x := `,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`
	values := []struct {
		name string
		body func(n int) string // n: the count
	}{
		{"tool default", func(n int) string {
			return `{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"default":[` + joinN("0", n-7) + `]}}]}]` + x
		}},
		{"responseSchema enum", func(n int) string {
			return `{"generationConfig":{"responseSchema":{"enum":[` + joinN(`"e"`, n-3) + `]}}` + x
		}},
		{"declarations", func(n int) string { return `{"tools":[{"functionDeclarations":[` + joinN("{}", n-2) + `]}]` + x }},
		{"tools", func(n int) string { return `{"tools":[` + joinN("{}", n) + `]` + x }},
		{"generationConfig members", func(n int) string {
			var b strings.Builder
			for i := range n {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"k` + strconv.Itoa(i) + `":0`)
			}
			return `{"generation_config":{` + b.String() + `}` + x
		}},
		{"allowedFunctionNames", func(n int) string {
			return `{"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":[` + joinN(`"f"`, n-2) + `]}}` + x
		}},
	}
	if !full {
		return
	}
	for _, c := range values {
		if _, gerr := readGemini([]byte(c.body(V))); gerr != nil {
			t.Errorf("%s: %d is within the limit, got %v", c.name, V, gerr)
		}
		_, gerr := readGemini([]byte(c.body(V + 1)))
		if gerr == nil || gerr.status != 400 || !strings.Contains(gerr.msg, "at most "+strconv.Itoa(V)+" ") {
			t.Errorf("%s: %d is past the limit, got %v", c.name, V+1, gerr)
		}
	}
}

// Small bodies are not weighed: readGemini relies on the weight being at
// most 5 a byte (checkSkipContents) and the schema values at most one a
// byte of tools, toolConfig and generationConfig.
func TestValueCountAtMostBytes(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(5))
	val := func() string {
		if r.Intn(3) == 0 {
			return string(walkRandDoc(r))
		}
		return walkFrags[r.Intn(len(walkFrags))]
	}
	for range rounds(20000) {
		var b strings.Builder
		b.WriteString(`{"tools":[`)
		for i, nt := 0, r.Intn(4); i < nt; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`{"function_declarations":[`)
			for j, nd := 0, r.Intn(4); j < nd; j++ {
				if j > 0 {
					b.WriteString(",")
				}
				b.WriteString(`{"name":"f","parameters":` + val() + `,"parametersJsonSchema":` + val() + `}`)
			}
			b.WriteString(`],"googleSearch":` + val() + `}`)
		}
		b.WriteString(`],"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":` + val() + `}},` +
			`"generationConfig":{"responseSchema":` + val() + `,"thinkingConfig":` + val() + `,"responseModalities":` + val() + `}}`)
		in := []byte(b.String())
		var g gemBody
		if !scanTop(in, g.m[:], gemTopKeys[:]...) {
			continue
		}
		tools, cfg, gen := g.m[gkTools].value, g.pick(gkToolCfg, gkToolCfg2), g.pick(gkGen, gkGen2)
		vc := valueCount{b: in, max: 1 << 40}
		vc.schemaValues(tools, cfg, gen)
		if size := spanLen(tools) + spanLen(cfg) + spanLen(gen); vc.n > size {
			t.Fatalf("%s: %d values in %d bytes", in, vc.n, size)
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
		e.Error.Message != errConvTooLarge.msg {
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

// mostWithin is the largest n with weight(n) <= limit (weight grows with n).
func mostWithin(weight func(int) int, limit int) int {
	n := 1
	for weight(n*2) <= limit {
		n *= 2
	}
	for step := n / 2; step > 0; step /= 2 {
		if weight(n+step) <= limit {
			n += step
		}
	}
	return n
}

// What translating allocates at the limits, per unit of weight or schema
// value, for each kind of element; with the collector off that is also the
// most the translator holds. Past the limits nothing is translated.
func TestGeminiTranslateAllocAtLimits(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	V := gemMaxSchemaValues
	opts := gemOpts{upModel: "gemini-x", clientModel: "g", stripParts: true}
	contents := func(cs string) string { return `{"contents":[` + cs + `]}` }
	calls := func(n int, long bool) string { // distinct names; long: 64 characters, the most a name keeps
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			name := "f" + strconv.Itoa(i)
			if long {
				name = strings.Repeat("f", 64-len(name)) + name
			}
			b.WriteString(`{"functionCall":{"name":"` + name + `"}}`)
		}
		return b.String()
	}
	const C, M, P, L, H = convContent, convMerged, convPart, convModelPart, convHeavy
	cases := []struct {
		name    string
		body    func(n int) string
		weight  func(n int) int // of n elements; 0: n schema values
		perUnit uint64          // bytes
	}{
		{"user parts {}", func(n int) string { return contents(`{"role":"user","parts":[` + joinN("{}", n) + `]}`) },
			func(n int) int { return C + P*n }, 2},
		{"user text parts", func(n int) string { return contents(`{"role":"user","parts":[` + joinN(`{"text":"x"}`, n) + `]}`) },
			func(n int) int { return C + P*n }, 100},
		{"user contents", func(n int) string { return contents(joinN(`{"role":"user","parts":[{"text":"x"}]}`, n)) },
			func(n int) int { return (C + P) * n }, 100},
		{"model text parts", func(n int) string { return contents(`{"role":"model","parts":[` + joinN(`{"text":"x"}`, n) + `]}`) },
			func(n int) int { return C + L*n }, 100},
		{"model turn kept chunk by chunk", func(n int) string {
			return contents(joinN(`{"role":"model","parts":[{"text":" word"}]}`, n))
		}, func(n int) int { return C + L + (M+L)*(n-1) }, 100},
		{"functionCall parts, no results", func(n int) string { return contents(`{"role":"model","parts":[` + calls(n, false) + `]}`) },
			func(n int) int { return C + H*n }, 100},
		{"functionCall parts, 64-character names", func(n int) string {
			return contents(`{"role":"model","parts":[` + calls(n, true) + `]}`)
		}, func(n int) int { return C + H*n }, 128},
		{"systemInstruction text parts", func(n int) string {
			return `{"systemInstruction":{"parts":[` + joinN(`{"text":"x"}`, n) + `]},"contents":[]}`
		}, func(n int) int { return C + P*n }, 100},
		{"tool default", func(n int) string {
			return `{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"object","properties":{"a":{"type":"array","default":[` +
				joinN("0", n-20) + `]}}}}]}],"contents":[{"parts":[{"text":"x"}]}]}`
		}, nil, 256},
		{"responseSchema enum", func(n int) string {
			return `{"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"string","enum":[` +
				joinN(`"a"`, n-20) + `]}},"contents":[{"parts":[{"text":"x"}]}]}`
		}, nil, 320},
	}
	for _, c := range cases {
		n, units := V, V
		if c.weight != nil {
			n = mostWithin(c.weight, gemMaxConv)
			units = c.weight(n)
		}
		in := []byte(c.body(n))
		dst := make([]byte, 0, len(in)+len(in)/8+4096) // as handleGemini
		var gerr *gemError
		got := allocOf(1, func() { _, _, gerr = translateGemini(in, dst[:0], opts) })
		if gerr != nil {
			t.Fatalf("%s: %v", c.name, gerr)
		}
		t.Logf("%-32s %7d units: %9d bytes, %4d per unit", c.name, units, got, got/uint64(units))
		if got > uint64(units)*c.perUnit {
			t.Errorf("%s: translating %d units allocated %d bytes, %d per unit; at most %d", c.name, units, got, got/uint64(units), c.perUnit)
		}
	}
	// four times as much: refused after weighing or counting, nothing built
	for _, c := range []struct{ name, body string }{
		{"parts {}", contents(`{"role":"user","parts":[` + joinN("{}", 4*gemMaxConv/P) + `]}`)},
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

// A chat the SDKs' chat helpers kept chunk by chunk (one model content of
// one text part per streamed chunk; DESIGN.md 11.13): 100,000 chunks are
// well within the limit, and translate as one message.
func TestGeminiChatHistoryChunks(t *testing.T) {
	const chunks = 100000
	var b strings.Builder
	b.WriteString(`{"contents":[{"role":"user","parts":[{"text":"write a long story"}]}`)
	for i := range chunks {
		b.WriteString(`,{"role":"model","parts":[{"text":" word` + strconv.Itoa(i) + `"}]}`)
	}
	b.WriteString(`,{"role":"user","parts":[{"text":"go on"}]}]}`)
	in := []byte(b.String())
	var m [gkN]member
	if cc, ok := scanGeminiTop(in, &m); !ok || cc.weight > gemMaxConv/3 {
		t.Fatalf("%d chunks weigh %d (%v), more than a third of the limit", chunks, cc.weight, ok)
	}
	if raceEnabled {
		return
	}
	opts := gemOpts{upModel: "gemini-x", clientModel: "g"}
	var out []byte
	var gerr *gemError
	got := allocOf(1, func() { out, _, gerr = translateGemini(in, nil, opts) })
	if gerr != nil || strings.Count(string(out), `"role":"assistant"`) != 1 {
		t.Fatalf("%d chunks: %v, %d assistant messages", chunks, gerr, strings.Count(string(out), `"role":"assistant"`))
	}
	t.Logf("%d chunks, %d bytes: %d bytes allocated", chunks, len(in), got)
	if got > 32<<20 {
		t.Fatalf("translating %d chunks allocated %d bytes", chunks, got)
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
		w := schemaWork{left: 1 << 40, out: 1 << 40}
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
	w := schemaWork{left: gemSchemaWork, out: gemSchemaOutBase}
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
	if gerr == nil || !strings.HasPrefix(gerr.msg, "tool and response schemas are too large") {
		t.Fatalf("depth 18: got %v, want the schema work error", gerr)
	}
	t.Logf("depth 18: %d bytes allocated", got)
	if got > 64<<20 {
		t.Fatalf("depth 18: allocated %d bytes", got)
	}
}

// The same graph with a wide or long node shared. A visit takes units by
// the width of the node it reads (its members, their elements, a 64th of
// their bytes): cleaning the node alone takes at least that many. So a
// shared one cannot make cleaning read for seconds, and writing takes its
// bytes, so not write gigabytes either; the rules no longer allocate per
// visit (str decodes once; enum and required lists are built only when
// they change). Such graphs took 0.4 to 4.8 GiB, up to 13.7 s, before.
func TestSchemaWorkBoundedWideNodes(t *testing.T) {
	list := func(n int, item string) string { return joinN(item, n) }
	cases := []struct {
		name  string
		k     int // levels of {"items":X,"anyOf":[{},{}]}: 2^k paths to the leaf
		leaf  string
		width int // units a visit of the leaf takes at least
	}{
		{"description of 8 KiB", 14, `{"type":"string","description":"` + strings.Repeat("d", 8<<10) + `"}`, 8 << 10 / 64},
		{"description of 64 KiB", 11, `{"type":"string","description":"` + strings.Repeat("d", 64<<10) + `"}`, 64 << 10 / 64},
		{"property name of 64 KiB", 11, `{"type":"object","properties":{"` + strings.Repeat("k", 64<<10) + `":{"type":"string"}}}`, 64 << 10 / 64},
		// cleaned within the units; writing it would take 8 MiB
		{"description of 64 KiB, written", 7, `{"type":"string","description":"` + strings.Repeat("d", 64<<10) + `"}`, 64 << 10 / 64},
		{"type list of 1000", 14, `{"type":[` + list(1000, `"string"`) + `]}`, 1000},
		{"type list of 1000 escaped", 14, `{"type":[` + list(1000, `"\u0073tring"`) + `]}`, 1000},
		{"enum of 1000 numbers and a string", 14, `{"enum":[` + list(1000, "1") + `,"x"]}`, 1000},
		{"required list of 1000", 14, `{"type":"object","properties":{"a":{"type":"string"}},"required":[` + list(1000, `"a"`) + `]}`, 1000},
	}
	if raceEnabled {
		cases = cases[:1]
	}
	opts := gemOpts{upModel: "gemini-x", clientModel: "g"}
	for _, c := range cases {
		leaf, ok := parseONode([]byte(c.leaf), span{0, len(c.leaf)}, 0)
		if !ok {
			t.Fatalf("%s: does not parse", c.name)
		}
		w := schemaWork{left: 1 << 40, out: 1 << 40}
		cleanSchemaIn(leaf, true, &w)
		if used := 1<<40 - w.left; used < c.width {
			t.Errorf("%s: cleaning it took %d units, less than its width %d", c.name, used, c.width)
		}

		s := c.leaf
		for range c.k {
			s = `{"items":` + s + `,"anyOf":[{},{}]}`
		}
		in := []byte(`{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"object","properties":{"p":` + s +
			`}}}]}],"contents":[{"parts":[{"text":"x"}]}]}`)
		var gerr *gemError
		run := func() { _, _, gerr = translateGemini(in, nil, opts) }
		var got uint64
		if raceEnabled {
			run()
		} else {
			got = allocOf(1, run)
		}
		if gerr == nil || !strings.HasPrefix(gerr.msg, "tool and response schemas are too large") {
			t.Fatalf("%s, 2^%d paths: got %v, want the schema work error", c.name, c.k, gerr)
		}
		t.Logf("%s, 2^%d paths, %d-byte body: %d bytes allocated", c.name, c.k, len(in), got)
		if got > 8<<20 { // writing takes up to the size of tools and 1 MiB (gemSchemaOutBase)
			t.Errorf("%s, 2^%d paths: a %d-byte body allocated %d bytes", c.name, c.k, len(in), got)
		}
	}
}

// Bytes no rule reads (a long key, a scalar deep in default or examples)
// are written once per path of a graph. Writing stops at the size of the
// schemas plus gemSchemaOutBase: two levels over a 4 MiB node (16 MiB to
// write) get 400 after writing it once, and translating allocates a few
// times that bound at most (a long key is decoded, copied to be quoted and
// written into a growing output: 3.6 times).
// With 4 times the size allowed, as before, they were translated, the
// output four times the request (an 8 MB body peaked at 75 to 106 MiB).
func TestSchemaWriteBounded(t *testing.T) {
	d := strings.Repeat("d", 4<<20)
	opts := gemOpts{upModel: "gemini-x", clientModel: "g"}
	for _, c := range []struct{ name, leaf string }{
		{"long property name", `{"type":"object","properties":{"` + d + `":{"type":"string"}}}`},
		{"default three levels down", `{"type":"string","default":{"x":{"y":"` + d + `"}}}`},
		{"examples three levels down", `{"type":"string","examples":[["` + d + `"]]}`},
	} {
		s := c.leaf
		for range 2 {
			s = `{"items":` + s + `,"anyOf":[{},{}]}`
		}
		in := []byte(`{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"object","properties":{"p":` + s +
			`}}}]}],"contents":[{"parts":[{"text":"x"}]}]}`)
		var out []byte
		var gerr *gemError
		run := func() { out, _, gerr = translateGemini(in, nil, opts) }
		var got uint64
		if raceEnabled {
			run()
		} else {
			got = allocOf(1, run)
		}
		if gerr == nil || !strings.HasPrefix(gerr.msg, "tool and response schemas are too large") {
			t.Fatalf("%s: got %v and %d bytes, want the schema work error", c.name, gerr, len(out))
		}
		t.Logf("%s, %d-byte body: %d bytes allocated", c.name, len(in), got)
		if limit := 5 * uint64(len(in)+gemSchemaOutBase); got > limit {
			t.Errorf("%s: a %d-byte body allocated %d bytes, more than %d", c.name, len(in), got, limit)
		}
	}
}

// realisticTools is a tools array of n function declarations in the
// shapes large MCP tool sets have: GitHub-style parameters (owner and
// repo, enums, paging, label arrays, nested objects) and union-heavy ones
// (nullable types, type lists, anyOf and oneOf, allOf with $defs,
// additionalProperties, defaults and examples), many of them shapes the
// Gemini rules rewrite (type lists with array or object, properties or
// items without a type, items beside anyOf, nested unions, tuple items,
// enums on arrays or with "", a union at the root).
func realisticTools(r *rand.Rand, n int) string {
	words := []string{"repository", "issue", "pull request", "branch", "commit", "label", "the", "of", "to", "list",
		"returns", "optional", "filter", "by", "state", "owner", "name", "page", "results", "sort", "direction"}
	desc := func(lo, hi int) string {
		var b strings.Builder
		for n := lo + r.Intn(hi-lo+1); b.Len() < n; {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(words[r.Intn(len(words))])
		}
		return strconv.Quote(b.String())
	}
	props := []func() string{
		func() string { return `{"type":"string","description":` + desc(20, 120) + `}` },
		func() string {
			return `{"type":"string","enum":["open","closed","all"],"default":"open","description":` + desc(20, 80) + `}`
		},
		func() string { return `{"type":"array","items":{"type":"string"},"description":` + desc(20, 80) + `}` },
		func() string {
			return `{"type":"number","minimum":1,"maximum":100,"default":30,"description":` + desc(10, 60) + `}`
		},
		func() string { return `{"type":"boolean","default":false}` },
		func() string {
			return `{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"description":` + desc(20, 80) + `}`
		},
		func() string { return `{"type":["string","null"],"description":` + desc(20, 80) + `}` },
		func() string { return `{"type":"string","nullable":true,"format":"date-time"}` },
		func() string {
			return `{"oneOf":[{"type":"object","properties":{"sha":{"type":"string"}},"required":["sha"]},` +
				`{"type":"object","properties":{"branch":{"type":"string"},"depth":{"type":"integer"}},"required":["branch"]}]}`
		},
		func() string {
			return `{"type":"object","properties":{"name":{"type":"string"},"email":{"type":"string","format":"email"}},` +
				`"required":["name"],"additionalProperties":false,"description":` + desc(10, 60) + `}`
		},
		func() string {
			return `{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"object","properties":{"path":{"type":"string"},` +
				`"line":{"type":"integer"},"side":{"type":"string","enum":["LEFT","RIGHT"]}},"required":["path"]}]}}`
		},
		func() string { return `{"allOf":[{"$ref":"#/$defs/page"}],"description":` + desc(10, 40) + `}` },
		func() string {
			return `{"type":"object","additionalProperties":{"type":"string"},"examples":[{"key":"value"}]}`
		},
		func() string { return `{"type":["number","string"],"description":` + desc(10, 40) + `}` },
		func() string {
			return `{"type":["string","array"],"items":{"type":"string"},"enum":["a","b"],"description":` + desc(10, 60) + `}`
		},
		func() string {
			return `{"properties":{"key":{"type":"string"},"value":{"type":"string"}},"required":["key"]}`
		},
		func() string { return `{"items":{"type":"string"},"description":` + desc(10, 60) + `}` },
		func() string {
			return `{"anyOf":[{"type":"array"},{"type":"null"}],"items":{"type":"object","properties":{"id":{"type":"integer"},` +
				`"title":{"type":"string","description":` + desc(10, 60) + `}}}}`
		},
		func() string {
			return `{"anyOf":[{"anyOf":[{"type":"string"},{"type":"number"}]},{"type":"null"}],"description":` + desc(10, 40) + `}`
		},
		func() string {
			return `{"type":"array","items":[{"type":"string"},{"type":"integer"},{"type":"string"}]}`
		},
		func() string { return `{"type":"array","enum":["x","y"]}` },
		func() string { return `{"type":"string","enum":["","open","closed"]}` },
	}
	var b strings.Builder
	b.WriteString(`[{"functionDeclarations":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		if r.Intn(10) == 0 { // a union of two parameter objects
			b.WriteString(`{"name":"github_find_` + strconv.Itoa(i) + `","description":` + desc(80, 400) + `,"parameters":{"anyOf":[` +
				`{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"}},"required":["owner","repo"]},` +
				`{"type":"object","properties":{"url":{"type":"string","format":"uri"}},"required":["url"]}]}}`)
			continue
		}
		b.WriteString(`{"name":"github_` + []string{"list", "get", "create", "update", "search"}[r.Intn(5)] + `_` + strconv.Itoa(i) +
			`","description":` + desc(80, 400) + `,"parameters":{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{` +
			`"owner":{"type":"string","description":"Repository owner"},"repo":{"type":"string","description":"Repository name"}`)
		for k, nk := 0, 3+r.Intn(13); k < nk; k++ {
			b.WriteString(`,"p` + strconv.Itoa(k) + `":` + props[r.Intn(len(props))]())
		}
		b.WriteString(`},"required":["owner","repo"],"additionalProperties":false,` +
			`"$defs":{"page":{"type":"object","properties":{"page":{"type":"integer","minimum":1},"perPage":{"type":"integer","maximum":100}}}}}}`)
	}
	b.WriteString(`]}]`)
	return b.String()
}

// schemaSpend cleans and writes the schemas of a request as the translator
// does (gemini: with the Gemini rules), with no limit, and returns the
// units taken and the bytes written.
func schemaSpend(t *testing.T, body []byte, gemini bool) (units, written int) {
	t.Helper()
	g, gerr := readGemini(body)
	if gerr != nil {
		t.Fatal(gerr)
	}
	w := schemaWork{left: 1 << 40, out: 1 << 40}
	forEachElem(body, g.m[gkTools].value, func(tool span) bool {
		forEachElem(body, normMembers(body, tool)["functiondeclarations"], func(d span) bool {
			dm := normMembers(body, d)
			ps, ok := dm["parametersjsonschema"]
			if !ok {
				ps = dm["parameters"]
			}
			if n, ok := parseONode(body, ps, 0); ok && n.kind == 'o' {
				cleanSchemaIn(n, gemini, &w)
				n.bytesIn(&w)
			}
			return true
		})
		return true
	})
	return 1<<40 - w.left, 1<<40 - w.out
}

// Large realistic tool sets pass both schema budgets with room to spare:
// cleaning writes about their size, and takes a few units per value.
func TestSchemaBudgetsRealisticTools(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(11))
	n := rounds(1000)
	tools := realisticTools(r, n)
	body := []byte(`{"tools":` + tools + `,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
	g, gerr := readGemini(body)
	if gerr != nil {
		t.Fatalf("%d tools: %v", n, gerr)
	}
	budget := schemaWorkFor(&g)
	vc := valueCount{b: body, max: 1 << 40}
	vc.schemaValues(g.m[gkTools].value, span{}, span{})
	for _, up := range []string{"gemini-2.5-pro", "gpt-5"} {
		gemini := up == "gemini-2.5-pro"
		units, written := schemaSpend(t, body, gemini)
		t.Logf("%d tools, %d bytes, %d values, %s: %d units (%.2f a value; budget %d), %d bytes written (%.2f of the size; budget %d)",
			n, len(tools), vc.n, up, units, float64(units)/float64(vc.n), budget.left, written, float64(written)/float64(len(tools)), budget.out)
		// per tool, so that it holds at any n: 1000 such tools take at
		// most half of gemSchemaWork
		if units > n*(gemSchemaWork/2/1000) || written > len(tools) {
			t.Errorf("%s: %d units for %d tools (at most %d a tool), %d bytes written of %d: too close to the limits",
				up, units, n, gemSchemaWork/2/1000, written, len(tools))
		}
		if _, _, gerr := translateGemini(body, nil, gemOpts{upModel: up, clientModel: "g"}); gerr != nil {
			t.Fatalf("%d tools to %s: %v", n, up, gerr)
		}
	}
}

// Tuples (prefixItems, list items) are merged by comparing their elements'
// bytes; comparing is charged as work, not as output. Charged as written,
// these tool sets wrote about twice their size (and a tuple nested k deep
// k+1 times), over the allowance of their size plus 1 MiB: 400 on a Gemini
// upstream, though what they write is about their size.
func TestSchemaTupleCompareNotWritten(t *testing.T) {
	t.Parallel()
	var coords, objs strings.Builder
	coords.WriteString(`[{"functionDeclarations":[`)
	for i := range 760 {
		if i > 0 {
			coords.WriteByte(',')
		}
		coords.WriteString(`{"name":"route_` + strconv.Itoa(i) + `","parameters":{"type":"object","properties":{`)
		for k := range 12 {
			if k > 0 {
				coords.WriteByte(',')
			}
			coords.WriteString(`"p` + strconv.Itoa(k) + `":{"type":"array","prefixItems":[` +
				`{"type":"number","description":"latitude of the point in degrees"},{"type":"number","description":"longitude of the point in degrees"}]}`)
		}
		coords.WriteString(`}}}`)
	}
	coords.WriteString(`]}]`)
	objs.WriteString(`[{"functionDeclarations":[`)
	for i := range 60 {
		if i > 0 {
			objs.WriteByte(',')
		}
		objs.WriteString(`{"name":"diff_` + strconv.Itoa(i) + `","parameters":{"type":"object","properties":{"pair":{"type":"array","prefixItems":[`)
		for side := range 2 {
			if side > 0 {
				objs.WriteByte(',')
			}
			objs.WriteString(`{"type":"object","properties":{`)
			for k := range 100 {
				if k > 0 {
					objs.WriteByte(',')
				}
				objs.WriteString(`"field_` + strconv.Itoa(side) + `_` + strconv.Itoa(k) +
					`":{"type":"string","description":"value of this field on that side of the pair"}`)
			}
			objs.WriteString(`}}`)
		}
		objs.WriteString(`]}}}}`)
	}
	objs.WriteString(`]}]`)
	nested := `{"type":"string","description":"` + strings.Repeat("d", 300_000) + `"}`
	for range 4 {
		nested = `{"type":"array","prefixItems":[` + nested + `,{"type":"null"}]}`
	}
	cases := []struct{ name, tools string }{
		{"a 300 KB description under 4 nested tuples", `[{"functionDeclarations":[{"name":"f","parameters":{"type":"object","properties":{"p":` +
			nested + `}}}]}]`},
		{"760 tools of 12 coordinate pairs", coords.String()},
		{"60 tools of a pair of 100-property objects", objs.String()},
	}
	if raceEnabled || testing.Short() {
		cases = cases[:1] // the others are about a MB by design (the allowance is absolute)
	}
	for _, c := range cases {
		body := []byte(`{"tools":` + c.tools + `,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
		if _, _, gerr := translateGemini(body, nil, gemOpts{upModel: "gemini-2.5-pro", clientModel: "g"}); gerr != nil {
			t.Errorf("%s, %d bytes of tools: %s", c.name, len(c.tools), gerr.msg)
			continue
		}
		units, written := schemaSpend(t, body, true)
		t.Logf("%s: %d bytes of tools, %d written (%.2f), %d units", c.name, len(c.tools), written,
			float64(written)/float64(len(c.tools)), units)
		if written > len(c.tools)+len(c.tools)/10 { // a tuple becomes items with an anyOf
			t.Errorf("%s: wrote %d bytes for %d", c.name, written, len(c.tools))
		}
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
	const n = 15000 // within gemMaxConv: a call and its result weigh 64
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
	t.Parallel()
	// the code nameMap replaced; shared counts the names whose suffixed
	// form was cut to a prefix that another base had been cut to
	cutBy := map[string]string{}
	shared := 0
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
				if b, ok := cutBy[u]; ok && b != base {
					shared++
				}
				cutBy[u] = base
			}
			u += suf
		}
		up[orig], taken[u] = u, orig
		return u
	}
	r := rand.New(rand.NewSource(4))
	long := strings.Repeat("y", 60)
	parts := []string{"a", "a.", "a_", "_2", "_3", "2", ".", "-", long, long, "b", "_1", "_10", "x", "ab", "abc", "abd"}
	n := rounds(2000)
	for range n {
		m := newNameMap()
		up, taken := map[string]string{}, map[string]string{}
		clear(cutBy)
		for range 60 + r.Intn(60) {
			var b strings.Builder
			if r.Intn(2) == 0 {
				for k, nk := 0, 1+r.Intn(4); k < nk; k++ {
					b.WriteString(parts[r.Intn(len(parts))])
				}
			} else {
				// 62 to 66 characters: cut to 64, and to 62 or 61 for a
				// suffix, where bases that differ further on meet
				b.WriteString(long)
				for k, nk := 0, 2+r.Intn(5); k < nk; k++ {
					b.WriteByte("ab._"[r.Intn(4)])
				}
			}
			orig := b.String()
			if got, want := m.get(orig), refGet(up, taken, orig); got != want {
				t.Fatalf("get(%q) = %q, want %q", orig, got, want)
			}
		}
	}
	if shared < n/4 {
		t.Fatalf("only %d names went to a cut prefix shared by other bases: the test no longer covers it", shared)
	}
}

// Names that collide once sanitised: before, each one tried every suffix
// from _2 on, building a string per try. Either all of them are the same
// base (cut to 64 characters), or pairs are (a dot and an underscore) and
// the bases differ only past where a suffix cuts them.
func TestNameMapLinear(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	const n = 4000
	same, pairs := make([]string, n), make([]string, n)
	const digits = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	for i := range n {
		same[i] = strings.Repeat("x", 64) + strconv.Itoa(i)
		xyz := string([]byte{digits[i/2/62/62%62], digits[i/2/62%62], digits[i/2%62]})
		pairs[i] = strings.Repeat("a", 60) + "_._"[i%2:i%2+1] + xyz
	}
	for _, c := range []struct {
		name  string
		names []string
	}{{"one base", same}, {"bases cut alike", pairs}} {
		got := allocOf(1, func() {
			m := newNameMap()
			for _, s := range c.names {
				m.get(s)
			}
		})
		t.Logf("%s, %d names: %d bytes allocated", c.name, n, got)
		if got > 8<<20 {
			t.Errorf("%s: naming %d colliding tools allocated %d bytes", c.name, n, got)
		}
	}
}
