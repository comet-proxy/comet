package main

import "slices"

// maxInPlacePad bounds the spaces editInPlace may leave in a body. Past it
// the edits are applied by copying: a large shrink (stripChatParts dropping
// an audio part) would otherwise send that much whitespace upstream.
const maxInPlacePad = 256

// editInPlace applies edits to b without a copy when none of them is longer
// than the bytes it replaces: each rep is written at the start of its span
// and the rest of the span is filled with spaces. b keeps its length and
// every byte outside the spans keeps its position. It reports false, with b
// untouched (edits may have been sorted), when an edit does not fit, the spaces would exceed
// maxInPlacePad, or edits overlap.
//
// The spaces are valid JSON only where whitespace is: every edit must replace
// whole tokens (a value, a member with its comma, or nothing), never part of
// a string. All edits handleGenerate makes are of that kind (model rename,
// deleteMember, stripChatParts' messages value).
//
// On success edits are sorted and each rep is set to the bytes now in its
// span, so edits describe the result exactly as applyEdits would have
// described its output: marksInEdits works on them unchanged.
func editInPlace(b []byte, edits []edit) bool {
	pad := 0
	for _, e := range edits {
		n := e.end - e.start
		if e.start < 0 || e.end > len(b) || n < len(e.rep) {
			return false
		}
		pad += n - len(e.rep)
	}
	if pad > maxInPlacePad {
		return false
	}
	if len(edits) > 1 {
		slices.SortFunc(edits, func(x, y edit) int { return x.start - y.start })
		for i := 1; i < len(edits); i++ {
			if edits[i].start < edits[i-1].end {
				return false
			}
		}
	}
	for i := range edits {
		e := &edits[i]
		n := copy(b[e.start:e.end], e.rep)
		for j := e.start + n; j < e.end; j++ {
			b[j] = ' '
		}
		e.rep = b[e.start:e.end:e.end]
	}
	return true
}
