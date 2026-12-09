package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("invalid JSON %q: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("invalid JSON %q: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func cloneEdits(e []edit) []edit { return append([]edit(nil), e...) }

// paddedCopy is what editInPlace must produce: applyEdits with each rep
// shorter than its span padded with spaces to the span's length.
func paddedCopy(body []byte, edits []edit) []byte {
	pe := cloneEdits(edits)
	for i, e := range pe {
		if n := e.end - e.start; len(e.rep) < n {
			pe[i].rep = append(append([]byte(nil), e.rep...), bytes.Repeat([]byte(" "), n-len(e.rep))...)
		}
	}
	return applyEdits(body, pe, nil)
}

// inPlace runs editInPlace on body placed room bytes into a buffer whose
// headroom holds '~'. It returns the body after the call, the whole buffer,
// and the edits as editInPlace left them.
func inPlace(body string, room int, edits []edit) (out, buf []byte, ed []edit, ok bool) {
	buf = append(bytes.Repeat([]byte("~"), room), body...)
	ed = cloneEdits(edits)
	start, ok := editInPlace(buf, room, ed)
	if ok {
		out = buf[start:]
	}
	return out, buf, ed, ok
}

func TestEditInPlace(t *testing.T) {
	body := `{"model":"claude-sonnet-4-5-20250929","tool_choice":"auto","messages":[],"stop":"x"}`
	b := []byte(body)
	var m [3]member
	if !scanTop(b, m[:], "model", "tool_choice", "stop") {
		t.Fatal("scan")
	}
	rename := edit{span: m[0].value, rep: quoteJSON("claude-sonnet-4.5")}
	del := deleteMember(b, m[1])
	stop := edit{span: m[2].value, rep: []byte(`["x"]`)}
	key, _ := cacheKeyEdit(b, 0x0123456789abcdef)
	const k = `"prompt_cache_key":"comet-0123456789abcdef",`
	for _, c := range []struct {
		name  string
		room  int
		edits []edit
		want  string // "" when editInPlace must refuse
	}{
		{"rename", 0, []edit{rename}, `{"model":"claude-sonnet-4.5"         ,"tool_choice":"auto","messages":[],"stop":"x"}`},
		{"same length", 0, []edit{{span: m[0].value, rep: quoteJSON("claude-sonnet-4-5-2025092X")}}, `{"model":"claude-sonnet-4-5-2025092X","tool_choice":"auto","messages":[],"stop":"x"}`},
		{"rename and delete, unsorted", 0, []edit{del, rename}, `{"model":"claude-sonnet-4.5"         ,                     "messages":[],"stop":"x"}`},
		{"insertion, no room", 0, []edit{key}, ""},
		{"insertion, too little room", len(k) - 1, []edit{key}, ""},
		{"insertion", len(k), []edit{key}, `{` + k + `"model":"claude-sonnet-4-5-20250929","tool_choice":"auto","messages":[],"stop":"x"}`},
		{"insertion with room to spare", 64, []edit{key}, `{` + k + `"model":"claude-sonnet-4-5-20250929","tool_choice":"auto","messages":[],"stop":"x"}`},
		{"insertion and rename", 64, []edit{rename, key}, `{` + k + `"model":"claude-sonnet-4.5"         ,"tool_choice":"auto","messages":[],"stop":"x"}`},
		{"growth at the end", 64, []edit{stop, rename}, `{"model":"claude-sonnet-4.5"         ,"tool_choice":"auto","messages":[],"stop":["x"]}`},
		{"all four", 64, []edit{stop, del, key, rename}, `{` + k + `"model":"claude-sonnet-4.5"         ,                     "messages":[],"stop":["x"]}`},
		{"longer, no room", 0, []edit{{span: m[0].value, rep: quoteJSON("claude-sonnet-4-5-20250929-and-more")}}, ""},
		{"overlap", 64, []edit{rename, {span: span{m[0].value.start + 1, m[0].value.end + 2}, rep: nil}}, ""},
		{"outside", 64, []edit{{span: span{len(body) - 1, len(body) + 1}, rep: nil}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, buf, ed, ok := inPlace(body, c.room, c.edits)
			if ok != (c.want != "") {
				t.Fatalf("editInPlace = %v", ok)
			}
			if !ok {
				if string(buf) != strings.Repeat("~", c.room)+body {
					t.Fatalf("buffer changed on refusal: %s", buf)
				}
				return
			}
			if string(out) != c.want {
				t.Fatalf("got  %s\nwant %s", out, c.want)
			}
			if string(out) != string(paddedCopy(b, c.edits)) {
				t.Fatalf("differs from the padded copy:\n%s\n%s", out, paddedCopy(b, c.edits))
			}
			if copied := applyEdits(b, cloneEdits(c.edits), nil); !jsonEqual(t, out, copied) {
				t.Fatalf("in place %s\ncopied   %s", out, copied)
			}
			if head := buf[:len(buf)-len(out)]; strings.Trim(string(head), "~") != "" {
				t.Fatalf("wrote into the headroom it left: %q", head)
			}
			// edits now describe out as applyEdits' would: sorted, rep = what was written
			delta := 0
			for i, e := range ed {
				if i > 0 && e.start < ed[i-1].end {
					t.Fatal("edits not sorted")
				}
				at := e.start + delta
				if string(e.rep) != string(out[at:at+len(e.rep)]) {
					t.Fatalf("edit %d: rep %q, body holds %q", i, e.rep, out[at:at+len(e.rep)])
				}
				delta += len(e.rep) - (e.end - e.start)
			}
		})
	}
}

func TestEditInPlacePadLimit(t *testing.T) {
	for _, c := range []struct {
		pad int
		ok  bool
	}{{maxInPlacePad, true}, {maxInPlacePad + 1, false}} {
		body := `{"a":"` + strings.Repeat("x", c.pad) + `","b":1}`
		// replace the value of "a" (pad+2 bytes) with "" (2 bytes)
		out, _, _, ok := inPlace(body, 0, []edit{{span: span{5, 5 + c.pad + 2}, rep: []byte(`""`)}})
		if ok != c.ok {
			t.Fatalf("pad %d: editInPlace = %v", c.pad, ok)
		}
		if ok && string(out) != `{"a":""`+strings.Repeat(" ", c.pad)+`,"b":1}` {
			t.Fatalf("got %s", out)
		}
	}
}

// Random edits, growing and shrinking, with random headroom: the result is
// the padded copy, refusals leave the buffer alone, and marksInEdits over the
// edits editInPlace leaves behind equals a full pass over the result. Reps
// carry markers, or a marker's start or end so that one can only form across
// a seam.
func TestEditInPlaceRandom(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1))
	frags := []string{`"image_url"`, `"input_image"`, `"type":"image"`, `"type": "image"`, `"type":`, `"image"`, `"image_`, `url"`, ` `, `"`, `x`, `,`, `{}`, `[]`}
	base := strings.Repeat(`{"a":"bcd efg","h":[1,2,3],"type":"text"}, `, 40)
	all := mkImageURL | mkInputImage | mkTypeImage
	accepted, grown := 0, 0
	for iter := 0; iter < 20000; iter++ {
		var edits []edit
		pos := rng.Intn(16)
		for pos < len(base)-1 && len(edits) < 4 {
			n := rng.Intn(24)
			if pos+n > len(base) {
				break
			}
			var rep []byte
			for len(rep) < n+30 {
				rep = append(rep, frags[rng.Intn(len(frags))]...)
			}
			rep = rep[:rng.Intn(n+30)]
			if rng.Intn(2) == 0 {
				rep = rep[:min(len(rep), n)] // mostly not longer than the span
			}
			edits = append(edits, edit{span: span{pos, pos + n}, rep: rep})
			pos += n + rng.Intn(80)
		}
		room := rng.Intn(80)
		out, buf, ed, ok := inPlace(base, room, edits)
		if !ok {
			if string(buf) != strings.Repeat("~", room)+base {
				t.Fatalf("iteration %d: buffer changed on refusal", iter)
			}
			continue
		}
		accepted++
		if len(out) > len(base) {
			grown++
		}
		if want := paddedCopy([]byte(base), edits); string(out) != string(want) {
			t.Fatalf("iteration %d:\ngot  %s\nwant %s", iter, out, want)
		}
		if got, want := marksInEdits(out, ed, all), scanMarks(out, all); got != want {
			t.Fatalf("iteration %d: marksInEdits %b, full pass %b\n%s", iter, got, want, out)
		}
	}
	if accepted < 2000 || grown < 1000 {
		t.Fatalf("too few cases exercised: %d accepted, %d grown", accepted, grown)
	}
}

// readBody leaves bodyHeadroom bytes in front of the body, whether or not the
// length is known, and the whole buffer (not the body) goes back to its tier.
func TestReadBodyHeadroom(t *testing.T) {
	for _, n := range []int{0, 100, 16<<10 - bodyHeadroom, 16 << 10, 100 << 10, 1<<20 + 5} {
		body := bytes.Repeat([]byte("b"), n)
		for _, chunked := range []bool{false, true} {
			bud := newBudget(4 << 20)
			cl := int64(n)
			var r = bytes.NewReader(body)
			var rd interface{ Read([]byte) (int, error) } = r
			if chunked {
				cl, rd = -1, iotest.HalfReader(r)
			}
			bb, err := readBody(context.Background(), rd, cl, 2<<20, bud, time.Second)
			if err != nil {
				t.Fatalf("%d chunked=%v: %v", n, chunked, err)
			}
			if !bytes.Equal(bb.b, body) || bb.room != bodyHeadroom || len(bb.whole) != n+bodyHeadroom || &bb.whole[bodyHeadroom:][:1][0] != &bb.b[:1][0] {
				t.Fatalf("%d chunked=%v: body %d bytes, room %d, whole %d", n, chunked, len(bb.b), bb.room, len(bb.whole))
			}
			if len(bb.bufs) != 1 || cap(bb.bufs[0]) != cap(bb.whole) {
				t.Fatalf("%d chunked=%v: bufs do not hold the whole buffer", n, chunked)
			}
			if n+bodyHeadroom <= tiers[len(tiers)-1] {
				tier := 0
				for tiers[tier] < n+bodyHeadroom {
					tier++
				}
				if !chunked && cap(bb.whole) != tiers[tier] {
					t.Fatalf("%d: buffer cap %d, want tier %d", n, cap(bb.whole), tiers[tier])
				}
			}
			if got := bud.inUse(); got != int64(n) {
				t.Fatalf("%d chunked=%v: budget %d", n, chunked, got)
			}
			bb.release()
			if got := bud.inUse(); got != 0 {
				t.Fatalf("%d chunked=%v: budget %d after release", n, chunked, got)
			}
		}
	}
}

// The limit counts body bytes, not the headroom.
func TestReadBodyChunkedLimit(t *testing.T) {
	const max = 40 << 10
	for _, c := range []struct {
		n  int
		ok bool
	}{{max, true}, {max + 1, false}} {
		bud := newBudget(1 << 20)
		bb, err := readBody(context.Background(), iotest.HalfReader(bytes.NewReader(make([]byte, c.n))), -1, max, bud, time.Second)
		if (err == nil) != c.ok {
			t.Fatalf("%d bytes: err %v", c.n, err)
		}
		if err == nil {
			bb.release()
		}
		if got := bud.inUse(); got != 0 {
			t.Fatalf("%d bytes: budget %d", c.n, got)
		}
	}
}

// Growing at the front charges the budget and keeps the buffers.
func TestBodyBufEditInPlace(t *testing.T) {
	body := `{"model":"gpt-x","input":"hi"}`
	bud := newBudget(1 << 20)
	bb, err := readBody(context.Background(), strings.NewReader(body), int64(len(body)), 1<<20, bud, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	whole := bb.whole
	e, _ := cacheKeyEdit(bb.b, 1)
	if !bb.editInPlace([]edit{e}) {
		t.Fatal("refused")
	}
	want := `{"prompt_cache_key":"comet-0000000000000001","model":"gpt-x","input":"hi"}`
	if string(bb.b) != want || &bb.whole[0] != &whole[0] || len(bb.bufs) != 1 {
		t.Fatalf("got %s", bb.b)
	}
	if bb.room+len(bb.b) != len(bb.whole) || bb.room != bodyHeadroom-(len(want)-len(body)) {
		t.Fatalf("room %d, body %d, whole %d", bb.room, len(bb.b), len(bb.whole))
	}
	if got := bud.inUse(); got != int64(len(want)) {
		t.Fatalf("budget %d, want %d", got, len(want))
	}
	// a second insertion that does not fit in what is left falls back
	big := edit{span: span{1, 1}, rep: bytes.Repeat([]byte(" "), bb.room+1)}
	if bb.editInPlace([]edit{big}) || string(bb.b) != want {
		t.Fatal("accepted an edit larger than the headroom")
	}
	// a replaced body has no headroom
	bb.replace([]byte(body))
	if bb.whole != nil || bb.room != 0 || bb.editInPlace([]edit{e}) {
		t.Fatal("replace kept the headroom")
	}
	bb.release()
	if got := bud.inUse(); got != 0 {
		t.Fatalf("budget %d after release", got)
	}
}

// requestAllocsWithEdit checks that a 2 MB request that needs an edit
// allocates no more than the same request without it: the edit does not copy
// the body. (Over 1 MB a copy is not pooled, so this is where it shows;
// TestBodyAllocBudget's bodies are under 1 MB and get their copy from the
// pool.)
func requestAllocsWithEdit(t *testing.T, path, plain, edited string) {
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop buffers at random")
	}
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.discard = true
	p := measureRequestAllocs(t, h, path, plain)
	e := measureRequestAllocs(t, h, path, edited)
	t.Logf("body %d B: without the edit %d B, with it %d B", len(edited), p, e)
	if e > p+64<<10 {
		t.Fatalf("the edit allocated %d bytes more (body %d B): the body is copied", e-p, len(edited))
	}
}

func TestRenameAllocatesNoCopy(t *testing.T) {
	body := func(model string) string {
		return `{"model":"` + model + `","max_tokens":10,"messages":[` + budgetTurns(2<<20, false) + `]}`
	}
	requestAllocsWithEdit(t, "/v1/messages", body("claude-sonnet-4.5"), body("claude-sonnet-4-5-20250929"))
}

func TestCacheKeyAllocatesNoCopy(t *testing.T) {
	in := strings.Repeat(`{"role":"user","content":"`+strings.Repeat("output line\\n", 250)+`"},`, 700)
	in = `[` + in[:len(in)-1] + `]`
	requestAllocsWithEdit(t, "/responses",
		`{"model":"gpt-x","prompt_cache_key":"comet-0123456789abcdef","input":`+in+`}`,
		`{"model":"gpt-x","input":`+in+`}`)
}
