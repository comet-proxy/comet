package main

// Marker scans: the substring checks that gate the rare request paths, done
// in one pass (DESIGN.md 5.3, 6.8).
//
// bytes.Contains is the wrong tool for these on a JSON body. It looks for the
// needle's first byte and, once that byte turns up often without a match,
// switches to a general substring search for the rest of the buffer. A needle
// that starts with '"' makes that switch within the first few dozen bytes of
// any request, and the general search runs at about a twentieth of the speed
// (measured on arm64). Several gates, each with several needles, made that
// about eleven slow passes per chat request.
//
// scanMarks answers all of them from one walk over the quotes of the buffer.

import (
	"bytes"
	"encoding/binary"
	"math/bits"
)

// markSet is a set of marker groups. A group is present when any of its
// needles occurs anywhere in the buffer, exactly as bytes.Contains would say.
type markSet uint8

const (
	mkImageURL   markSet = 1 << iota // "image_url"                          chat: an image part
	mkInputImage                     // "input_image"                        responses: an image part
	mkTypeImage                      // "type":"image", "type": "image"      messages: an image block
	mkParts                          // "input_audio", "audio_url", "video_url", "type":"file", "type": "file"
	mkToolResult                     // "tool_result"
	mkAttach                         // .docx", wordprocessingml, application/octet-stream, application/zip
)

// markSpan is at least the length of the longest needle: a needle that
// touches a given byte lies within markSpan bytes of it on either side.
const markSpan = 32

// imageMark is the group that tells whether a body of this endpoint may hold
// an image.
func imageMark(ep endpoint) markSet {
	switch ep {
	case epChat:
		return mkImageURL
	case epResponses:
		return mkInputImage
	case epMessages:
		return mkTypeImage
	}
	return 0
}

// scanMarks reports which of the wanted groups occur in b. It stops as soon
// as all of them have been seen.
//
// All needles but three start with '"' or end with it, and none of those has
// a quote anywhere else but at its ends and around the colon of "type":"x".
// So every occurrence starts (or, for .docx", ends) at a quote, and looking
// at each quote of b once finds exactly what bytes.Contains finds. Bytes
// between quotes, base64 payloads above all, are skipped by IndexByte. The
// three other needles take a second pass (attachWords), only when mkAttach
// is wanted and .docx" did not already answer it.
func scanMarks(b []byte, want markSet) markSet {
	if want == 0 {
		return 0
	}
	var got markSet
	n := len(b)
	i := 0
	for {
		// Quotes that are close together, as in the structure of a JSON
		// document, are taken eight bytes at a time. After swarHop bytes
		// without one, IndexByte finds the next: it runs at tens of GB/s but
		// costs about 15 ns to enter, too much to pay at every quote.
		for miss := 0; i+8 <= n && miss < swarHop/8; i += 8 {
			x := binary.LittleEndian.Uint64(b[i:]) ^ (swarLo * '"')
			t := ^((x&swar7 + swar7) | x | swar7) // 0x80 in each byte of b[i:i+8] that is a quote, exactly
			if t == 0 {
				miss++
				continue
			}
			miss = 0
			for ; t != 0; t &= t - 1 {
				if hit := marksAt(b, i+bits.TrailingZeros64(t)>>3) & want; hit != 0 {
					if got |= hit; got == want {
						return got
					}
				}
			}
		}
		if i+8 > n { // the last few bytes
			for ; i < n; i++ {
				if b[i] == '"' {
					got |= marksAt(b, i) & want
				}
			}
			break
		}
		j := bytes.IndexByte(b[i:], '"')
		if j < 0 {
			break
		}
		i += j
	}
	if want&mkAttach != 0 && got&mkAttach == 0 && attachWords(b) {
		got |= mkAttach
	}
	return got
}

const swarLo, swarHi, swar7 = 0x0101010101010101, 0x8080808080808080, 0x7f7f7f7f7f7f7f7f

// nextByte returns the index of the first c in b[i:], or -1; pat is c in
// each of its eight bytes. Like the loop of scanMarks: the next swarHop bytes
// eight at a time, then IndexByte.
func nextByte(b []byte, i int, c byte, pat uint64) int {
	for end := i + swarHop; i < end && i+8 <= len(b); i += 8 {
		x := binary.LittleEndian.Uint64(b[i:]) ^ pat
		// the lowest set bit marks the first zero byte of x (bytes above it may be marked wrongly)
		if t := (x - swarLo) &^ x & swarHi; t != 0 {
			return i + bits.TrailingZeros64(t)>>3
		}
	}
	j := bytes.IndexByte(b[i:], c)
	if j < 0 {
		return -1
	}
	return i + j
}

const swarHop = 32

// marksAt returns the groups of the needles that start, or for .docx" end,
// at the quote b[p]. scanTopMarks (topmarks.go) skips the quotes at which no
// wanted needle can start or end (markNext): a new needle that starts at its
// quote needs its next two bytes in markLead, markLead2 and leadOf there,
// one that ends at it a check like that of .docx" (markEnd), and either
// goes in allNeedles (markers_test.go), against which TestMarkNextExact and
// TestMarkNextExactDocx check the filter.
func marksAt(b []byte, p int) markSet {
	var hit markSet
	if p >= 5 && b[p-1] == 'x' && string(b[p-5:p]) == ".docx" {
		hit = mkAttach
	}
	if p+1 >= len(b) {
		return hit
	}
	switch r := b[p+1:]; r[0] {
	case 'i':
		switch {
		case hasLit(r, `image_url"`):
			hit |= mkImageURL
		case hasLit(r, `input_image"`):
			hit |= mkInputImage
		case hasLit(r, `input_audio"`):
			hit |= mkParts
		}
	case 'a':
		if hasLit(r, `audio_url"`) {
			hit |= mkParts
		}
	case 'v':
		if hasLit(r, `video_url"`) {
			hit |= mkParts
		}
	case 't':
		if hasLit(r, `type":`) {
			r = r[len(`type":`):]
			if len(r) > 0 && r[0] == ' ' { // the two spellings: no space, or exactly one
				r = r[1:]
			}
			if hasLit(r, `"image"`) {
				hit |= mkTypeImage
			} else if hasLit(r, `"file"`) {
				hit |= mkParts
			}
		} else if hasLit(r, `tool_result"`) {
			hit |= mkToolResult
		}
	}
	return hit
}

func hasLit(b []byte, lit string) bool {
	return len(b) >= len(lit) && string(b[:len(lit)]) == lit
}

// attachWords reports whether b contains "wordprocessingml",
// "application/octet-stream" or "application/zip": one pass for the three,
// where bytes.Contains took one each and re-entered IndexByte at every 'a'
// and 'w' of the text.
// Each of them has a 'p' followed by a telling byte ("word-pr-ocessingml",
// "a-pp-lication/"), so every occurrence is found from that 'p'. Of the
// letters the three share (c i l n o p) it is the rarest in text; in base64
// any letter comes up once in 64 bytes.
//
// Each 'p' costs a few nanoseconds, so a body with more than one in sixteen
// bytes (no prose, no code, no base64) is handed to bytes.Contains, which is
// the faster of the two there: that is what the gate was before.
func attachWords(b []byte) bool {
	const word, app = "wordprocessingml", "application/"
	n := len(b)
	seen := 0
	for i := 0; i < n; {
		p := nextByte(b, i, 'p', swarLo*'p')
		if p < 0 {
			return false
		}
		if seen++; seen > 64+p>>4 {
			// every occurrence anchored before p has been checked; one
			// anchored at p or later starts within markSpan bytes before p
			rest := b[max(0, p-markSpan):]
			for _, nd := range [...]string{word, app + "octet-stream", app + "zip"} {
				// bodyscan: gated: only on a body with a 'p' in more than one of sixteen bytes
				if bytes.Contains(rest, []byte(nd)) {
					return true
				}
			}
			return false
		}
		i = p + 1
		if i >= n {
			return false
		}
		switch b[i] {
		case 'r': // word|p|rocessingml
			if p >= 4 && p+12 <= n && string(b[p-4:p+12]) == word {
				return true
			}
		case 'p': // a|p|plication/
			if p >= 1 && p+11 <= n && string(b[p-1:p+11]) == app {
				if r := b[p+11:]; hasLit(r, "octet-stream") || hasLit(r, "zip") {
					return true
				}
			}
		}
	}
	return false
}

// marksInEdits scans what edits wrote into out. out must be the result of
// applyEdits on these very edits: applyEdits sorts the slice in place, and
// the positions in out are computed from that order. Should the edits not be
// in order after all, the whole of out is scanned. When the body had none of the wanted groups before
// the edits, the result is exactly scanMarks(out, want): a needle that lies
// wholly in bytes carried over was in the old body too, so every needle of
// out touches an edit, and markSpan bytes on either side of what an edit
// wrote (or of the seam it left) cover it.
// bodyscan: gated: runs when a request has edits, over the bytes they wrote
func marksInEdits(out []byte, edits []edit, want markSet) markSet {
	var got markSet
	delta, prev := 0, 0
	for _, e := range edits {
		if e.start < prev || e.end < e.start || e.start+delta+len(e.rep) > len(out) {
			return scanMarks(out, want) // not what applyEdits left behind
		}
		prev = e.end
		start := e.start + delta
		end := start + len(e.rep)
		delta += len(e.rep) - (e.end - e.start)
		got |= scanMarks(out[max(0, start-markSpan):min(len(out), end+markSpan)], want)
	}
	return got
}
