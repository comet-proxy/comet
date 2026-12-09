package main

// scanTopEnds and scanRequest against the code they replaced (scanref_test.go):
// scanTop followed by arrayEnds for the session key and for initiator. The
// results must be identical on every input, malformed ones included.

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

var scanEndpoints = []endpoint{epChat, epResponses, epMessages, epEmbeddings, epCount, epGemini, epGeminiCount}

// checkScanEquiv compares new and old on b; it reports through t and returns
// false on the first difference.
func checkScanEquiv(t testing.TB, b []byte) bool {
	t.Helper()
	// the top-level scan with the keys scanRequest uses
	var m, rm [kCount]member
	var ends [kCount]arrEnds
	ok := scanTopEnds(b, m[:], ends[:], 1<<kMessages|1<<kInput, topKeys[:]...)
	rok := refScanTop(b, rm[:], topKeys[:]...)
	if ok != rok || (ok && m != rm) {
		t.Errorf("scanTopEnds %q:\n got %v %v\nwant %v %v", b, ok, m, rok, rm)
		return false
	}
	if ok {
		for k := range ends {
			var want arrEnds
			if k == kMessages || k == kInput {
				want.first, want.last, want.n = refArrayEnds(b, rm[k].value)
			}
			if ends[k] != want {
				t.Errorf("ends[%s] of %q:\n got %+v\nwant %+v", topKeys[k], b, ends[k], want)
				return false
			}
		}
	}
	// plain scanTop, and repeated wanted keys
	var s, rs [3]member
	var e3 [3]arrEnds
	if a, r := scanTop(b, s[:], "messages", "input", "model"), refScanTop(b, rs[:], "messages", "input", "model"); a != r || s != rs {
		t.Errorf("scanTop %q: got %v %v, want %v %v", b, a, s, r, rs)
		return false
	}
	if a, r := scanTopEnds(b, s[:], e3[:], 0b101, "messages", "input", "messages"), refScanTop(b, rs[:], "messages", "input", "messages"); a != r || s != rs {
		t.Errorf("scanTopEnds (repeated key) %q: got %v %v, want %v %v", b, a, s, r, rs)
		return false
	} else if a {
		f, l, n := refArrayEnds(b, rs[0].value)
		want := arrEnds{f, l, n}
		if e3[0] != want || e3[2] != want || e3[1] != (arrEnds{}) {
			t.Errorf("scanTopEnds (repeated key) %q: ends %+v, want %+v twice", b, e3, want)
			return false
		}
	}
	// fieldsOf against field, one key at a time, on the body and on the ends
	// of its arrays
	objs := []span{{0, len(b)}}
	for _, k := range [2]int{kMessages, kInput} {
		f, l, _ := refArrayEnds(b, rm[k].value)
		objs = append(objs, f, l, rm[k].value)
	}
	for _, sp := range objs {
		var fm [4]member
		keys := [4]string{"role", "content", "type", "role"}
		fieldsOf(b, sp, fm[:], keys[:]...)
		for k, key := range keys {
			if want := refField(b, sp, key); fm[k].value != want {
				t.Errorf("fieldsOf(%q, %v)[%q] = %v, want %v", b, sp, key, fm[k].value, want)
				return false
			}
		}
	}
	// the whole of scanRequest, per endpoint
	for _, ep := range scanEndpoints {
		for _, hdr := range [2]string{"", "sess-1"} {
			ri, rri := reqInfo{ep: ep, want: mkParts | mkAttach}, reqInfo{ep: ep, want: mkParts | mkAttach}
			err, rerr := scanRequest(b, &ri, hdr), refScanRequest(b, &rri, hdr)
			if err != rerr || !reflect.DeepEqual(ri, rri) {
				t.Errorf("scanRequest ep %d hdr %q on %q:\n got %v %+v\nwant %v %+v", ep, hdr, b, err, ri, rerr, rri)
				return false
			}
		}
	}
	return true
}

// nested returns an array element nested d levels deep.
func nested(d int) string {
	return strings.Repeat(`[`, d-1) + `{"role":"user"}` + strings.Repeat(`]`, d-1)
}

var scanEdgeArrays = []string{
	`[]`, `[ ]`, `[`, `[ `, `[,]`, `[,,]`, `[,1]`, `[1,]`, `[1,,2]`, `[1 2]`, `[1}`, `[1,2}`, `[}`, `[{]`, `[{}`, `[{}]]`,
	`[{"role":"user"}]`, `[{"role":"user"},{"role":"assistant"}]`, `[{"role":"user"} {"role":"tool"}]`,
	`[{"role":"user"},]`, `[{"role":"user"},,{"role":"tool"}]`, `[{"role":"user"}}`, `[{"role":"user"]`,
	`[{"role":"user"`, `[{"role":"use`, `[{"role":"user"},{"role":`, `["a"]`, `["a\"]`, `["a\\"]`, `["a\\\"",1]`,
	`[a"b]`, `[a"b"]`, `[a"],"x":"y"]`, `[tru"e]`, `[1[2]]`, `[1{]`, `[x{"role":"user"}]`, `[1:2]`, `[null,true,false]`,
	`[1,"a",{"role":"assistant"},[2]]`, `[[]]`, `[[1,2],[3]]`, `[{"role":"user","content":[{"type":"tool_result"}]}]`,
	`[{"role":"user","type":"message"}]`, `[{"type":"function_call_output","role":"user"}]`, `[{"role":"user"},` + "\n\t" + `{"role":"tool"} ]`,
	"[\n{\"role\":\"user\"}\r\n]", `[{"role":"user"},"]`, `[{"role":"user"},"\"]`, `[]]`, `[[]`,
	`[` + nested(254) + `]`, `[` + nested(255) + `]`, `[` + nested(256) + `]`, `[` + nested(257) + `]`,
	`[1,` + nested(255) + `]`, `[` + nested(256) + `,1]`, `[{"role":"user"},` + nested(256) + `]`,
}

func TestScanEndsEdgeCases(t *testing.T) {
	t.Parallel()
	for _, a := range scanEdgeArrays {
		for _, f := range []string{
			`{"model":"m","messages":%s}`,
			`{"model":"m","messages":%s,"stream":true}`,
			`{"messages":%s}`,
			`{"input":%s,"model":"m"}`,
			`{"model":"m","input":%s}`,
			`{"messages":[{"role":"tool"}],"messages":%s}`,
			`{"messages":%s,"messages":"text"}`,
			`{"messages":%s,"messages":{"role":"user"}}`,
			`{"input":"text","input":%s}`,
			`{"input":%s,"input":"text"}`,
			`{"messages":%s,"input":[{"role":"user"}]}`,
			`{"input":%s,"messages":%s}`,
			`{"system":"s","metadata":{"user_id":"u"},"messages":%s}`,
			`{"prompt_cache_key":"k","messages":%s}`,
			`{"stop":"x","tool_choice":"auto","messages":%s}`,
			`{"messages" : %s , "model" : "m" }`,
			`{"messages":%s`,
			`{"messages":%s,`,
			`{"messages":%s}x`,
		} {
			b := []byte(strings.ReplaceAll(f, "%s", a))
			if !checkScanEquiv(t, b) {
				return
			}
			for cut := len(b) - 1; cut >= 0 && cut >= len(b)-8; cut-- {
				if !checkScanEquiv(t, b[:cut]) {
					return
				}
			}
		}
	}
	// the cases the element walk must hand back to bracket counting
	for _, a := range []string{`[,,]`, `[1}`, `[a"b]`, `[1[2]]`, `[` + nested(256) + `]`, `[{"role":"user"},` + "\n"} {
		b := []byte(`{"messages":` + a + `}`)
		if _, _, ok := walkArray(b, len(`{"messages":`)); ok {
			t.Errorf("walkArray vouched for %q", a)
		}
	}
}

var scanFragments = []string{
	`{"role":"user","content":"hi"}`, `{"role":"assistant","content":null}`, `{"role":"user","type":"message"}`,
	`{"role":"user","content":[{"type":"tool_result","content":"x"}]}`, `{"type":"function_call_output","output":"o"}`,
	`{"role":"tool"}`, `{"role":"us\u0065r"}`, `"s"`, `"a\"b"`, `"\\"`, `1`, `-2.5e3`, `true`, `null`, `x`, `a"b`,
	`[`, `]`, `{`, `}`, `,`, `, `, ` `, "\n", `"`, `\`, `\\`, `:`, `[1,2]`, `{}`, `[]`, `"role"`, `"user"`,
}

var scanTailKeys = []string{`"model":"m"`, `"stream":true`, `"system":"be brief"`, `"metadata":{"user_id":"u1"}`,
	`"prompt_cache_key":"k"`, `"stop":"\n"`, `"tool_choice":"auto"`, `"tools":[]`, `"n":2`, `"max_tokens":10`, `"input":"text"`, `"x":[1,{"a":"]"}]`}

// randScanBody builds a top-level object whose messages / input value is an
// array made of random fragments, well formed or not.
func randScanBody(r *rand.Rand) []byte {
	var sb strings.Builder
	sb.WriteString("{")
	members := 1 + r.Intn(4)
	for i := 0; i < members; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		if r.Intn(3) == 0 {
			sb.WriteString(scanTailKeys[r.Intn(len(scanTailKeys))])
			continue
		}
		if r.Intn(2) == 0 {
			sb.WriteString(`"messages":`)
		} else {
			sb.WriteString(`"input":`)
		}
		sb.WriteString("[")
		for n := r.Intn(8); n > 0; n-- {
			sb.WriteString(scanFragments[r.Intn(len(scanFragments))])
			if r.Intn(3) > 0 {
				sb.WriteString(",")
			}
		}
		if r.Intn(6) > 0 {
			sb.WriteString("]")
		}
	}
	if r.Intn(8) > 0 {
		sb.WriteString("}")
	}
	b := []byte(sb.String())
	if r.Intn(10) == 0 {
		b = b[:r.Intn(len(b)+1)]
	}
	return b
}

func TestScanEndsRandom(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(7))
	n := rounds(60000)
	for i := 0; i < n; i++ {
		if !checkScanEquiv(t, randScanBody(r)) {
			return
		}
	}
}

// TestScanEndsRealBodies: request bodies shaped like real traffic, as they
// are and with a byte inserted, deleted or replaced at random positions.
func TestScanEndsRealBodies(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(11))
	const special = "[]{},\"\\: x1"
	for _, c := range realBodies(24 << 10) {
		if !checkScanEquiv(t, c.body) {
			return
		}
		for i := 0; i < rounds(300); i++ {
			b := append([]byte(nil), c.body...)
			p := r.Intn(len(b))
			switch r.Intn(3) {
			case 0:
				b[p] = special[r.Intn(len(special))]
			case 1:
				b = append(b[:p], b[p+1:]...)
			default:
				b = append(b[:p], append([]byte{special[r.Intn(len(special))]}, b[p:]...)...)
			}
			if !checkScanEquiv(t, b) {
				return
			}
		}
	}
}

func FuzzScanRequestEnds(f *testing.F) {
	for _, a := range scanEdgeArrays[:40] {
		f.Add([]byte(`{"model":"m","messages":` + a + `}`))
		f.Add([]byte(`{"input":` + a + `,"model":"m"}`))
	}
	r := rand.New(rand.NewSource(3))
	for i := 0; i < 50; i++ {
		f.Add(randScanBody(r))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		checkScanEquiv(t, b)
	})
}
