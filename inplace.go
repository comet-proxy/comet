package main

import "slices"

// maxInPlacePad bounds the spaces editInPlace may leave in a body. Past it
// the edits are applied by copying: a large shrink (stripChatParts dropping
// an audio part) would otherwise send that much whitespace upstream.
const maxInPlacePad = 256

// editInPlace applies edits to the body buf[off:] without a second buffer,
// using the off free bytes in front of it. An edit not longer than its span
// is written at the start of the span and the rest of the span is filled
// with spaces. An edit longer than its span (an insertion such as the
// prompt_cache_key member) needs room: everything in front of it moves
// towards the start of buf by the growth of the edits up to it, so the body
// then starts at buf[start], start = off minus the total growth. Bytes after
// the last growing edit stay where they are; the bytes moved are those before
// it, which for the edits made near the start of a body is a few bytes.
//
// It reports false, with buf untouched (edits may have been sorted), when
// the growth exceeds off, the spaces would exceed maxInPlacePad, edits
// overlap or lie outside the body. The result is then for applyEdits.
//
// The spaces are valid JSON only where whitespace is: every edit must replace
// whole tokens (a value, a member with its comma, or nothing), never part of
// a string. All edits handleGenerate makes are of that kind (model rename,
// deleteMember, stop and embeddings input brackets, stripChatParts' messages
// value, cacheKeyEdit). A rep must not point into buf.
//
// On success edits are sorted and each rep is set to the bytes now written
// for it (rep and spaces), so edits describe the body buf[start:] exactly
// as applyEdits would have described its output: marksInEdits works on them
// unchanged.
func editInPlace(buf []byte, off int, edits []edit) (start int, ok bool) {
	if len(edits) > 1 {
		slices.SortFunc(edits, func(x, y edit) int { return x.start - y.start })
	}
	n := len(buf) - off
	grow, pad, prev := 0, 0, 0
	for _, e := range edits {
		if e.start < prev || e.end < e.start || e.end > n {
			return 0, false
		}
		prev = e.end
		if d := len(e.rep) - (e.end - e.start); d > 0 {
			grow += d
		} else {
			pad -= d
		}
	}
	if grow > off || pad > maxInPlacePad {
		return 0, false
	}
	// Left to right. A byte at body offset i goes to buf index
	// off-grow+i+(growth of the edits before i) <= off+i: every write lands at
	// or before what it reads, and an edit's write ends at or before the end
	// of its own span, so nothing is overwritten before it has been moved.
	dst, src := off-grow, 0 // write index in buf, read offset in the body
	for i := range edits {
		e := &edits[i]
		if seg := e.start - src; seg > 0 && dst != off+src {
			copy(buf[dst:dst+seg], buf[off+src:off+e.start])
		}
		dst += e.start - src
		w := copy(buf[dst:], e.rep)
		for j := w; j < e.end-e.start; j++ {
			buf[dst+j] = ' '
		}
		w = max(w, e.end-e.start)
		e.rep = buf[dst : dst+w : dst+w]
		dst += w
		src = e.end
	}
	// dst == off+src here: the rest of the body is in place
	return off - grow, true
}

// editInPlace applies edits to the body without a copy when editInPlace
// (the function) can, using the body's headroom; see there. The body may
// grow at the front (charged to the budget) and keeps its buffers. Only
// valid while the caller holds the sole reference.
func (bb *bodyBuf) editInPlace(edits []edit) bool {
	buf, off := bb.front()
	start, ok := editInPlace(buf, off, edits)
	if ok {
		bb.extendFront(start)
	}
	return ok
}
