package main

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"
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

func TestEditInPlace(t *testing.T) {
	body := `{"model":"claude-sonnet-4-5-20250929","tool_choice":"auto","messages":[],"stop":["x"]}`
	var m [2]member
	if !scanTop([]byte(body), m[:], "model", "tool_choice") {
		t.Fatal("scan")
	}
	rename := edit{span: m[0].value, rep: quoteJSON("claude-sonnet-4.5")}
	del := deleteMember([]byte(body), m[1])
	for _, c := range []struct {
		name  string
		edits []edit
		ok    bool
		want  string
	}{
		{"rename", []edit{rename}, true, `{"model":"claude-sonnet-4.5"         ,"tool_choice":"auto","messages":[],"stop":["x"]}`},
		{"same length", []edit{{span: m[0].value, rep: quoteJSON("claude-sonnet-4-5-2025092X")}}, true, `{"model":"claude-sonnet-4-5-2025092X","tool_choice":"auto","messages":[],"stop":["x"]}`},
		{"rename and delete, unsorted", []edit{del, rename}, true, `{"model":"claude-sonnet-4.5"         ,                     "messages":[],"stop":["x"]}`},
		{"longer", []edit{{span: m[0].value, rep: quoteJSON("claude-sonnet-4-5-20250929-and-more")}}, false, ""},
		{"insertion", []edit{{span: span{1, 1}, rep: []byte(`"a":1,`)}}, false, ""},
		{"one fits, one does not", []edit{rename, {span: span{1, 1}, rep: []byte(`"a":1,`)}}, false, ""},
		{"overlap", []edit{rename, {span: span{m[0].value.start + 1, m[0].value.end + 2}, rep: nil}}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := []byte(body)
			edits := cloneEdits(c.edits)
			ok := editInPlace(b, edits)
			if ok != c.ok {
				t.Fatalf("editInPlace = %v", ok)
			}
			if !ok {
				if string(b) != body {
					t.Fatalf("body changed on refusal: %s", b)
				}
				return
			}
			if string(b) != c.want {
				t.Fatalf("got  %s\nwant %s", b, c.want)
			}
			if copied := applyEdits([]byte(body), cloneEdits(c.edits), nil); !jsonEqual(t, b, copied) {
				t.Fatalf("in place %s\ncopied   %s", b, copied)
			}
			// edits now describe the result: sorted, rep = the bytes in each span
			for i, e := range edits {
				if i > 0 && e.start < edits[i-1].end {
					t.Fatal("edits not sorted")
				}
				if string(e.rep) != string(b[e.start:e.end]) {
					t.Fatalf("edit %d: rep %q, span holds %q", i, e.rep, b[e.start:e.end])
				}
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
		b := []byte(body)
		// replace the value of "a" (pad+2 bytes) with "" (2 bytes)
		ok := editInPlace(b, []edit{{span: span{5, 5 + c.pad + 2}, rep: []byte(`""`)}})
		if ok != c.ok {
			t.Fatalf("pad %d: editInPlace = %v", c.pad, ok)
		}
		if ok && string(b) != `{"a":""`+strings.Repeat(" ", c.pad)+`,"b":1}` {
			t.Fatalf("got %s", b)
		}
	}
}

// marksInEdits over the edits editInPlace leaves behind is exact: the same as
// a full pass over the result. Random reps of random length (not longer than
// the span) written into a body without markers, some carrying a marker, some
// carrying a marker's start or end so that it can only form across a seam.
func TestEditInPlaceMarks(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	frags := []string{`"image_url"`, `"input_image"`, `"type":"image"`, `"type": "image"`, `"type":`, `"image"`, `"image_`, `url"`, ` `, `"`, `x`, `,`, `{}`, `[]`}
	base := []byte(strings.Repeat(`{"a":"bcd efg","h":[1,2,3],"type":"text"}, `, 40))
	all := mkImageURL | mkInputImage | mkTypeImage
	for iter := 0; iter < 20000; iter++ {
		b := append([]byte(nil), base...)
		var edits []edit
		pos := rng.Intn(16)
		for pos < len(b)-1 && len(edits) < 4 {
			n := 1 + rng.Intn(24)
			if pos+n > len(b) {
				break
			}
			var rep []byte
			for len(rep) < n {
				rep = append(rep, frags[rng.Intn(len(frags))]...)
			}
			rep = rep[:rng.Intn(n+1)]
			edits = append(edits, edit{span: span{pos, pos + n}, rep: rep})
			pos += n + rng.Intn(80)
		}
		if !editInPlace(b, edits) {
			continue
		}
		if got, want := marksInEdits(b, edits, all), scanMarks(b, all); got != want {
			t.Fatalf("iteration %d: marksInEdits %b, full pass %b\n%s", iter, got, want, b)
		}
	}
}

// A 2 MB Claude Code request with the model rename allocates no more than one
// without it: the rename no longer copies the body. (Over 1 MB the copy is
// not pooled, so this is where a copy shows; TestBodyAllocBudget's bodies
// are under 1 MB and get their copy from the pool.)
func TestRenameAllocatesNoCopy(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop buffers at random")
	}
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.discard = true
	body := func(model string) string {
		return `{"model":"` + model + `","max_tokens":10,"messages":[` + budgetTurns(2<<20, false) + `]}`
	}
	plain := measureRequestAllocs(t, h, "/v1/messages", body("claude-sonnet-4.5"))
	renamed := measureRequestAllocs(t, h, "/v1/messages", body("claude-sonnet-4-5-20250929"))
	t.Logf("body %d B: plain %d B, renamed %d B", len(body("x")), plain, renamed)
	if renamed > plain+64<<10 {
		t.Fatalf("the rename allocated %d bytes more than no rename (body %d B): the body is copied", renamed-plain, len(body("x")))
	}
}
