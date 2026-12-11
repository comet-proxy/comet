package main

// toolCache (gemini_toolcache.go): translating with the cache gives what
// translating without it gives, byte for byte, the limits of DESIGN.md
// 11.13 included; the cache stays within its bounds and drops the least
// recently used entries first. The cache and its counters are global and
// these tests count hits or fill and empty it: none of them is parallel.

import (
	"container/list"
	"encoding/json"
	"math/rand"
	"net/http"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// toolCacheReset empties toolCache.
func toolCacheReset() {
	c := &toolCache
	c.mu.Lock()
	c.m = map[[32]byte]*list.Element{}
	c.lru.Init()
	c.bytes = 0
	c.mu.Unlock()
}

// toolCacheCheck: the map, the list and the byte count agree and are within
// the bounds, and /stats reports the same. Nothing under the lock can panic
// or loop: the tests' cleanups take it again.
func toolCacheCheck(t *testing.T) {
	t.Helper()
	c := &toolCache
	c.mu.Lock()
	n, total, sum, listed := len(c.m), c.bytes, 0, 0
	for e := c.lru.Front(); e != nil && listed <= n; e = e.Next() {
		en, ok := e.Value.(*toolCacheEntry)
		if !ok {
			t.Errorf("list entry %T", e.Value)
			listed++
			continue
		}
		if c.m[en.key] != e {
			t.Errorf("list entry %x is not the map's", en.key[:4])
		}
		cost := toolCacheEntryCost
		for _, d := range en.decls {
			if d != nil {
				cost += declsCost(d)
			}
		}
		if cost != en.cost || cost > toolCacheMaxTools {
			t.Errorf("entry %x costs %d, holds %d (at most %d)", en.key[:4], en.cost, cost, toolCacheMaxTools)
		}
		sum += en.cost
		listed++
	}
	c.mu.Unlock()
	if n > toolCacheMaxEntries || total > toolCacheMaxBytes || n != listed || sum != total {
		t.Fatalf("cache bounds: %d entries (list %d), %d bytes accounted, %d held", n, listed, total, sum)
	}
	if st := toolCacheStats(); st["entries"] != uint64(n) || st["bytes"] != uint64(total) {
		t.Fatalf("stats %v, cache holds %d entries, %d bytes", st, n, total)
	}
}

// gemTranslation is what translating a body gave, and the events it logged.
type gemTranslation struct {
	out  string
	res  gemResult
	err  string
	logs string
}

// schemaEvents are the lines of the events the tools' translation logs,
// without their timestamps.
var schemaEvents = regexp.MustCompile(`(?m)event="schema cleaning.*$`)

// translateFor translates body with o, collecting what it logs through logs
// (nil: none collected).
func translateFor(body []byte, o gemOpts, logs func() string) gemTranslation {
	out, res, gerr := translateGemini(body, nil, o)
	tr := gemTranslation{out: string(out), res: res}
	if gerr != nil {
		tr.err = strconv.Itoa(gerr.status) + " " + gerr.msg
	}
	if logs != nil {
		tr.logs = strings.Join(schemaEvents.FindAllString(logs(), -1), "\n")
	}
	return tr
}

func (a gemTranslation) same(b gemTranslation) bool {
	return a.out == b.out && a.err == b.err && a.logs == b.logs && reflect.DeepEqual(a.res, b.res)
}

func uncached(o gemOpts) gemOpts {
	o.noToolCache = true
	return o
}

// randSchemaTC is a random schema of the shapes the rules rewrite.
func randSchemaTC(r *rand.Rand, d int) string {
	if d <= 0 {
		return []string{`{"type":"string"}`, `{}`, `{"type":"array"}`, `{"enum":["a",""]}`, `{"type":["string","null"]}`,
			`{"type":"INTEGER","nullable":true}`, `"not a schema"`, `{"description":"d"}`}[r.Intn(8)]
	}
	var kv []string
	for k := r.Intn(4) + 1; k > 0; k-- {
		switch r.Intn(14) {
		case 0:
			kv = append(kv, `"type":`+[]string{`"object"`, `"array"`, `"string"`, `["array","object"]`, `["object","null"]`,
				`["string","array","null"]`, `"OBJECT"`}[r.Intn(7)])
		case 1:
			kv = append(kv, `"items":`+randSchemaTC(r, d-1))
		case 2:
			kv = append(kv, `"items":[`+randSchemaTC(r, d-1)+`,`+randSchemaTC(r, d-1)+`]`)
		case 3:
			kv = append(kv, `"anyOf":[`+randSchemaTC(r, d-1)+`,`+randSchemaTC(r, d-1)+`]`)
		case 4:
			kv = append(kv, `"oneOf":[`+randSchemaTC(r, d-1)+`]`)
		case 5:
			kv = append(kv, `"properties":{"a":`+randSchemaTC(r, d-1)+`,"b":`+randSchemaTC(r, d-1)+`}`)
		case 6:
			kv = append(kv, `"enum":["x","",null]`)
		case 7:
			kv = append(kv, `"required":["a","zz"]`)
		case 8:
			kv = append(kv, `"prefixItems":[`+randSchemaTC(r, d-1)+`]`)
		case 9:
			kv = append(kv, `"propertyOrdering":["b","a"]`)
		case 10:
			kv = append(kv, `"additionalProperties":`+randSchemaTC(r, d-1))
		case 11:
			kv = append(kv, `"$schema":"x","default":{"k":[1,2]}`)
		case 12:
			kv = append(kv, `"any_of":[`+randSchemaTC(r, d-1)+`]`)
		case 13:
			kv = append(kv, `"description":"`+strings.Repeat("w ", r.Intn(200))+`"`)
		}
	}
	return "{" + strings.Join(kv, ",") + "}"
}

// randToolsTC is a random tools array: function declarations in both
// spellings, with names that are empty, repeated, escaped, clash once
// sanitized or cut, parameters of the shapes the rules rewrite, odd JSON
// or none, descriptions or not; built-in tools beside them or alone. It
// returns the names a request may call.
func randToolsTC(r *rand.Rand) (string, []string) {
	if r.Intn(5) == 0 {
		n := 1 + r.Intn(6)
		names := make([]string, 0, n)
		for i := range n {
			names = append(names, []string{"github_list_", "github_get_", "github_find_"}[r.Intn(3)]+strconv.Itoa(i))
		}
		return realisticTools(r, n), names
	}
	var names []string
	decl := func(i int) string {
		name := []string{"", "dup", "a.b-" + strconv.Itoa(i%3), "a_b-" + strconv.Itoa(i%3), strconv.Itoa(i) + "tool",
			strings.Repeat("n", 66) + strconv.Itoa(i%4), "tool_" + strconv.Itoa(i), "tool_" + strconv.Itoa(i)}[r.Intn(8)]
		names = append(names, name)
		lit := name
		if r.Intn(6) == 0 {
			lit = strings.ReplaceAll(lit, "_", `_`)
		}
		var kv []string
		if r.Intn(10) > 0 {
			kv = append(kv, `"name":"`+lit+`"`)
		}
		switch r.Intn(5) {
		case 0:
		case 1:
			kv = append(kv, `"description":7`)
		default:
			kv = append(kv, `"description":"`+strings.Repeat("describe \\\"it\\\" ", r.Intn(150))+`"`)
		}
		params := []string{`{}`, `null`, `"p"`, randSchemaTC(r, 1+r.Intn(4)), randSchemaTC(r, 2)}[r.Intn(5)]
		if r.Intn(12) == 0 {
			params = string(walkRandDoc(r)) // odd JSON, often breaking the body: refused before the cache
		}
		switch r.Intn(4) {
		case 0:
			kv = append(kv, `"parametersJsonSchema":`+params)
		case 1:
			kv = append(kv, `"parameters":`+randSchemaTC(r, 1), `"parameters_json_schema":`+params)
		default:
			kv = append(kv, `"parameters":`+params)
		}
		if r.Intn(4) == 0 {
			kv = append(kv, `"response":{"type":"string"}`)
		}
		r.Shuffle(len(kv), func(a, b int) { kv[a], kv[b] = kv[b], kv[a] })
		return "{" + strings.Join(kv, ",") + "}"
	}
	var tools []string
	for range 1 + r.Intn(3) {
		var kv []string
		if r.Intn(5) > 0 {
			var ds []string
			for range r.Intn(6) {
				ds = append(ds, decl(len(names)))
			}
			kv = append(kv, `"`+[]string{"functionDeclarations", "function_declarations"}[r.Intn(2)]+`":[`+strings.Join(ds, ",")+`]`)
		}
		for _, b := range []string{"googleSearch", "google_search_retrieval", "codeExecution", "urlContext"} {
			if r.Intn(5) == 0 {
				kv = append(kv, `"`+b+`":{}`)
			}
		}
		tools = append(tools, "{"+strings.Join(kv, ",")+"}")
	}
	return "[" + strings.Join(tools, ",") + "]", names
}

// randToolRequestTC is a random request around tools: calls and results
// by the declared names (so the history's names go through the same
// nameMap), toolConfig, generationConfig with a responseSchema or padding
// (the budgets are per request), members in a random order (tools at
// another offset).
func randToolRequestTC(r *rand.Rand, tools string, names []string) []byte {
	name := func() string {
		if len(names) == 0 || r.Intn(5) == 0 {
			return "other"
		}
		return names[r.Intn(len(names))]
	}
	call := func() string { return `{"functionCall":{"name":"` + name() + `","args":{"x":1}}}` }
	members := []string{`"tools":` + tools,
		`"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[` + call() + `,` + call() + `]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"` + name() + `","response":{"output":"ok"}}},{"text":"go on"}]}]`}
	switch r.Intn(5) {
	case 0:
		members = append(members, `"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["`+name()+`","`+name()+`"]}}`)
	case 1:
		members = append(members, `"tool_config":{"function_calling_config":{"mode":"`+[]string{"NONE", "AUTO", "ANY"}[r.Intn(3)]+
			`","allowed_function_names":["`+name()+`"]}}`)
	}
	switch r.Intn(5) {
	case 0:
		members = append(members, `"generationConfig":{"responseMimeType":"application/json","responseSchema":`+randSchemaTC(r, 3)+`}`)
	case 1:
		members = append(members, `"generationConfig":{"maxOutputTokens":100,"pad":"`+strings.Repeat("p", r.Intn(3000))+`"}`)
	}
	if r.Intn(3) == 0 {
		members = append(members, `"systemInstruction":{"parts":[{"text":"be brief"}]}`)
	}
	r.Shuffle(len(members), func(a, b int) { members[a], members[b] = members[b], members[a] })
	return []byte("{" + strings.Join(members, ",") + "}")
}

func randOptsTC(r *rand.Rand) gemOpts {
	return gemOpts{clientModel: "g", upModel: []string{"gemini-2.5-pro", "gemini-x", "gpt-5", "claude-sonnet-4.5"}[r.Intn(4)],
		stream: r.Intn(2) == 0, stripParts: true, search: r.Intn(2) == 0}
}

// Random tool sets in random requests, with random options: translating
// with the cache (a miss, then a hit; another request with the same tools
// and other options, contents, toolConfig and generationConfig) gives what
// translating without it gives, the errors and the events logged included.
// Then the limits: tools that run out of schema work, or are past the
// count of values, are refused with the cache as without it, and are not
// kept.
func TestToolCacheMatchesFresh(t *testing.T) {
	logs := captureLogs(t)
	r := rand.New(rand.NewSource(13))
	hits, misses := toolCache.hits.Load(), toolCache.misses.Load()
	cases, refused := rounds(600), 0
	for i := range cases {
		tools, names := randToolsTC(r)
		for range 3 {
			body := randToolRequestTC(r, tools, names)
			o := randOptsTC(r)
			logs()
			want := translateFor(body, uncached(o), logs)
			if want.err != "" {
				refused++
			}
			for k := range 2 {
				if got := translateFor(body, o, logs); !got.same(want) {
					t.Fatalf("case %d, translation %d with the cache differs (%s):\nbody %.600s\ngot  %.400s %q %v\nwant %.400s %q %v",
						i, k, o.upModel, body, got.out, got.err, got.logs, want.out, want.err, want.logs)
				}
			}
		}
	}
	t.Logf("%d tool sets, %d requests (%d refused): %d hits, %d misses", cases, 3*cases, refused,
		toolCache.hits.Load()-hits, toolCache.misses.Load()-misses)
	if got := toolCache.hits.Load() - hits; got < uint64(cases) {
		t.Fatalf("%d hits in %d tool sets translated 3 times twice: the cache is not used", got, cases)
	}

	// a graph that takes all of gemSchemaWork on a Gemini upstream (DESIGN.md
	// 11.13), padded to be cached: refused, and not kept
	g := `{"type":"string"}`
	for range 18 {
		g = `{"items":` + g + `,"anyOf":[{},{}]}`
	}
	graph := `[{"functionDeclarations":[{"name":"f","description":"` + strings.Repeat("d", 2000) +
		`","parameters":{"type":"object","properties":{"a":` + g + `}}}]}]`
	// past the count of values: refused by readGemini
	values := `[{"functionDeclarations":[{"name":"f","parameters":{"default":[` + joinN("0", gemMaxSchemaValues) + `]}}]}]`
	// tools of the same size that differ only at the end
	o := gemOpts{clientModel: "g", upModel: "gemini-x"}
	for _, typ := range []string{"string", "number", "string"} {
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[{"name":"f","description":"` +
			strings.Repeat("d", 2000) + `","parameters":{"type":"object","properties":{"a":{"type":"` + typ + `"}}}}]}]}`)
		if want, got := translateFor(body, uncached(o), nil), translateFor(body, o, nil); !got.same(want) || !strings.Contains(got.out, typ) {
			t.Fatalf("tools that differ at the end (%s): with the cache %.300s, without %.300s", typ, got.out, want.out)
		}
	}
	for _, c := range []struct {
		name, tools string
		refused     map[string]bool // by upstream
	}{
		{"graph", graph, map[string]bool{"gemini-x": true}},
		{"values", values, map[string]bool{"gemini-x": true, "gpt-5": true}},
	} {
		body := []byte(`{"tools":` + c.tools + `,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
		for _, up := range []string{"gemini-x", "gpt-5"} {
			o := gemOpts{clientModel: "g", upModel: up}
			want := translateFor(body, uncached(o), nil)
			if (want.err != "") != c.refused[up] {
				t.Fatalf("%s on %s: refused %q, want refused %v", c.name, up, want.err, c.refused[up])
			}
			if got := translateFor(body, o, nil); !got.same(want) {
				t.Fatalf("%s on %s: with the cache %q, without %q", c.name, up, got.err, want.err)
			}
			if want.err != "" && toolCacheGet(toolCacheKey([]byte(c.tools)), strings.HasPrefix(up, "gemini")) != nil {
				t.Fatalf("%s on %s: refused, yet kept", c.name, up)
			}
		}
	}
}

// A hit is charged what the tools took of the request's schema budgets
// (DESIGN.md 11.13): a responseSchema that only fits in what the tools left
// is refused with the cache as without it, and tools that took more bytes
// than this request may write are translated again and refused, though a
// request with more room kept them.
func TestToolCacheChargesBudget(t *testing.T) {
	o := gemOpts{clientModel: "g", upModel: "gemini-2.5-pro"}
	x := `"contents":[{"role":"user","parts":[{"text":"x"}]}]`
	req := func(tools, gen string) string {
		s := `{` + x
		if tools != "" {
			s += `,"tools":` + tools
		}
		if gen != "" {
			s += `,"generationConfig":` + gen
		}
		return s + `}`
	}
	// check translates body without and with the cache, and reports
	// whether the latter was a hit
	workErr := "400 tool and response schemas are too large"
	check := func(what, body string, refused bool) bool {
		t.Helper()
		want := translateFor([]byte(body), uncached(o), nil)
		if (want.err != "") != refused || refused && !strings.HasPrefix(want.err, workErr) {
			t.Fatalf("%s: refused %q, want refused %v (%s)", what, want.err, refused, workErr)
		}
		hits := toolCache.hits.Load()
		got := translateFor([]byte(body), o, nil)
		if !got.same(want) {
			t.Fatalf("%s: with the cache %q, without %q", what, got.err, want.err)
		}
		return toolCache.hits.Load() > hits
	}
	decl := func(params string) string {
		return `[{"functionDeclarations":[{"name":"f","description":"` + strings.Repeat("d", 2000) + `","parameters":` + params + `}]}]`
	}
	enum := func(n int) string { return `{"type":"string","enum":[` + joinN(`"e"`, n) + `]}` }
	rsUnits := func(rs string) int {
		n, _ := parseONode([]byte(rs), span{0, len(rs)}, 0)
		w := schemaWork{left: 1 << 40, out: 1 << 40}
		cleanSchemaIn(n, false, &w)
		n.bytesIn(&w)
		return 1<<40 - w.left
	}

	// units: a graph over an enum that takes about 90% of gemSchemaWork, and
	// a responseSchema of about 20%
	graph := func(m int) string {
		g := enum(m)
		for range 5 {
			g = `{"items":` + g + `,"anyOf":[{},{}]}`
		}
		return decl(`{"type":"object","properties":{"p":` + g + `}}`)
	}
	units := func(m int) int { u, _ := schemaSpend(t, []byte(req(graph(m), "")), true); return u }
	u1, u2 := units(1000), units(2000) // about linear in m
	m := 1000 + (gemSchemaWork*9/10-u1)*1000/(u2-u1)
	for units(m) > gemSchemaWork*9/10 {
		m -= m / 50
	}
	tools := graph(m)
	used := units(m)
	n := 1000
	for rsUnits(enum(n)) <= gemSchemaWork-used+gemSchemaWork/50 {
		n += n / 4
	}
	rs := `{"responseMimeType":"application/json","responseSchema":` + enum(n) + `}`
	t.Logf("tools take %d units, the responseSchema %d, of %d", used, rsUnits(enum(n)), gemSchemaWork)
	check("the responseSchema alone", req("", rs), false)
	check("the tools", req(tools, ""), false)
	if !check("the tools again", req(tools, ""), false) {
		t.Fatal("the tools again: not a hit")
	}
	if !check("the tools and the responseSchema", req(tools, rs), true) {
		t.Fatal("the tools and the responseSchema: not a hit")
	}

	// bytes: items beside anyOf writes the items into both branches, twice a
	// 1.5 MiB default; room for it with 1 MiB of generationConfig, not without
	big := decl(`{"type":"object","properties":{"p":{"items":{"type":"string","default":"` + strings.Repeat("v", 3<<19) +
		`"},"anyOf":[{},{}]}}}`)
	if _, wrote := schemaSpend(t, []byte(req(big, "")), true); wrote <= len(big)+gemSchemaOutBase {
		t.Fatalf("the tools write %d bytes, within %d: no test", wrote, len(big)+gemSchemaOutBase)
	}
	pad := `{"pad":"` + strings.Repeat("p", 1<<20) + `"}`
	check("the tools with room", req(big, pad), false)
	if !check("the tools with room again", req(big, pad), false) {
		t.Fatal("the tools with room again: not a hit")
	}
	if check("the tools without room", req(big, ""), true) {
		t.Fatal("the tools without room: a hit")
	}
}

// The count of values in tools comes from the cache once a request with
// them passed; the rest is counted after it as before: one more value in
// generationConfig is refused at the limit, one fewer passes.
func TestToolCacheValueCount(t *testing.T) {
	V := gemMaxSchemaValues
	tools := `[{"functionDeclarations":[{"name":"f","parameters":{"default":[` + joinN("0", V-12) + `]}}]}]`
	vc := valueCount{b: []byte(tools), max: 1 << 40}
	vc.schemaValues(span{0, len(tools)}, span{}, span{})
	if vc.n != V-5 {
		t.Fatalf("tools count %d, want %d", vc.n, V-5)
	}
	body := func(members int) []byte {
		var g []string
		for i := range members {
			g = append(g, `"k`+strconv.Itoa(i)+`":0`)
		}
		return []byte(`{"tools":` + tools + `,"generationConfig":{` + strings.Join(g, ",") + `},` +
			`"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
	}
	o := gemOpts{clientModel: "g", upModel: "gemini-x"}
	for _, c := range []struct {
		members int
		refused bool
	}{{5, false}, {5, false}, {6, true}, {4, false}, {6, true}} {
		in := body(c.members)
		want := translateFor(in, uncached(o), nil)
		got := translateFor(in, o, nil)
		if !got.same(want) || (got.err != "") != c.refused || (c.refused && got.err != "400 "+errTooManyValues.msg) {
			t.Fatalf("%d values in generationConfig: with the cache %q, without %q, want refused %v", c.members, got.err, want.err, c.refused)
		}
		toolCache.mu.Lock()
		e := toolCache.m[toolCacheKey([]byte(tools))]
		toolCache.mu.Unlock()
		if e == nil || e.Value.(*toolCacheEntry).values != V-5 {
			t.Fatalf("%d values in generationConfig: the tools' count is not kept", c.members)
		}
	}
}

// toolCacheBody is a small body with tools of one declaration, past
// toolCacheMinTools.
func toolCacheBody(i int) []byte {
	return []byte(`{"tools":[{"functionDeclarations":[{"name":"lru_` + strconv.Itoa(i) + `","description":"` + strings.Repeat("d", 1100) +
		`","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}]}],"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
}

// The tools in use stay while new ones keep coming: what goes is what was
// used least recently, and is counted.
func TestToolCacheLRU(t *testing.T) {
	toolCacheReset()
	t.Cleanup(toolCacheReset)
	o := gemOpts{clientModel: "g", upModel: "gemini-x"}
	hot, cold := toolCacheBody(-1), toolCacheBody(-2)
	translateFor(hot, o, nil)
	translateFor(cold, o, nil)
	ev, hits := toolCache.evictions.Load(), toolCache.hits.Load()
	n := toolCacheMaxEntries + 100
	for i := range n {
		translateFor(toolCacheBody(i), o, nil)
		translateFor(hot, o, nil)
	}
	if got := toolCache.hits.Load() - hits; got != uint64(n) {
		t.Fatalf("the tools in use hit %d of %d times", got, n)
	}
	if got := toolCache.evictions.Load() - ev; got != 102 {
		t.Fatalf("%d evictions, want 102", got)
	}
	misses := toolCache.misses.Load()
	translateFor(cold, o, nil)
	translateFor(toolCacheBody(n-1), o, nil)
	if got := toolCache.misses.Load() - misses; got != 1 {
		t.Fatalf("%d misses: the least recently used tools should have gone, the last ones stayed", got)
	}
	toolCacheCheck(t)
}

// What the entries hold together stays within toolCacheMaxBytes, and an
// entry within toolCacheMaxTools: what would be larger is not kept.
func TestToolCacheBytesBound(t *testing.T) {
	toolCacheReset()
	t.Cleanup(toolCacheReset)
	big := func(n int) *toolDecls {
		return &toolDecls{decls: []toolDecl{{name: "f", end: n}}, schemas: make([]byte, n)}
	}
	ev := toolCache.evictions.Load()
	for i := range 12 {
		toolCachePut(toolCacheKey([]byte{byte(i)}), i%2 == 0, big(3<<20), -1)
		toolCacheCheck(t)
	}
	if toolCache.evictions.Load()-ev < 2 {
		t.Fatalf("36 MiB of entries, %d evicted", toolCache.evictions.Load()-ev)
	}
	k := toolCacheKey([]byte("big"))
	toolCachePut(k, true, big(toolCacheMaxTools), -1)
	if toolCacheGet(k, true) != nil {
		t.Fatal("an entry larger than toolCacheMaxTools was kept")
	}
	k = toolCacheKey([]byte("two slots"))
	toolCachePut(k, false, big(3<<20), -1)
	toolCachePut(k, true, big(3<<20), -1)
	if toolCacheGet(k, false) == nil || toolCacheGet(k, true) != nil {
		t.Fatal("an entry grew past toolCacheMaxTools with its second slot")
	}
	toolCacheCheck(t)
}

// What toolCache counts for its entries is about the heap they hold, so
// toolCacheMaxBytes bounds it: small entries are mostly the entry, its list
// element, its share of the map and the toolDecls, large ones their schemas.
func TestToolCacheBytesAccounted(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	t.Cleanup(toolCacheReset)
	heap := func() uint64 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	o := gemOpts{clientModel: "g", upModel: "gemini-x"}
	for _, c := range []struct {
		name   string
		bodies [][]byte
	}{
		{"1024 small", func() (b [][]byte) {
			for i := range toolCacheMaxEntries {
				b = append(b, toolCacheBody(20000+i))
			}
			return b
		}()},
		{"16 of 20 realistic tools", func() (b [][]byte) {
			for i := range 16 {
				b = append(b, []byte(`{"tools":`+realisticTools(rand.New(rand.NewSource(int64(i))), 20)+
					`,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`))
			}
			return b
		}()},
	} {
		toolCacheReset()
		dst := make([]byte, 0, 1<<20)
		before := heap()
		for _, b := range c.bodies {
			if _, _, err := translateGemini(b, dst[:0], o); err != nil {
				t.Fatal(err.msg)
			}
		}
		held := heap()
		toolCache.mu.Lock()
		accounted, n := toolCache.bytes, toolCache.lru.Len()
		toolCache.mu.Unlock()
		toolCacheReset()
		freed := held - heap()
		runtime.KeepAlive(c.bodies)
		runtime.KeepAlive(dst)
		ratio := float64(accounted) / float64(freed)
		t.Logf("%s: %d entries, %d bytes accounted, %d held (%d over the start), %.2f", c.name, n, accounted, freed, held-before, ratio)
		if n != len(c.bodies) || ratio < 0.9 || ratio > 1.25 {
			t.Errorf("%s: %d entries account for %d bytes, hold %d", c.name, n, accounted, freed)
		}
	}
}

// Hits, misses, inserts and evictions from several goroutines at once (run
// with -race): every translation is the one without the cache, and the
// bookkeeping holds.
func TestToolCacheConcurrent(t *testing.T) {
	toolCacheReset()
	t.Cleanup(toolCacheReset)
	const workers = 4
	distinct := toolCacheMaxEntries + 64
	opts := [2]gemOpts{{clientModel: "g", upModel: "gpt-5"}, {clientModel: "g", upModel: "gemini-x"}}
	want := make([][2]gemTranslation, distinct)
	for i := range want {
		for f := range 2 {
			want[i][f] = translateFor(toolCacheBody(10000+i), uncached(opts[f]), nil)
		}
	}
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range distinct {
				i, f := (k*7+w*131)%distinct, (k+w)%2
				if k%3 == 0 {
					i = w % 8 // a few in use by all
				}
				if got := translateFor(toolCacheBody(10000+i), opts[f], nil); !got.same(want[i][f]) {
					t.Errorf("worker %d: tools %d on %s differ", w, i, opts[f].upModel)
					return
				}
			}
		}()
	}
	wg.Wait()
	toolCacheCheck(t)
}

// Events a translation logs are logged on every request, hits included.
func TestToolCacheLogsPerRequest(t *testing.T) {
	t.Cleanup(toolCacheReset) // the entry is changed
	logs := captureLogs(t)
	o := gemOpts{clientModel: "g", upModel: "gemini-x"}
	body := toolCacheBody(-3)
	translateFor(body, o, nil)
	// as a schema whose cleaning did not converge would have left it (no
	// schema is known to do that)
	g, _ := readGemini(body)
	key := toolCacheKey(body[g.m[gkTools].value.start:g.m[gkTools].value.end])
	// nothing under the lock may fail: the cleanup takes it again
	var kept *toolDecls
	toolCache.mu.Lock()
	if el := toolCache.m[key]; el != nil {
		if e, ok := el.Value.(*toolCacheEntry); ok && e.decls[1] != nil {
			d := *e.decls[1]
			d.unconverged = []string{"lru_-3"}
			e.decls[1], kept = &d, &d
		}
	}
	toolCache.mu.Unlock()
	if kept == nil {
		t.Fatal("the translation was not kept: no test")
	}
	logs()
	hits := toolCache.hits.Load()
	translateFor(body, o, nil)
	if toolCache.hits.Load() != hits+1 || !strings.Contains(logs(), `event="schema cleaning did not converge" function=lru_-3`) {
		t.Fatal("a hit did not log what the translation logged")
	}
}

// Through the server: the second request with the same tools is a hit,
// goes upstream as the first, and /stats counts it.
func TestToolCacheServed(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	body := string(toolCacheBody(int(time.Now().UnixNano() % 1e9))) // not kept by an earlier run
	hits := toolCache.hits.Load()
	for range 2 {
		if resp, out := gdo(t, h, "/v1beta/models/gemini-x:generateContent", body, nil); resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
	}
	reqs := h.f.requests("/chat/completions")
	if len(reqs) != 2 || string(reqs[0].body) != string(reqs[1].body) || toolCache.hits.Load() != hits+1 {
		t.Fatalf("%d requests upstream, same %v, %d hits", len(reqs), len(reqs) == 2 && string(reqs[0].body) == string(reqs[1].body),
			toolCache.hits.Load()-hits)
	}
	resp, err := http.Get(h.srv.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st struct {
		Cache map[string]uint64 `json:"tool_schema_cache"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"hits", "misses", "evictions", "entries", "bytes"} {
		if _, ok := st.Cache[k]; !ok {
			t.Errorf("/stats tool_schema_cache has no %s: %v", k, st.Cache)
		}
	}
	if st.Cache["hits"] < hits+1 || st.Cache["entries"] == 0 || st.Cache["bytes"] == 0 {
		t.Fatalf("/stats tool_schema_cache %v", st.Cache)
	}
}
