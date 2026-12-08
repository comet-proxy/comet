package main

// Byte-level JSON scanning. Request bodies are never fully decoded on the hot
// path: we locate the few top-level values we care about and splice edits in
// as byte ranges. All helpers here are allocation-free.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/bits"
	"slices"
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
		// The next quote. Quotes that are close together (escaped ones in
		// code or JSON text) are found eight bytes at a time, as in
		// scanMarks; after swarHop bytes without one, IndexByte takes over,
		// so a long run without quotes (base64) still goes at memchr speed
		// without paying its entry cost at every escaped quote.
		q := -1
		for end := j + swarHop; j < end && j+8 <= len(b); j += 8 {
			x := binary.LittleEndian.Uint64(b[j:]) ^ (swarLo * '"')
			// the lowest set bit marks the first quote (bytes above it may be marked wrongly)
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
		if b[q-1] != '\\' { // q > i, and b[i] is the opening quote
			return q + 1, true
		}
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
	return skipValueDepth(b, i, maxJSONDepth)
}

// skipValueDepth is skipValue with nesting limited to limit levels.
func skipValueDepth(b []byte, i, limit int) (int, bool) {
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
	return scanTopEnds(b, out, nil, 0, keys...)
}

// arrEnds is what arrayEnds returns: the first and the last element of an
// array and the number of elements.
type arrEnds struct {
	first, last span
	n           int
}

// scanTopEnds is scanTop that also sets ends[k], for each wanted key k whose
// bit is set in walk (k < len(ends)), to arrayEnds of that key's value: of
// its last occurrence, zero when that value is not an array. Such an array
// is read once, element by element, instead of once by skipValue here and
// again by arrayEnds. The result, out and ends are exactly what scanTop and
// then arrayEnds give, malformed input included: where the element walk
// cannot vouch for that (see walkArray), the array is read the old way.
func scanTopEnds(b []byte, out []member, ends []arrEnds, walk uint64, keys ...string) bool {
	for k := range out {
		out[k] = member{}
	}
	for k := range ends {
		ends[k] = arrEnds{}
	}
	wantEnds := func(k int) bool { return k < len(ends) && k < 64 && walk&(1<<uint(k)) != 0 }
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
			if e, ve, ok = walkArray(b, i); !ok {
				// the old way: bracket counting, then the element walk inside it
				if ve, ok = skipValue(b, i); !ok {
					return false
				}
				e.first, e.last, e.n = arrayEnds(b, span{i, ve})
			}
		} else if ve, ok = skipValue(b, i); !ok {
			return false
		}
		for k, want := range keys {
			if k < len(out) && string(key) == want {
				out[k] = member{key: ks, value: span{i, ve}}
				if wantEnds(k) {
					ends[k] = e // zero when the value is not an array
				}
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

// walkArray reads the array at b[i] == '[' element by element, as arrayEnds
// does, and returns its ends and the index just past it. ok=false tells the
// caller to fall back to skipValue + arrayEnds; it is returned wherever the
// element walk and skipValue's bracket counting might disagree:
//
//   - the walk does not end at a ']' ("[1}", "[,,]", "[1 x", a truncated
//     element): arrayEnds then keeps what it collected before, while
//     skipValue may still accept the array;
//   - a container element nests maxJSONDepth levels: alone it passes, inside
//     the array bracket counting goes one level deeper and fails;
//   - a scalar element holds '"', '[' or '{', which bracket counting reads
//     as the start of a string or a container.
//
// Otherwise bracket counting from b[i] sees the '[' (depth 1), whitespace
// and commas, which it ignores, each container element exactly as skipValue
// on the element alone but one level deeper (so it is back at depth 1 on the
// same byte), each string element through the same skipString, each scalar
// as plain bytes, and then the closing ']' at depth 1: skipValue(b, i) is
// (end, true). Every element ends before that ']', and skipString, skipValue
// and nextElem read nothing past where they stop, so arrayEnds on span{i,
// end}, which cuts the buffer at end, sees the same elements.
func walkArray(b []byte, i int) (e arrEnds, end int, ok bool) {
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
			ve, ok = skipValueDepth(b, j, maxJSONDepth-1)
		case '"':
			ve, ok = skipString(b, j)
		default:
			ve, ok = skipValue(b, j)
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

// arrayEnds returns the first and the last element of the array at sp and
// the number of elements; after a malformed element, what came before it.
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
// bodyscan: bounded: one string literal, decoded only when it has escapes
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

// fieldsOf is field for several keys in one pass over the object at sp:
// out[k].value is field(b, sp, keys[k]) (span{} when absent or when the
// object is malformed), out[k].key the absolute index of that key.
func fieldsOf(b []byte, sp span, out []member, keys ...string) {
	if !sp.ok() || b[sp.start] != '{' || !scanTop(b[sp.start:sp.end], out, keys...) {
		for k := range out {
			out[k] = member{}
		}
		return
	}
	for k := range out {
		if out[k].found() {
			out[k].key += sp.start
			out[k].value = span{sp.start + out[k].value.start, sp.start + out[k].value.end}
		}
	}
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
// The edits are sorted by start in place. slices.SortFunc runs the same pdqsort
// as sort.Slice did (both are generated from one template, with the same
// comparisons and swaps), so edits with equal starts keep the order they had
// before, without sort.Slice's allocation.
func applyEdits(b []byte, edits []edit, dst []byte) []byte {
	if len(edits) == 0 {
		return b
	}
	if len(edits) > 1 {
		slices.SortFunc(edits, func(x, y edit) int { return x.start - y.start })
	}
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
// bodyscan: bounded: callers pass short strings (model names, messages)
func quoteJSON(s string) []byte {
	out, _ := json.Marshal(s)
	return out
}

// lastIntAfter finds the last occurrence of `"key":` in b and parses the integer after it.
// bodyscan: bounded: callers pass the 2 KiB tail window of a response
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

// eachMember calls fn for every member of the object at obj with the key's
// raw interior (no quotes) and the value span. Returns false on malformed input.
func eachMember(b []byte, obj span, fn func(key []byte, val span) bool) bool {
	if !obj.ok() || b[obj.start] != '{' {
		return false
	}
	i := skipWS(b, obj.start+1)
	if i < obj.end && b[i] == '}' {
		return true
	}
	for i < obj.end {
		if b[i] != '"' {
			return false
		}
		ke, ok := skipString(b, i)
		if !ok {
			return false
		}
		key := b[i+1 : ke-1]
		i = skipWS(b, ke)
		if i >= obj.end || b[i] != ':' {
			return false
		}
		i = skipWS(b, i+1)
		ve, ok := skipValue(b, i)
		if !ok {
			return false
		}
		if !fn(key, span{i, ve}) {
			return true
		}
		i = skipWS(b, ve)
		if i >= obj.end {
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

// field2 returns the value of key a, or of alt when a is absent.
func field2(b []byte, obj span, a, alt string) span {
	if sp := field(b, obj, a); sp.ok() {
		return sp
	}
	if alt == "" {
		return span{}
	}
	return field(b, obj, alt)
}

// appendQuoted appends raw bytes as the interior of a JSON string (no quotes).
func appendQuoted(dst, raw []byte) []byte {
	const hx = "0123456789abcdef"
	start := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, raw[start:i]...)
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hx[c>>4], hx[c&0xf])
		}
		start = i + 1
	}
	return append(dst, raw[start:]...)
}

// appendUnquoted appends the decoded bytes of the JSON string literal lit.
// bodyscan: bounded: one string literal, decoded only when it has escapes
func appendUnquoted(dst, lit []byte) ([]byte, bool) {
	if len(lit) < 2 || lit[0] != '"' || lit[len(lit)-1] != '"' {
		return dst, false
	}
	inner := lit[1 : len(lit)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return append(dst, inner...), true
	}
	var s string
	if json.Unmarshal(lit, &s) != nil {
		return dst, false
	}
	return append(dst, s...), true
}

// interior returns the raw bytes between the quotes of a string literal span.
func interior(b []byte, sp span) []byte {
	if !sp.ok() || b[sp.start] != '"' || sp.end-sp.start < 2 {
		return nil
	}
	return b[sp.start+1 : sp.end-1]
}

func isString(b []byte, sp span) bool { return sp.ok() && b[sp.start] == '"' }
func isObject(b []byte, sp span) bool { return sp.ok() && b[sp.start] == '{' }
func isArray(b []byte, sp span) bool  { return sp.ok() && b[sp.start] == '[' }

// forEachElem calls fn for each element of the array at sp.
func forEachElem(b []byte, sp span, fn func(el span) bool) {
	if !isArray(b, sp) {
		return
	}
	arr := b[:sp.end]
	i := sp.start + 1
	for {
		el, next, ok := nextElem(arr, i)
		if !ok || !fn(el) {
			return
		}
		i = next
	}
}

// intValue parses a non-negative JSON integer at sp.
func intValue(b []byte, sp span) (int64, bool) {
	if !sp.ok() || sp.end-sp.start > 18 {
		return 0, false
	}
	var v int64
	for _, c := range b[sp.start:sp.end] {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	return v, true
}

// lastStrAfter returns the string value of the last `"key":"..."` in b,
// skipping occurrences whose value is not a string (null). It never decodes
// escapes: it is meant for short enum-like values.
// bodyscan: bounded: callers pass the 2 KiB tail window of a response
func lastStrAfter(b []byte, key string) string {
	pat := make([]byte, 0, len(key)+3)
	pat = append(pat, '"')
	pat = append(pat, key...)
	pat = append(pat, '"', ':')
	end := len(b)
	for {
		i := bytes.LastIndex(b[:end], pat)
		if i < 0 {
			return ""
		}
		j := skipWS(b, i+len(pat))
		if j < len(b) && b[j] == '"' {
			if k := bytes.IndexByte(b[j+1:], '"'); k >= 0 && k <= 64 {
				return string(b[j+1 : j+1+k])
			}
		}
		end = i
	}
}
