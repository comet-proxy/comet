package main

// scanTopMarks against the two passes it replaces (scanTopEnds, then
// scanMarks), and scanRequest against prevScanRequest (topmarks_ref_test.go).
// Every member, every array end, every marker group and every field of
// reqInfo must be the same, on malformed bodies too.

import (
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const topWalk = 1<<kMessages | 1<<kInput

// wantsNoAttach: every want scanTopMarks takes.
var wantsNoAttach = func() []markSet {
	var ws []markSet
	for w := markSet(0); w <= mkAll; w++ {
		if w&mkAttach == 0 {
			ws = append(ws, w)
		}
	}
	return ws
}()

// wantsFew: for large bodies, each group alone, all of them, and the sets
// the proxy asks for.
var wantsFew = []markSet{0, mkImageURL, mkInputImage, mkTypeImage, mkParts, mkToolResult,
	mkImageURL | mkParts, mkTypeImage | mkToolResult, mkAll &^ mkAttach, mkFile, mkTypeImage | mkFile}

// wantsReq: ri.want for scanRequest: the sets of wantsFew, and with the
// attachment group, which takes the old way.
var wantsReq = append(append([]markSet(nil), wantsFew...), mkAttach, mkParts|mkAttach, mkAttach|mkFile, mkParts|mkAttach|mkFile, mkAll)

// wantsAll: every ri.want.
var wantsAll = func() []markSet {
	var ws []markSet
	for w := markSet(0); w <= mkAll; w++ {
		ws = append(ws, w)
	}
	return ws
}()

// checkTopMarks compares, on b, scanTopMarks for each of tops with
// scanTopEnds and scanMarks, and scanRequest with prevScanRequest on every
// endpoint for each ri.want in reqs, with the marker pass not yet run and
// (when pre) already run.
func checkTopMarks(t testing.TB, b []byte, tops, reqs []markSet, hdrs []string, pre bool) bool {
	t.Helper()
	var rm [kCount]member
	var rends [kCount]arrEnds
	rok := scanTopEnds(b, rm[:], rends[:], topWalk, topKeys[:]...)
	for _, want := range tops {
		var m [kCount]member
		var ends [kCount]arrEnds
		got, ok := scanTopMarks(b, m[:], ends[:], topWalk, want, topKeys[:]...)
		if ok != rok || m != rm || ends != rends {
			t.Errorf("scanTopMarks(%q, %06b):\n got %v %v %v\nwant %v %v %v", clipBytes(b), want, ok, m, ends, rok, rm, rends)
			return false
		}
		var ref markSet
		if ok {
			ref = scanMarks(b, want)
		}
		if got != ref {
			t.Errorf("scanTopMarks(%q, %06b) marks %06b, scanMarks says %06b (scan ok %v)", clipBytes(b), want, got, ref, ok)
			return false
		}
	}
	// another key list: a repeated key, two arrays to walk
	if len(tops) > 0 {
		want := tops[len(tops)-1]
		var s, rs [3]member
		var e, re [3]arrEnds
		keys := []string{"messages", "input", "messages"}
		got, ok := scanTopMarks(b, s[:], e[:], 0b111, want, keys...)
		rok := scanTopEnds(b, rs[:], re[:], 0b111, keys...)
		if ok != rok || s != rs || e != re || (ok && got != scanMarks(b, want)) || (!ok && got != 0) {
			t.Errorf("scanTopMarks(%q, %06b, repeated key): got %v %v %v %06b, want %v %v %v", clipBytes(b), want, ok, s, e, got, rok, rs, re)
			return false
		}
	}
	presets := []bool{false}
	if pre {
		presets = append(presets, true)
	}
	for _, ep := range scanEndpoints {
		for _, hdr := range hdrs {
			for _, w := range reqs {
				for _, p := range presets {
					ri := reqInfo{ep: ep, want: w}
					if p { // a marker pass already ran (the attachment gate): its result stands
						ri.marks, ri.marked = w&^mkToolResult, true
					}
					rri := ri
					err, rerr := scanRequest(b, &ri, hdr), prevScanRequest(b, &rri, hdr)
					if err != rerr || !reflect.DeepEqual(ri, rri) {
						t.Errorf("scanRequest ep %d want %06b preset %v hdr %q on %q:\n got %v %+v\nwant %v %+v", ep, w, p, hdr, clipBytes(b), err, ri, rerr, rri)
						return false
					}
				}
			}
		}
	}
	return true
}

// The prefilter of markWalk: wherever markNext says no, marksAt finds no
// wanted group, whatever follows. markNext looks only at the two bytes after
// the quote, so it is enough that each needle's own two bytes pass for its
// group; and, checked outright, every pair of bytes followed by the rest of
// every needle.
func TestMarkNextExact(t *testing.T) {
	t.Parallel()
	var tails []string
	for _, nd := range allNeedles {
		if len(nd) > 3 && nd[0] == '"' {
			tails = append(tails, nd[3:])
			// the needle's own two bytes must pass for its group
			g := scanMarks([]byte(nd), mkAll&^mkAttach)
			if g == 0 || !markNext([]byte(nd), 0, leadOf(g)) {
				t.Errorf("needle %q (groups %06b) does not pass markNext", nd, g)
			}
		}
	}
	buf := make([]byte, 0, 64)
	for c := 0; c < 1<<16; c++ {
		for _, tail := range tails {
			buf = append(append(buf[:0], '"', byte(c>>8), byte(c)), tail...)
			found := marksAt(buf, 0)
			for _, want := range wantsNoAttach {
				if found&want != 0 && !markNext(buf, 0, leadOf(want)) {
					t.Fatalf("markNext skips %q, where marksAt finds %06b of %06b", buf, found&want, want)
				}
			}
		}
	}
}

// topTemplates put a piece of text in each place of a request body that the
// two scans treat differently: a key, a string value, a scalar, an array
// element (walked or read again), inside nested containers, after the
// closing brace, before the opening one.
var topTemplates = []string{
	`{%s:1}`, `{%s}`, `{"a":%s}`, `{"a":%s,"b":2}`, `{"a" : %s }`, `{"model":"m","messages":[%s]}`,
	`{"messages":[1,%s,2]}`, `{"messages":[{"type":%s}]}`, `{"input":[{"role":"user","content":[%s]}]}`,
	`{"messages":[{"role":"user","content":[{"type":"text","text":%s}]}]}`, `{"tools":[[%s]]}`,
	`{"a":x%s}`, `{"a":x%s,"b":1}`, `{"messages":[x%s]}`, `{"messages":["x"%s"]"]}`, `{"messages":[1,[%s]]}`,
	`{"a":1}%s`, `{"a":1} %s`, `{}%s`, `{"messages":[]}%s"`, `%s{"a":1}`, `{"a":"%s"}`, `{"a":"x%sx"}`,
	`{"messages":["%s"]}`, `{"messages":[{"content":"%s"}],"model":"m"}`, `{"input":"%s"}`,
}

// topPieces: the needles, cut, split by escapes and bent, escaped as inside
// a JSON string or not.
func topPieces() []string {
	var ps []string
	for _, nd := range allNeedles {
		esc := strings.ReplaceAll(strings.ReplaceAll(nd, `\`, `\\`), `"`, `\"`)
		ps = append(ps, nd, esc, nd[:len(nd)-1], nd[1:], nd+nd, nd[:len(nd)/2]+`\"`+nd[len(nd)/2:], nd[:len(nd)/2]+`\\`+nd[len(nd)/2:])
	}
	return append(ps, `"type":  "image"`, `"type" : "image"`, `"type":"type": "file"`, `""image_url""`, `"image_url\"`,
		`"type":"image","type": "file"`, `"x"type":"image"`, `"\"type\":\"image\""`, `tru"e`, `"`, `""`, `\`, ``)
}

func TestTopMarksPlacement(t *testing.T) {
	t.Parallel()
	n := 0
	var rs raceSample
	for _, tpl := range topTemplates {
		for _, p := range topPieces() {
			if !rs.keep() {
				continue
			}
			b := []byte(strings.ReplaceAll(tpl, "%s", p))
			if !checkTopMarks(t, b, wantsNoAttach, wantsReq, []string{""}, true) {
				return
			}
			n++
			for cut := len(b) - 1; cut >= 0 && cut >= len(b)-6; cut-- {
				if !checkTopMarks(t, b[:cut], wantsFew, wantsFew[:4], []string{""}, false) {
					return
				}
				n++
			}
		}
	}
	// the array cases of scanends_test.go, with the markers in place of their strings
	for _, a := range scanEdgeArrays {
		for _, r := range []*strings.Replacer{
			strings.NewReplacer(),
			strings.NewReplacer(`"role"`, `"type"`, `"user"`, `"image"`),
			strings.NewReplacer(`"role"`, `"tool_result"`, `"a`, `"image_url`, `a"`, `x"input_audio"`),
			strings.NewReplacer(`"role":"user"`, `"type": "file"`, `1`, `x"video_url"`),
		} {
			a := r.Replace(a)
			for _, f := range []string{`{"model":"m","messages":%s}`, `{"input":%s,"model":"m"}`, `{"messages":%s}"image_url"`, `{"input":"text","input":%s}`, `{"messages":%s`} {
				if !rs.keep() {
					continue
				}
				b := []byte(strings.ReplaceAll(f, "%s", a))
				if !checkTopMarks(t, b, wantsNoAttach, wantsFew, []string{""}, false) {
					return
				}
				n++
			}
		}
	}
	t.Logf("%d bodies", n)
}

// randTopValue returns a random JSON value, well formed or not, built from
// the marker tokens.
func randTopValue(r *rand.Rand, depth int) string {
	switch k := r.Intn(12); {
	case k < 4:
		return randTopString(r)
	case k < 5:
		return []string{`1`, `-2.5e3`, `true`, `null`, `x`, `tru"e`, `x"image_url"`, `a"type":"image"`, `0"`, `"image"`, `"file"`, `"text"`, `"image_url"`}[r.Intn(13)]
	case k < 8 && depth < 4:
		var sb strings.Builder
		sb.WriteString("{")
		for n := r.Intn(4); n > 0; n-- {
			sb.WriteString(randTopKey(r) + randWS(r) + ":" + randWS(r) + randTopValue(r, depth+1))
			if n > 1 || r.Intn(8) == 0 {
				sb.WriteString(randSep(r))
			}
		}
		if r.Intn(10) > 0 {
			sb.WriteString("}")
		}
		return sb.String()
	case k < 11 && depth < 4:
		var sb strings.Builder
		sb.WriteString("[" + randWS(r))
		for n := r.Intn(4); n > 0; n-- {
			sb.WriteString(randTopValue(r, depth+1))
			if n > 1 || r.Intn(8) == 0 {
				sb.WriteString(randSep(r))
			}
		}
		if r.Intn(10) > 0 {
			sb.WriteString(randWS(r) + "]")
		}
		return sb.String()
	}
	return randTopString(r)
}

var topKeyPool = append(append([]string(nil), topKeys[:]...), "type", "image_url", "input_image", "input_audio", "audio_url", "video_url", "tool_result",
	"content", "role", "text", "file", "image", "x", "", `ty\"pe`, `image_url\\`)

func randTopKey(r *rand.Rand) string {
	if r.Intn(10) == 0 {
		return randTopString(r)
	}
	return `"` + topKeyPool[r.Intn(len(topKeyPool))] + `"`
}

// randTopString: a string of marker tokens, escaped as JSON wants them, or
// now and then not (a raw quote ends the string early).
func randTopString(r *rand.Rand) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for n := r.Intn(5); n > 0; n-- {
		tok := markTokens[r.Intn(len(markTokens))]
		if r.Intn(8) > 0 {
			tok = strings.ReplaceAll(strings.ReplaceAll(tok, `\`, `\\`), `"`, `\"`)
		}
		sb.WriteString(tok)
	}
	sb.WriteByte('"')
	return sb.String()
}

func randWS(r *rand.Rand) string { return []string{"", "", "", " ", "\n", "  "}[r.Intn(6)] }

func randSep(r *rand.Rand) string {
	return []string{",", ",", ",", ", ", ",\n", ",,", " ", ""}[r.Intn(8)]
}

// randTopBody builds a request body: a top-level object of random members,
// maybe unclosed, maybe followed by more bytes, maybe cut short.
func randTopBody(r *rand.Rand) []byte {
	var sb strings.Builder
	sb.WriteString(randWS(r) + "{" + randWS(r))
	for n := r.Intn(5); n > 0; n-- {
		key := randTopKey(r)
		val := randTopValue(r, 0)
		if (key == `"messages"` || key == `"input"`) && r.Intn(2) == 0 {
			val = "[" + randTopValue(r, 1) + randSep(r) + randTopValue(r, 1) + "]"
		}
		sb.WriteString(key + randWS(r) + ":" + randWS(r) + val)
		if n > 1 {
			sb.WriteString(randSep(r))
		}
	}
	if r.Intn(8) > 0 {
		sb.WriteString(randWS(r) + "}")
	}
	if r.Intn(4) == 0 {
		sb.WriteString([]string{"\n", " ", `"image_url"`, `"type":"image"`, `x"`, `"`, `"input_audio"`, `}"tool_result"`}[r.Intn(8)])
		sb.Write(randomMarkBody(r, 3))
	}
	b := []byte(sb.String())
	if r.Intn(10) == 0 {
		b = b[:r.Intn(len(b)+1)]
	}
	return b
}

func TestTopMarksRandom(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261209))
	n := rounds(50000)
	ok, marked := 0, 0
	for i := 0; i < n; i++ {
		var b []byte
		switch i % 5 {
		case 0, 1, 2:
			b = randTopBody(r)
		case 3: // the generator of scanends_test.go
			b = randScanBody(r)
		default: // marker soup inside a message, as a scalar, or after the body
			soup := string(randomMarkBody(r, 1+r.Intn(12)))
			b = []byte([]string{
				`{"model":"m","messages":[{"role":"user","content":"` + soup + `"}]}`,
				`{"model":"m","messages":[{"role":"user","content":"` + strings.ReplaceAll(strings.ReplaceAll(soup, `\`, `\\`), `"`, `\"`) + `"}]}`,
				`{"a":` + soup + `}`, `{"input":[` + soup + `]}`, `{"model":"m"}` + soup, soup,
			}[r.Intn(6)])
		}
		reqs := []markSet{markSet(r.Intn(int(mkAll) + 1)), wantsNoAttach[r.Intn(len(wantsNoAttach))]}
		if !checkTopMarks(t, b, wantsNoAttach, reqs, []string{[]string{"", "sess-1"}[i%2]}, i%4 == 0) {
			return
		}
		var m [kCount]member
		var ends [kCount]arrEnds
		if g, k := scanTopMarks(b, m[:], ends[:], topWalk, mkAll&^mkAttach, topKeys[:]...); k {
			ok++
			if g != 0 {
				marked++
			}
		}
	}
	// the generator must keep producing bodies the scan accepts, with markers in them
	if ok < n/4 || marked < n/20 {
		t.Fatalf("of %d bodies %d scan and %d of those have markers: the generator has drifted", n, ok, marked)
	}
	t.Logf("%d bodies, %d scan, %d with markers", n, ok, marked)
}

// TestTopMarksRealBodies: bodies shaped like real traffic (markers_bench_test.go),
// clean, with each needle dropped in at the start, the end and at random,
// cut one byte short of it, and with a byte inserted, deleted or replaced.
func TestTopMarksRealBodies(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(13))
	const special = "[]{},\"\\: x1"
	mut := rounds(200)
	bodies := realBodies(24 << 10)
	for bi, c := range bodies {
		if !checkTopMarks(t, c.body, wantsNoAttach, wantsAll, []string{"", "sess-1"}, true) {
			return
		}
		for i, nd := range slices.Concat(allNeedles, []string{`"type": "image"`, `\"image_url\"`}) {
			if !raceSpread(i, bi, len(bodies)) {
				continue
			}
			for _, at := range []int{1, len(c.body) - 2, len(c.body), r.Intn(len(c.body)), r.Intn(len(c.body))} {
				b := append(append(append([]byte(nil), c.body[:at]...), nd...), c.body[at:]...)
				if !checkTopMarks(t, b, wantsFew, wantsFew, []string{""}, false) ||
					!checkTopMarks(t, b[:at+len(nd)-1], wantsFew, wantsFew[:3], []string{""}, false) {
					return
				}
			}
		}
		for i := 0; i < mut; i++ {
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
			if !checkTopMarks(t, b, wantsFew, wantsFew[:3], []string{""}, false) {
				return
			}
		}
	}
	if testing.Short() || raceEnabled {
		return
	}
	// the very bodies of BenchmarkScanRequestReal
	for _, c := range realBodies(5 << 20) {
		if !checkTopMarks(t, c.body, wantsFew[6:], []markSet{0}, []string{""}, false) {
			return
		}
	}
}

func FuzzScanTopMarks(f *testing.F) {
	for i, tpl := range topTemplates {
		ps := topPieces()
		f.Add([]byte(strings.ReplaceAll(tpl, "%s", ps[(i*7)%len(ps)])), byte(i), i%2 == 0)
	}
	r := rand.New(rand.NewSource(17))
	for i := 0; i < 40; i++ {
		f.Add(randTopBody(r), byte(r.Intn(64)), i%3 == 0)
	}
	for _, c := range realBodies(2 << 10) {
		f.Add(c.body, byte(mkParts), false)
	}
	f.Fuzz(func(t *testing.T, b []byte, want byte, pre bool) {
		checkTopMarks(t, b, wantsNoAttach, []markSet{markSet(want) & mkAll}, []string{"", "sess-1"}, pre)
	})
}
