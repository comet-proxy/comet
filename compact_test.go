package main

import (
	"bytes"
	"context"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
)

// compacted runs compactInPlace on body placed room bytes into a buffer
// whose headroom holds '~'. It returns the result, the whole buffer and the
// edits as compactInPlace left them.
func compacted(body string, room int, edits []edit) (out, buf []byte, ed []edit, ok bool) {
	buf = append(bytes.Repeat([]byte("~"), room), body...)
	ed = cloneEdits(edits)
	start, end, ok := compactInPlace(buf, room, ed)
	if ok {
		out = buf[start:end]
	}
	return out, buf, ed, ok
}

// checkCompacted: out is applyEdits' result, the headroom in front of it is
// untouched, and ed describes out as applyEdits' sorted edits would.
func checkCompacted(t *testing.T, what string, body []byte, edits []edit, out, buf []byte, room int, ed []edit) {
	t.Helper()
	if want := applyEdits(body, cloneEdits(edits), nil); string(out) != string(want) {
		t.Fatalf("%s:\ngot  %q\nwant %q", what, out, want)
	}
	start := cap(buf) - cap(out) // out is buf[start:end]
	if start > room {
		t.Fatalf("%s: body starts at %d, after the old start %d", what, start, room)
	}
	if head := buf[:start]; strings.Trim(string(head), "~") != "" {
		t.Fatalf("%s: wrote into the headroom it left: %q", what, head)
	}
	delta := 0
	for i, e := range ed {
		if i > 0 && e.start < ed[i-1].end {
			t.Fatalf("%s: edits not sorted", what)
		}
		at := e.start + delta
		if at+len(e.rep) > len(out) || string(e.rep) != string(out[at:at+len(e.rep)]) {
			t.Fatalf("%s: edit %d: rep %q does not match the body", what, i, e.rep)
		}
		delta += len(e.rep) - (e.end - e.start)
	}
}

func TestCompactInPlace(t *testing.T) {
	// an Anthropic image block: media_type comes before data, so the
	// media type's growth (+1) comes before the payload's shrink
	png := strings.Repeat("iVBORw0KGgo", 40)
	img := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}`
	body := `{"model":"m","messages":[{"role":"user","content":[` + img + `,{"type":"text","text":"hi"}]}]}`
	b := []byte(body)
	mt := strings.Index(body, `"image/png"`)
	da := strings.Index(body, `"`+png+`"`)
	mtEdit := edit{span: span{mt, mt + len(`"image/png"`)}, rep: []byte(`"image/jpeg"`)}
	dataEdit := edit{span: span{da, da + len(png) + 2}, rep: []byte(`"/9j/4AAQ"`)}
	ps := strings.Index(body, img)
	trim := edit{span: span{ps, ps + len(img)}, rep: []byte(`{"type":"text","text":"[omitted]"}`)}
	grow := func(at, n int) edit { return edit{span: span{at, at}, rep: bytes.Repeat([]byte("+"), n)} }
	cut := func(from, to int) edit { return edit{span: span{from, to}} }
	n := len(body)
	for _, c := range []struct {
		name  string
		room  int
		edits []edit
		ok    bool
	}{
		{"growth first, with room", 64, []edit{mtEdit, dataEdit}, true},
		{"growth first, unsorted", 64, []edit{dataEdit, mtEdit}, true},
		{"growth first, exactly the room", 1, []edit{mtEdit, dataEdit}, true},
		{"growth first, no room", 0, []edit{mtEdit, dataEdit}, false},
		{"shrink first, no room", 0, []edit{cut(1, 40), grow(50, 39)}, true},
		{"shrink first, growth past it", 0, []edit{cut(1, 40), grow(50, 40)}, false},
		{"shrink first, growth past it, room", 1, []edit{cut(1, 40), grow(50, 40)}, true},
		{"trim", 0, []edit{trim}, true},
		{"adjacent edits", 0, []edit{{span: span{10, 20}, rep: []byte("abc")}, {span: span{20, 30}, rep: []byte("defghijk")}, {span: span{30, 30}, rep: []byte("lm")}}, true},
		{"adjacent, growth then cut", 4, []edit{{span: span{10, 12}, rep: []byte("abcdef")}, cut(12, 100)}, true},
		{"insertion at 0", 8, []edit{grow(0, 8), cut(20, 200)}, true},
		{"insertion at 0, no room", 0, []edit{grow(0, 1), cut(20, 200)}, false},
		{"deletion to the end", 0, []edit{cut(n-300, n)}, true},
		{"growth at the end", 3, []edit{cut(5, 6), grow(n, 4)}, true},
		{"growth at the end, too little room", 2, []edit{cut(5, 6), grow(n, 4)}, false},
		{"everything", 0, []edit{cut(0, n)}, true},
		{"no edits", 0, nil, true},
		{"overflowing the headroom", 64, []edit{grow(3, 65), cut(100, 400)}, false},
		{"overlap", 64, []edit{cut(10, 20), cut(15, 25)}, false},
		{"outside", 64, []edit{cut(n-1, n+1)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, buf, ed, ok := compacted(body, c.room, c.edits)
			if ok != c.ok {
				t.Fatalf("compactInPlace = %v", ok)
			}
			if !ok {
				if string(buf) != strings.Repeat("~", c.room)+body {
					t.Fatalf("buffer changed on refusal: %s", buf)
				}
				return
			}
			checkCompacted(t, c.name, b, c.edits, out, buf, c.room, ed)
		})
	}
}

// Random edits against applyEdits, with and without headroom; the expected
// verdict is computed from the definition (no prefix of the edits grows the
// body by more than the headroom). marksInEdits over the edits left behind
// equals a full pass over the result.
func TestCompactInPlaceRandom(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(2))
	frags := []string{`"image_url"`, `"input_image"`, `"type":"image"`, `"type": "image"`, `"type":`, `"image"`, `"image_`, `url"`, ` `, `"`, `x`, `,`, `{}`, `[]`}
	base := strings.Repeat(`{"a":"bcd efg","h":[1,2,3],"type":"text"}, `, 40)
	all := mkImageURL | mkInputImage | mkTypeImage
	accepted, refused, noRoom, moved := 0, 0, 0, 0
	for iter := 0; iter < 30000; iter++ {
		var edits []edit
		pos := rng.Intn(16)
		if rng.Intn(8) == 0 {
			pos = 0
		}
		for pos <= len(base) && len(edits) < 6 {
			n := rng.Intn(24)
			if rng.Intn(6) == 0 {
				n = rng.Intn(400) // a big cut
			}
			if pos+n > len(base) {
				n = len(base) - pos
			}
			var rep []byte
			for len(rep) < n+30 {
				rep = append(rep, frags[rng.Intn(len(frags))]...)
			}
			rep = rep[:rng.Intn(n+30)]
			if rng.Intn(2) == 0 {
				rep = rep[:min(len(rep), n/2)]
			}
			edits = append(edits, edit{span: span{pos, pos + n}, rep: rep})
			if rng.Intn(4) == 0 {
				pos += n // adjacent
			} else {
				pos += n + rng.Intn(120)
			}
		}
		// shuffle: compactInPlace sorts
		rng.Shuffle(len(edits), func(i, j int) { edits[i], edits[j] = edits[j], edits[i] })
		room := 0
		if rng.Intn(2) == 0 {
			room = rng.Intn(80)
		}
		g, c, prev, valid := 0, 0, 0, true
		sorted := cloneEdits(edits)
		slices.SortFunc(sorted, func(x, y edit) int { return x.start - y.start })
		for _, e := range sorted {
			valid = valid && e.start >= prev // an insertion sorted after a span at the same start overlaps it
			prev = e.end
			c += len(e.rep) - (e.end - e.start)
			g = max(g, c)
		}
		out, buf, ed, ok := compacted(base, room, edits)
		if ok != (valid && g <= room) {
			t.Fatalf("iteration %d: compactInPlace = %v, largest prefix growth %d, room %d, valid %v", iter, ok, g, room, valid)
		}
		if !ok {
			refused++
			if string(buf) != strings.Repeat("~", room)+base {
				t.Fatalf("iteration %d: buffer changed on refusal", iter)
			}
			continue
		}
		accepted++
		if room == 0 {
			noRoom++
		}
		if c < 0 {
			moved++
		}
		checkCompacted(t, "iteration "+itoa(iter), []byte(base), edits, out, buf, room, ed)
		if got, want := marksInEdits(out, ed, all), scanMarks(out, all); got != want {
			t.Fatalf("iteration %d: marksInEdits %b, full pass %b\n%s", iter, got, want, out)
		}
	}
	if accepted < 10000 || refused < 1000 || noRoom < 3000 || moved < 5000 {
		t.Fatalf("too few cases exercised: %d accepted (%d without room, %d shorter), %d refused", accepted, noRoom, moved, refused)
	}
}

// bodyBuf.compact: the body moves within the same pooled buffer, whole and
// room describe it, and the budget follows the new length; a refusal changes
// nothing.
func TestBodyBufCompact(t *testing.T) {
	pad := strings.Repeat("x", 20<<10)
	body := `{"model":"m","a":"` + pad + `","b":"tail"}`
	bud := newBudget(1 << 20)
	bb, err := readBody(context.Background(), strings.NewReader(body), int64(len(body)), 1<<20, bud, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	whole, buf0 := bb.whole, bb.bufs[0]
	a := strings.Index(body, `"`+pad)
	// growth in front of the cut: the body starts 5 bytes earlier
	edits := []edit{{span: span{1, 1}, rep: []byte(`"k":1,`)}, {span: span{a, a + len(pad) + 2}, rep: []byte(`"y"`)}}
	want := applyEdits([]byte(body), cloneEdits(edits), nil)
	if !bb.compact(edits) {
		t.Fatal("refused")
	}
	if string(bb.b) != string(want) {
		t.Fatalf("got %.100s", bb.b)
	}
	if &bb.whole[0] != &whole[0] || len(bb.bufs) != 1 || &bb.bufs[0][:1][0] != &buf0[:1][0] || cap(bb.bufs[0]) != cap(buf0) {
		t.Fatal("buffers changed")
	}
	if bb.room != bodyHeadroom-6 || &bb.whole[bb.room] != &bb.b[0] {
		t.Fatalf("room %d", bb.room)
	}
	if got := bud.inUse(); got != int64(len(want)) || bb.cost != int64(len(want)) {
		t.Fatalf("budget %d, cost %d, want %d", got, bb.cost, len(want))
	}
	// marksInEdits sees the new body through the edits
	if marksInEdits(bb.b, edits, mkImageURL) != scanMarks(bb.b, mkImageURL) {
		t.Fatal("edits do not describe the body")
	}
	// refused: growth over what is left in front
	before := string(bb.b)
	big := []edit{{span: span{1, 1}, rep: bytes.Repeat([]byte(" "), bb.room+1)}, {span: span{2, 3}}}
	if bb.compact(big) || string(bb.b) != before || bb.cost != int64(len(want)) || bud.inUse() != int64(len(want)) {
		t.Fatal("refusal changed the body")
	}

	// without headroom (a replaced body): shrinking works, growing first does not
	bb.replace([]byte(body))
	if bb.whole != nil {
		t.Fatal("replace kept the headroom")
	}
	if bb.compact([]edit{{span: span{1, 1}, rep: []byte(`"k":1,`)}, {span: span{a, a + 10}}}) || string(bb.b) != body {
		t.Fatal("grew without headroom")
	}
	edits = []edit{{span: span{a, a + 10}}, {span: span{a + 20, a + 20}, rep: []byte("abc")}}
	want = applyEdits([]byte(body), cloneEdits(edits), nil)
	if !bb.compact(edits) || string(bb.b) != string(want) || bb.whole != nil || bb.room != 0 {
		t.Fatalf("no-headroom compaction: %.60s", bb.b)
	}
	if got := bud.inUse(); got != int64(len(want)) {
		t.Fatalf("budget %d, want %d", got, len(want))
	}
	bb.release()
	if got := bud.inUse(); got != 0 {
		t.Fatalf("budget %d after release", got)
	}
}

// bodyBuf.apply picks the padding where editInPlace takes it, compaction
// where it refuses, and a copy where neither can.
func TestBodyBufApply(t *testing.T) {
	big := strings.Repeat("x", 4<<10)
	body := `{"model":"claude-sonnet-4-5-20250929","a":"` + big + `","b":1}`
	a := strings.Index(body, `"`+big)
	rename := func() edit {
		return edit{span: span{9, 9 + len(`"claude-sonnet-4-5-20250929"`)}, rep: quoteJSON("claude-sonnet-4.5")}
	}
	cutA := func() edit { return edit{span: span{a, a + len(big) + 2}, rep: []byte(`""`)} }
	insert := func(n int) edit { return edit{span: span{1, 1}, rep: bytes.Repeat([]byte(" "), n)} }
	for _, c := range []struct {
		name   string
		pad    bool
		edits  []edit
		padded bool // the result has the spaces of editInPlace
		same   bool // same buffer afterwards
	}{
		{"rename, pad", true, []edit{rename()}, true, true},
		{"rename, no pad", false, []edit{rename()}, false, true},
		{"big cut, pad", true, []edit{rename(), cutA()}, false, true},
		{"growth over the room", true, []edit{insert(bodyHeadroom + 1), cutA()}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			bud := newBudget(1 << 20)
			bb, err := readBody(context.Background(), strings.NewReader(body), int64(len(body)), 1<<20, bud, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			whole := bb.whole
			bb.apply(cloneEdits(c.edits), c.pad)
			want := applyEdits([]byte(body), cloneEdits(c.edits), nil)
			if c.padded {
				want = paddedCopy([]byte(body), c.edits)
			}
			if string(bb.b) != string(want) {
				t.Fatalf("got %.80s\nwant %.80s", bb.b, want)
			}
			if same := bb.whole != nil && &bb.whole[0] == &whole[0]; same != c.same {
				t.Fatalf("same buffer: %v", same)
			}
			if got := bud.inUse(); got != int64(len(bb.b)) {
				t.Fatalf("budget %d, body %d", got, len(bb.b))
			}
			bb.release()
			if got := bud.inUse(); got != 0 {
				t.Fatalf("budget %d after release", got)
			}
		})
	}
}
