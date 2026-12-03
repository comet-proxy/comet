package main

// Byte-level JSON scanning. Request bodies are never fully decoded on the hot
// path: we locate the few top-level values we care about and splice edits in
// as byte ranges. All helpers here are allocation-free.

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
)

const maxJSONDepth = 256

// span is a half-open byte range [start, end) into a buffer.
type span struct{ start, end int }

func (s span) ok() bool { return s.end > s.start }

func skipWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// skipString expects b[i] == '"' and returns the index just past the closing quote.
func skipString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	j := i + 1
	for {
		k := bytes.IndexByte(b[j:], '"')
		if k < 0 {
			return len(b), false
		}
		q := j + k
		// count preceding backslashes
		n := 0
		for p := q - 1; p > i && b[p] == '\\'; p-- {
			n++
		}
		if n%2 == 0 {
			return q + 1, true
		}
		j = q + 1
	}
}

// skipValue returns the index just past the JSON value starting at b[i].
// Containers are skipped by bracket counting (strings are skipped properly);
// nesting deeper than maxJSONDepth fails.
func skipValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch c := b[i]; c {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				var ok bool
				if i, ok = skipString(b, i); !ok {
					return i, false
				}
				continue
			case '{', '[':
				depth++
				if depth > maxJSONDepth {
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
		// number, true, false, null
		j := i
		for j < len(b) {
			switch b[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				if j == i {
					return j, false
				}
				return j, true
			}
			j++
		}
		return j, j > i
	}
}

// member describes one top-level object member: key start and value span.
type member struct {
	key   int // index of the key's opening quote
	value span
}

func (m member) found() bool { return m.value.ok() }

// scanTop walks the top-level object in b once and records, for each wanted
// key, the last occurrence (encoding/json semantics). Keys are compared on
// their raw bytes, so wanted keys must not need escaping.
func scanTop(b []byte, out []member, keys ...string) bool {
	for k := range out {
		out[k] = member{}
	}
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return false
	}
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return true
	}
	for i < len(b) {
		if b[i] != '"' {
			return false
		}
		ks := i
		ke, ok := skipString(b, i)
		if !ok {
			return false
		}
		key := b[ks+1 : ke-1]
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return false
		}
		i = skipWS(b, i+1)
		ve, ok := skipValue(b, i)
		if !ok {
			return false
		}
		for k, want := range keys {
			if k < len(out) && string(key) == want {
				out[k] = member{key: ks, value: span{i, ve}}
			}
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return false
		}
		if b[i] == '}' {
			return true
		}
		if b[i] != ',' {
			return false
		}
		i = skipWS(b, i+1)
	}
	return false
}

// nextElem iterates array elements: call with i = index just after '[' (or
// after the previous element). Returns the element span and the position to
// continue from; ok=false at the end of the array or on malformed input.
func nextElem(b []byte, i int) (span, int, bool) {
	i = skipWS(b, i)
	if i < len(b) && b[i] == ',' {
		i = skipWS(b, i+1)
	}
	if i >= len(b) || b[i] == ']' {
		return span{}, i, false
	}
	e, ok := skipValue(b, i)
	if !ok {
		return span{}, i, false
	}
	return span{i, e}, e, true
}

// lastElem returns the last element of the array at sp, and the first one.
func arrayEnds(b []byte, sp span) (first, last span, n int) {
	if !sp.ok() || b[sp.start] != '[' {
		return
	}
	arr := b[:sp.end]
	i := sp.start + 1
	for {
		el, next, ok := nextElem(arr, i)
		if !ok {
			return
		}
		if n == 0 {
			first = el
		}
		last = el
		n++
		i = next
	}
}

// strValue decodes a JSON string at sp. Fast path when there are no escapes.
func strValue(b []byte, sp span) string {
	if !sp.ok() || b[sp.start] != '"' || sp.end-sp.start < 2 {
		return ""
	}
	raw := b[sp.start+1 : sp.end-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw)
	}
	var s string
	_ = json.Unmarshal(b[sp.start:sp.end], &s)
	return s
}

// strEquals reports whether the JSON string at sp equals s (no-escape fast path).
func strEquals(b []byte, sp span, s string) bool {
	if !sp.ok() || b[sp.start] != '"' {
		return false
	}
	raw := b[sp.start+1 : sp.end-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw) == s
	}
	return strValue(b, sp) == s
}

// field finds a single key in the object at sp (relative positions converted back to absolute).
func field(b []byte, sp span, key string) span {
	if !sp.ok() || b[sp.start] != '{' {
		return span{}
	}
	var m [1]member
	if !scanTop(b[sp.start:sp.end], m[:], key) || !m[0].found() {
		return span{}
	}
	return span{sp.start + m[0].value.start, sp.start + m[0].value.end}
}

func isTrue(b []byte, sp span) bool {
	return sp.end-sp.start == 4 && string(b[sp.start:sp.end]) == "true"
}

// edit replaces [start,end) with rep.
type edit struct {
	span
	rep []byte
}

// deleteMember returns an edit removing a top-level member (key, value and one adjacent comma).
func deleteMember(b []byte, m member) edit {
	j := skipWS(b, m.value.end)
	if j < len(b) && b[j] == ',' {
		return edit{span: span{m.key, skipWS(b, j+1)}}
	}
	// last member: remove the preceding comma instead
	k := m.key - 1
	for k > 0 && (b[k] == ' ' || b[k] == '\t' || b[k] == '\n' || b[k] == '\r') {
		k--
	}
	if k >= 0 && b[k] == ',' {
		return edit{span: span{k, m.value.end}}
	}
	return edit{span: span{m.key, m.value.end}}
}

// applyEdits splices edits into b. Edits must not overlap. With no edits b is returned as is.
func applyEdits(b []byte, edits []edit, dst []byte) []byte {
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

// quoteJSON returns s as a JSON string literal.
func quoteJSON(s string) []byte {
	out, _ := json.Marshal(s)
	return out
}

// lastIntAfter finds the last occurrence of `"key":` in b and parses the integer after it.
func lastIntAfter(b []byte, key string) (int64, bool) {
	pat := make([]byte, 0, len(key)+3)
	pat = append(pat, '"')
	pat = append(pat, key...)
	pat = append(pat, '"', ':')
	i := bytes.LastIndex(b, pat)
	if i < 0 {
		return 0, false
	}
	j := skipWS(b, i+len(pat))
	k := j
	for k < len(b) && b[k] >= '0' && b[k] <= '9' {
		k++
	}
	if k == j {
		return 0, false
	}
	v, err := strconv.ParseInt(string(b[j:k]), 10, 64)
	return v, err == nil
}
