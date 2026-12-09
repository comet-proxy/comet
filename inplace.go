package main

import "slices"

// maxInPlacePad bounds the spaces editInPlace may leave in a body. Past it
// the edits are compacted instead (compactInPlace, no spaces): a large shrink
// (stripChatParts dropping an audio part) would otherwise send that much
// whitespace upstream.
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
// overlap or lie outside the body. The result is then for compactInPlace
// or applyEdits.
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

// compactInPlace applies edits to the body buf[off:] without a second buffer
// and without padding: the result, buf[start:end], is byte for byte what
// applyEdits(body, edits, nil) returns. It is for edits that make the body
// much shorter (a trimmed or shrunk image, stripChatParts dropping a part),
// where editInPlace would leave too many spaces.
//
// The edits are done left to right with a write index that never passes the
// read index. Let c_k be the growth of the first k edits (c_0 = 0) and g the
// largest c_k. Writing starts at start = off-g: a byte carried over from body
// offset i lands at start+i+(growth of the edits before i) <= off+i, at or
// before where it is read, and the rep of edit k ends at
// start+end_k+c_k <= off+end_k, where the bytes still to be read begin. So
// nothing is written over before it has been read. Without headroom (off 0)
// this needs g = 0: no edit may grow the body before at least as much has
// been cut by the edits in front of it.
//
// It reports false, with buf untouched (edits may have been sorted), when g
// exceeds off, edits overlap or lie outside the body. The same preconditions
// as editInPlace apply (a rep must not point into buf), except that the
// edits need not replace whole tokens: nothing is padded.
//
// On success edits are sorted and each rep points at the bytes now written
// for it (same length and content), so edits describe buf[start:end] exactly
// as applyEdits would have described its output, for marksInEdits.
func compactInPlace(buf []byte, off int, edits []edit) (start, end int, ok bool) {
	if len(edits) > 1 {
		slices.SortFunc(edits, func(x, y edit) int { return x.start - y.start })
	}
	n := len(buf) - off
	if off < 0 || n < 0 {
		return 0, 0, false
	}
	c, g, prev := 0, 0, 0
	for _, e := range edits {
		if e.start < prev || e.end < e.start || e.end > n {
			return 0, 0, false
		}
		prev = e.end
		c += len(e.rep) - (e.end - e.start)
		g = max(g, c)
	}
	if g > off {
		return 0, 0, false
	}
	dst, src := off-g, 0 // write index in buf, read offset in the body
	for i := range edits {
		e := &edits[i]
		if seg := e.start - src; seg > 0 && dst != off+src {
			copy(buf[dst:dst+seg], buf[off+src:off+e.start])
		}
		dst += e.start - src
		w := copy(buf[dst:], e.rep)
		e.rep = buf[dst : dst+w : dst+w]
		dst += w
		src = e.end
	}
	if seg := n - src; seg > 0 && dst != off+src {
		copy(buf[dst:dst+seg], buf[off+src:])
	}
	return off - g, dst + n - src, true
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

// compact applies edits to the body by compactInPlace when it can; see
// there. The body then starts at or before where it did and ends earlier
// than the buffer; the buffers stay (bufs still holds the whole pooled
// buffer) and the budget follows the new length. On false nothing changed.
// Only valid while the caller holds the sole reference and no reader of the
// old bytes exists or will be used: the bytes are overwritten.
func (bb *bodyBuf) compact(edits []edit) bool {
	buf, off := bb.front()
	start, end, ok := compactInPlace(buf, off, edits)
	if !ok {
		return false
	}
	old := len(bb.b)
	if bb.whole != nil {
		bb.b, bb.room = bb.whole[start:end], start // buf is a prefix of whole
	} else {
		bb.b = bb.b[:end] // start is 0: no headroom, no growth
	}
	if d := int64(len(bb.b) - old); d != 0 {
		if bb.bud != nil {
			bb.bud.resize(bb.cost, bb.cost+d)
		}
		bb.cost += d
	}
	return true
}

// apply applies edits to the body: in the same buffer where it can, else into
// a copy that replaces it. With pad, edits that fit editInPlace's limits are
// padded with spaces (they move the fewest bytes); otherwise, and always
// without pad, the result is exactly applyEdits': compacted in place, or
// copied. Either way edits end up sorted and describing the new body (for
// marksInEdits). Only valid while the caller holds the sole reference and no
// reader exists: the old bytes may be overwritten or freed, so no span of
// them may be used afterwards, except through edits.
func (bb *bodyBuf) apply(edits []edit, pad bool) {
	if (pad && bb.editInPlace(edits)) || bb.compact(edits) {
		return
	}
	n := len(bb.b)
	for _, e := range edits {
		n += len(e.rep) - (e.end - e.start)
	}
	dst := getBuf(max(n, 0))
	out := applyEdits(bb.b, edits, dst)
	if cap(out) != cap(dst) {
		putBuf(dst)
	}
	bb.replace(out)
}
