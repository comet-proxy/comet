package main

// applyEdits against the code it replaced (refApplyEdits, below, word for
// word apart from the name): the output and the order the edits are left in
// must be the same on every input, edits that start at the same offset
// included (insertions next to each other or next to a replacement).

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

func refApplyEdits(b []byte, edits []edit, dst []byte) []byte {
	if len(edits) == 0 {
		return b
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	n := len(b)
	for _, e := range edits {
		n += len(e.rep) - (e.end - e.start)
	}
	dst = dst[:0]
	if cap(dst) < n {
		dst = make([]byte, 0, n)
	}
	pos := 0
	for _, e := range edits {
		dst = append(dst, b[pos:e.start]...)
		dst = append(dst, e.rep...)
		pos = e.end
	}
	return append(dst, b[pos:]...)
}

// randomEdits returns non-overlapping edits over a body of n bytes in random
// order. Many of them are insertions, and several may share one offset, so
// the sort sees ties; each rep is distinct, so a different tie order shows in
// the output.
func randomEdits(rng *rand.Rand, n, count int) []edit {
	var edits []edit
	pos := 0
	for k := 0; k < count && pos <= n; k++ {
		start := pos
		if rng.Intn(3) > 0 && pos < n {
			start += rng.Intn(min(4, n-pos+1))
		}
		end := start
		switch rng.Intn(4) {
		case 0, 1: // insertion, maybe at the same offset as the previous edit
		default:
			end += rng.Intn(min(5, n-start+1))
		}
		edits = append(edits, edit{span: span{start, end}, rep: []byte(fmt.Sprintf("<%d>", k))})
		pos = end
	}
	rng.Shuffle(len(edits), func(i, j int) { edits[i], edits[j] = edits[j], edits[i] })
	return edits
}

func callApplyEdits(f func([]byte, []edit, []byte) []byte, b []byte, edits []edit, dst []byte) (out []byte, panicked bool) {
	defer func() {
		if recover() != nil {
			out, panicked = nil, true
		}
	}()
	return f(b, edits, dst), false
}

func checkApplyEditsEquiv(t *testing.T, b []byte, edits []edit, dst []byte) bool {
	t.Helper()
	e1 := append([]edit(nil), edits...)
	e2 := append([]edit(nil), edits...)
	var d1, d2 []byte
	if dst != nil {
		d1 = append(make([]byte, 0, cap(dst)), dst...)
		d2 = append(make([]byte, 0, cap(dst)), dst...)
	}
	// An insertion sorted after a replacement that starts at the same offset
	// makes both panic (the order of equal starts is the caller's); they must
	// agree on that too.
	got, gotPanic := callApplyEdits(applyEdits, b, e1, d1)
	want, wantPanic := callApplyEdits(refApplyEdits, b, e2, d2)
	if gotPanic != wantPanic {
		t.Errorf("applyEdits(%q, %v): panicked %v, old code %v", b, edits, gotPanic, wantPanic)
		return false
	}
	if !bytes.Equal(got, want) {
		t.Errorf("applyEdits(%q, %v):\n got %q\nwant %q", b, edits, got, want)
		return false
	}
	for i := range e1 {
		if e1[i].span != e2[i].span || !bytes.Equal(e1[i].rep, e2[i].rep) {
			t.Errorf("applyEdits(%q, %v): edits left as %v, want %v", b, edits, e1, e2)
			return false
		}
	}
	if len(edits) == 0 && (len(got) != len(b) || (len(b) > 0 && &got[0] != &b[0])) {
		t.Errorf("applyEdits with no edits did not return b itself")
		return false
	}
	return true
}

func TestApplyEditsEquivCases(t *testing.T) {
	b := []byte(`{"model":"x","input":[1,2,3]}`)
	cases := [][]edit{
		nil,
		{},
		{{span: span{9, 12}, rep: []byte(`"y"`)}},
		{{span: span{1, 1}, rep: []byte(`"a":1,`)}},
		// insertion and replacement at one offset, both orders
		{{span: span{9, 9}, rep: []byte(`A`)}, {span: span{9, 12}, rep: []byte(`B`)}},
		{{span: span{9, 12}, rep: []byte(`B`)}, {span: span{9, 9}, rep: []byte(`A`)}},
		// three insertions at one offset
		{{span: span{1, 1}, rep: []byte(`1`)}, {span: span{1, 1}, rep: []byte(`2`)}, {span: span{1, 1}, rep: []byte(`3`)}},
		{{span: span{20, 27}, rep: nil}, {span: span{0, 1}, rep: []byte(`[`)}, {span: span{28, 29}, rep: []byte(`]`)}},
		{{span: span{29, 29}, rep: []byte(`!`)}, {span: span{0, 0}, rep: []byte(`?`)}},
	}
	for _, c := range cases {
		checkApplyEditsEquiv(t, b, c, nil)
		checkApplyEditsEquiv(t, b, c, make([]byte, 3, 64))
	}
	// more than 12 edits, all at one offset: pdqsort leaves insertion sort
	ties := make([]edit, 40)
	for i := range ties {
		ties[i] = edit{span: span{5, 5}, rep: []byte(fmt.Sprintf("<%d>", i))}
	}
	checkApplyEditsEquiv(t, b, ties, nil)
}

func TestApplyEditsEquivRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	n := 20000
	if testing.Short() {
		n = 2000
	}
	for i := 0; i < n; i++ {
		b := make([]byte, rng.Intn(80))
		for j := range b {
			b[j] = 'a' + byte(rng.Intn(26))
		}
		count := rng.Intn(6)
		if rng.Intn(4) == 0 {
			count = 10 + rng.Intn(60) // past insertion sort, into pdqsort proper
		}
		var dst []byte
		if rng.Intn(2) == 0 {
			l := rng.Intn(10)
			dst = make([]byte, l, l+rng.Intn(200))
		}
		if !checkApplyEditsEquiv(t, b, randomEdits(rng, len(b), count), dst) {
			return
		}
	}
}

// One edit into a buffer large enough: no allocation (the sort used to cost
// one even for a single edit).
func TestApplyEditsNoAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under -race")
	}
	b := []byte(`{"model":"claude-sonnet-4-5-20250929","input":[]}`)
	dst := make([]byte, 0, 128)
	one := []edit{{span: span{9, 37}, rep: []byte(`"claude-sonnet-4.5"`)}}
	two := []edit{{span: span{46, 48}, rep: []byte(`[1]`)}, {span: span{9, 37}, rep: []byte(`"claude-sonnet-4.5"`)}}
	if n := testing.AllocsPerRun(100, func() { dst = applyEdits(b, one, dst) }); n != 0 {
		t.Errorf("one edit: %v allocs, want 0", n)
	}
	if n := testing.AllocsPerRun(100, func() {
		two[0], two[1] = two[1], two[0]
		dst = applyEdits(b, two, dst)
	}); n != 0 {
		t.Errorf("two edits: %v allocs, want 0", n)
	}
}
