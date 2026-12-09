package main

// The single descent of gemini_req.go (descent.obj, arr, members, skip)
// against the skipping primitives they stand in for (skipValue,
// scanTop via fields, forEachElem, eachMember), on random JSON-like input
// that the top-level skipValue accepts, at every value start.

import (
	"math/rand"
	"testing"
)

var walkFrags = []string{
	"{", "}", "[", "]", ":", ",", " ", "\n", `"a"`, `"b"`, `"name"`, `"x\"y\\"`, `""`, "1", "-2.5e3", "true", "null",
	"t{", "n[", "x", `\`, `"{"`, `"]"`, `"a":`, `"b":`, `{"a":1}`, `[1,2]`, `{"b":[{"a":"s"}]}`, `"a":{`, `}}`, `]]`,
}

// walkRandDoc builds "[...]" from random fragments.
func walkRandDoc(r *rand.Rand) []byte {
	b := []byte{'['}
	for n := r.Intn(30); n >= 0; n-- {
		b = append(b, walkFrags[r.Intn(len(walkFrags))]...)
	}
	return append(b, ']')
}

// valueStarts lists the starts of every value the reference primitives
// reach inside the container at sp.
func valueStarts(b []byte, sp span, out []int) []int {
	switch {
	case isObject(b, sp):
		eachMember(b, sp, func(_ []byte, v span) bool {
			out = append(out, v.start)
			out = valueStarts(b, v, out)
			return true
		})
	case isArray(b, sp):
		forEachElem(b, sp, func(el span) bool {
			out = append(out, el.start)
			out = valueStarts(b, el, out)
			return true
		})
	}
	return out
}

var walkKeys = []string{"a", "b", "name"}

// walkDescend reads the value at b[at] with the walkers, entering objects
// and arrays at every level; it returns the end and ok, and appends to log
// what it saw: per object the members of walkKeys, per array the element spans.
func walkDescend(d *descent, at int, log *[]span) (int, bool) {
	b := d.b
	switch b[at] {
	case '{':
		var out [3]span
		end, ok := d.obj(at, walkKeys, out[:], func(k, v int) (int, bool, bool) {
			if b[v] == '{' || b[v] == '[' {
				e, ok := walkDescend(d, v, log)
				return e, ok, true
			}
			return 0, false, false
		})
		*log = append(*log, out[:]...)
		return end, ok
	case '[':
		var elems []span
		end, ok := d.arr(at, func(j int) (int, bool) {
			var e int
			var ok bool
			if b[j] == '{' || b[j] == '[' {
				e, ok = walkDescend(d, j, log)
			} else {
				e, ok = d.skip(j)
			}
			if ok {
				elems = append(elems, span{j, e})
			}
			return e, ok
		})
		*log = append(*log, span{-1, len(elems)})
		*log = append(*log, elems...)
		return end, ok
	}
	return d.skip(at)
}

// refDescend is walkDescend with the skipping primitives.
func refDescend(b []byte, at int, log *[]span) (int, bool) {
	end, ok := skipValue(b, at)
	sp := span{at, end}
	switch b[at] {
	case '{':
		var out [3]span
		if ok {
			fields(b, sp, out[:], walkKeys...)
			// nested logs come first, in the order walkDescend enters them: every
			// occurrence of an entered key, in member order, up to a malformed member
			eachMember(b, sp, func(k []byte, v span) bool {
				for _, want := range walkKeys {
					if string(k) == want && (b[v.start] == '{' || b[v.start] == '[') {
						refDescend(b, v.start, log)
					}
				}
				return true
			})
		}
		*log = append(*log, out[:]...)
	case '[':
		var elems []span
		if ok {
			forEachElem(b, sp, func(el span) bool {
				if b[el.start] == '{' || b[el.start] == '[' {
					refDescend(b, el.start, log)
				}
				elems = append(elems, el)
				return true
			})
		}
		*log = append(*log, span{-1, len(elems)})
		*log = append(*log, elems...)
	}
	return end, ok
}

func TestWalkersMatchSkippingPrimitives(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(3))
	checked, odd := 0, 0
	for n := 0; n < rounds(200000); n++ {
		doc := walkRandDoc(r)
		if e, ok := skipValue(doc, 0); !ok || e != len(doc) {
			continue
		}
		for _, at := range valueStarts(doc, span{0, len(doc)}, []int{0}) {
			if doc[at] != '{' && doc[at] != '[' {
				continue
			}
			var got, want []span
			d := descent{b: doc}
			ge, gok := walkDescend(&d, at, &got)
			we, wok := refDescend(doc, at, &want)
			if d.odd {
				odd++ // the translator reads such an element with the primitives
				continue
			}
			if ge != we || gok != wok {
				t.Fatalf("%q at %d: end %d %v, skipValue gives %d %v", doc, at, ge, gok, we, wok)
			}
			if !wok {
				continue
			}
			if len(got) != len(want) {
				t.Fatalf("%q at %d: walkers saw %v, the primitives %v", doc, at, got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("%q at %d: walkers saw %v, the primitives %v", doc, at, got, want)
				}
			}
			checked++
		}
	}
	if checked < rounds(20000) || odd < rounds(1000) {
		t.Fatalf("only %d values checked, %d odd", checked, odd)
	}
}
