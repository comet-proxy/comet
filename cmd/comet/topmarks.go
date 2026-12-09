package main

// The top-level scan of scanRequest with the marker pass folded in (DESIGN.md
// 5.3, 6.8): a generation request is read once, not twice.
//
// scanMarks calls marksAt at every '"' of the body. In a body the top-level
// scan accepts, every '"' up to the closing brace is one that skipString
// stops at (an opening quote, an escaped one, a closing one) or a byte of a
// scalar, which skipValue reads one by one; there are none in between,
// where only whitespace and the bytes { } [ ] : , are read. An array that
// walkArray gives up on is read again from its '[' by bracket counting, which
// covers it whole (a quote seen twice adds nothing). So calling marksAt at
// each of those quotes, with the whole body as context, and then at each
// quote after the closing brace, visits the quotes scanMarks visits, and the
// union of what it finds there is scanMarks' answer. When the scan fails the
// request is rejected and no marks are needed.
//
// That holds for the one needle anchored at its closing quote, .docx", as for
// the others: marksAt looks both ways from a quote. The three attachment
// words that have no quote take their own pass afterwards (attachWords),
// exactly when scanMarks takes it: with mkFile asked for too, as the proxy
// does, only on a body that has one of its needles (wordsWanted).
//
// The functions below are skipString, skipValueDepth, walkArray and
// scanTopEnds with that call added. They are copies, so that the generic
// ones, which dozens of callers use on small spans, keep their code and speed.

import (
	"bytes"
	"encoding/binary"
	"math/bits"
)

// markWalk carries the marker state through the scan.
type markWalk struct {
	want markSet // mkAttach included: the walk finds .docx", scanTopMarks the other three words
	got  markSet // always within want
	lead uint8   // markLead bits (and leadDocx) of the wanted needles; zero once all are found
}

// markLead: the byte after the opening quote of each needle marksAt knows,
// as a bit per byte. A needle that starts with another byte must be added
// here, in markLead2 and in leadOf.
var markLead = [256]uint8{'i': 1, 'a': 2, 'v': 4, 't': 8, 'f': 32}

// markLead2: the byte after that, as the markLead bits it may follow:
// "im-age_url", "in-put_image", "in-put_audio", "au-dio_url", "vi-deo_url",
// "ty-pe", "to-ol_result", "fi-le_data".
var markLead2 = [256]uint8{'m': 1, 'n': 1, 'u': 2, 'i': 4 | 32, 'y': 8, 'o': 8}

// leadDocx is the lead bit of .docx", the needle that ends at its quote
// (markEnd).
const leadDocx uint8 = 16

// leadOf returns the lead bits of the quote-anchored needles of want.
func leadOf(want markSet) uint8 {
	var l uint8
	if want&(mkImageURL|mkInputImage|mkParts) != 0 { // "image_url", "input_image", "input_audio"
		l |= markLead['i']
	}
	if want&mkParts != 0 { // "audio_url", "video_url"
		l |= markLead['a'] | markLead['v']
	}
	if want&(mkTypeImage|mkParts|mkToolResult|mkFile) != 0 { // "type"..., "tool_result"
		l |= markLead['t']
	}
	if want&mkFile != 0 { // "file_data"
		l |= markLead['f']
	}
	if want&mkAttach != 0 { // .docx"
		l |= leadDocx
	}
	return l
}

// markNext: may a needle of lead start at the quote b[q]? If not, marksAt
// finds no wanted needle that starts there. Every needle that starts with a
// quote is longer than three bytes.
func markNext(b []byte, q int, lead uint8) bool {
	return lead != 0 && q+2 < len(b) && markLead[b[q+1]]&markLead2[b[q+2]]&lead != 0
}

// markEnd: may .docx" end at the quote b[q], and is it wanted? If neither
// markNext nor markEnd says so, marksAt finds nothing wanted at b[q]. A
// quote with a backslash before it never ends .docx", so of the quotes of a
// string only the opening and the closing one are asked (docxEnds).
func markEnd(b []byte, q int, lead uint8) bool {
	return lead&leadDocx != 0 && q > 0 && b[q-1] == 'x'
}

// mark adds the groups at the quote b[q] and returns the new lead: zero once
// every wanted group is found, after which no quote is looked at (where
// scanMarks would return).
func (w *markWalk) mark(b []byte, q int) uint8 {
	if w.got |= marksAt(b, q) & w.want; w.got == w.want {
		w.lead = 0
	}
	return w.lead
}

// scanTopMarks is scanTopEnds(b, out, ends, walk, keys...) that, when it
// succeeds, also returns scanMarks(b, want), for any want. On failure the
// marks are of no use and the scan stops where scanTopEnds would.
func scanTopMarks(b []byte, out []member, ends []arrEnds, walk uint64, want markSet, keys ...string) (markSet, bool) {
	w := markWalk{want: want, lead: leadOf(want)}
	end, ok := w.scanTop(b, out, ends, walk, keys)
	if !ok {
		return 0, false
	}
	// after the closing brace: whatever is there, as scanMarks sees it
	for i := end; w.lead != 0; i++ {
		j := bytes.IndexByte(b[i:], '"')
		if j < 0 {
			break
		}
		if i += j; markNext(b, i, w.lead) || markEnd(b, i, w.lead) {
			w.mark(b, i)
		}
	}
	// The other three attachment words are not anchored at a quote: their
	// own pass, when scanMarks makes it (wordsWanted: the group is wanted,
	// .docx" was not seen and, when mkFile is wanted with it, one of its
	// needles was).
	// bodyscan: gated: the proxy asks for mkAttach only with mkFile, so only a chat or messages body with a needle of mkFile (a file block may be there) and without .docx" pays this pass
	if wordsWanted(want, w.got) && attachWords(b) {
		w.got |= mkAttach
	}
	return narrowAttach(want, w.got), true
}

// scanTop is scanTopEnds with marks; it returns the index of the closing brace.
func (w *markWalk) scanTop(b []byte, out []member, ends []arrEnds, walk uint64, keys []string) (int, bool) {
	for k := range out {
		out[k] = member{}
	}
	for k := range ends {
		ends[k] = arrEnds{}
	}
	wantEnds := func(k int) bool { return k < len(ends) && k < 64 && walk&(1<<uint(k)) != 0 }
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return 0, false
	}
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return i, true
	}
	for i < len(b) {
		if b[i] != '"' {
			return 0, false
		}
		ks := i
		ke, ok := w.skipString(b, i)
		if !ok {
			return 0, false
		}
		key := b[ks+1 : ke-1]
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return 0, false
		}
		i = skipWS(b, i+1)
		arr := false
		if walk != 0 && i < len(b) && b[i] == '[' {
			for k, want := range keys {
				if k < len(out) && wantEnds(k) && string(key) == want {
					arr = true
				}
			}
		}
		var ve int
		var e arrEnds
		if arr {
			if e, ve, ok = w.walkArray(b, i); !ok {
				// read again from the '[': every quote of the array is visited
				if ve, ok = w.skipValueDepth(b, i, maxJSONDepth); !ok {
					return 0, false
				}
				e.first, e.last, e.n = arrayEnds(b, span{i, ve})
			}
		} else if ve, ok = w.skipValueDepth(b, i, maxJSONDepth); !ok {
			return 0, false
		}
		for k, want := range keys {
			if k < len(out) && string(key) == want {
				out[k] = member{key: ks, value: span{i, ve}}
				if wantEnds(k) {
					ends[k] = e
				}
			}
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return 0, false
		}
		if b[i] == '}' {
			return i, true
		}
		if b[i] != ',' {
			return 0, false
		}
		i = skipWS(b, i+1)
	}
	return 0, false
}

// walkArray is walkArray with marks.
func (w *markWalk) walkArray(b []byte, i int) (e arrEnds, end int, ok bool) {
	j := i + 1
	for {
		j = skipWS(b, j)
		if j < len(b) && b[j] == ',' {
			j = skipWS(b, j+1)
		}
		if j >= len(b) {
			return arrEnds{}, 0, false
		}
		var ve int
		switch b[j] {
		case ']':
			return e, j + 1, true
		case '{', '[':
			ve, ok = w.skipValueDepth(b, j, maxJSONDepth-1)
		case '"':
			ve, ok = w.skipString(b, j)
		default:
			ve, ok = w.skipValueDepth(b, j, maxJSONDepth)
			for p := j; ok && p < ve; p++ {
				if c := b[p]; c == '"' || c == '[' || c == '{' {
					ok = false
				}
			}
		}
		if !ok {
			return arrEnds{}, 0, false
		}
		if e.n == 0 {
			e.first = span{j, ve}
		}
		e.last = span{j, ve}
		e.n++
		j = ve
	}
}

// skipValueDepth is skipValueDepth with marks: on strings, and on the quotes
// of a scalar, which skipValue takes as plain bytes.
func (w *markWalk) skipValueDepth(b []byte, i, limit int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch c := b[i]; c {
	case '"':
		return w.skipString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				var ok bool
				if i, ok = w.skipString(b, i); !ok {
					return i, false
				}
				continue
			case '{', '[':
				depth++
				if depth > limit {
					return i, false
				}
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		j := i
		for j < len(b) {
			switch b[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				if j == i {
					return j, false
				}
				return j, true
			case '"':
				if markNext(b, j, w.lead) || markEnd(b, j, w.lead) {
					w.mark(b, j)
				}
			}
			j++
		}
		return j, j > i
	}
}

// docxEnds checks for .docx" at the opening and the closing quote of a
// string. The quotes in between are escaped: a backslash before each, so
// .docx" does not end there; nor at a closing quote after an escaped
// backslash.
func (w *markWalk) docxEnds(b []byte, open, close int) {
	if markEnd(b, open, w.lead) {
		w.mark(b, open)
	}
	if markEnd(b, close, w.lead) {
		w.mark(b, close)
	}
}

// skipString is skipString with marks: at the opening quote, and at every
// quote it stops at after that (escaped ones and the closing one), for the
// needles that start at a quote; and once it has found the end, for .docx"
// at the two ends, when that is wanted and an 'x' stands before one of them
// (docxEnds). That check sits at the exits: at every quote it cost about 4%
// on bodies dense with quotes, even when .docx" was not wanted.
func (w *markWalk) skipString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	lead := w.lead
	if markNext(b, i, lead) {
		lead = w.mark(b, i)
	}
	j := i + 1
	for {
		q := -1
		for end := j + swarHop; j < end && j+8 <= len(b); j += 8 {
			x := binary.LittleEndian.Uint64(b[j:]) ^ (swarLo * '"')
			if t := (x - swarLo) &^ x & swarHi; t != 0 {
				q = j + bits.TrailingZeros64(t)>>3
				break
			}
		}
		if q < 0 {
			k := bytes.IndexByte(b[j:], '"')
			if k < 0 {
				return len(b), false
			}
			q = j + k
		}
		if markNext(b, q, lead) {
			lead = w.mark(b, q)
		}
		if c := b[q-1]; c != '\\' {
			if lead&leadDocx != 0 && (c == 'x' || i > 0 && b[i-1] == 'x') {
				w.docxEnds(b, i, q)
			}
			return q + 1, true
		}
		n := 0
		for p := q - 1; p > i && b[p] == '\\'; p-- {
			n++
		}
		if n%2 == 0 {
			if lead&leadDocx != 0 && i > 0 && b[i-1] == 'x' {
				w.docxEnds(b, i, q)
			}
			return q + 1, true
		}
		j = q + 1
	}
}
