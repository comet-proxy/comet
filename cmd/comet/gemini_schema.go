package main

// Tool / response schema cleaning for the Gemini layer (DESIGN.md 13.7).
// Schemas are parsed into a small order-preserving tree, because Gemini
// generates structured output in property order and encoding/json maps would
// sort keys. Rules run over the whole tree until nothing changes.

import (
	"bytes"
	"math"
	"strconv"
	"strings"
)

type onode struct {
	kind byte // 'o' object, 'a' array, 's' scalar
	raw  []byte
	keys []string
	vals []*onode
	ix   map[string]int // key index, built once an object grows large; nil after a delete or rename
	dec  *string        // a string's value, once str decoded it (the rules ask on every visit)
}

// onodeIndexAt is the key count from which lookups use an index (a schema
// with very many keys would otherwise make parsing quadratic).
const onodeIndexAt = 32

const maxSchemaDepth = 64

func parseONode(b []byte, sp span, depth int) (*onode, bool) {
	if !sp.ok() || depth > maxSchemaDepth {
		return nil, false
	}
	switch b[sp.start] {
	case '{':
		n := &onode{kind: 'o'}
		ok := eachMember(b, sp, func(k []byte, v span) bool {
			c, ok := parseONode(b, v, depth+1)
			if !ok {
				return false
			}
			key := string(k)
			if bytes.IndexByte(k, '\\') >= 0 {
				lit := append(append([]byte{'"'}, k...), '"')
				if d, ok := appendUnquoted(nil, lit); ok {
					key = string(d)
				}
			}
			n.set(key, c)
			return true
		})
		return n, ok
	case '[':
		n := &onode{kind: 'a'}
		good := true
		forEachElem(b, sp, func(el span) bool {
			c, ok := parseONode(b, el, depth+1)
			if !ok {
				good = false
				return false
			}
			n.vals = append(n.vals, c)
			return true
		})
		return n, good
	default:
		return &onode{kind: 's', raw: b[sp.start:sp.end]}, true
	}
}

// schemaWork bounds the work of cleaning and writing one request's
// schemas. A rule can put one subschema in several places
// (items_beside_any_of gives each branch the same items node), so a tree of
// a few hundred nodes can stand for one of millions: each level of
// {"items":X,"anyOf":[{},{}]} doubles what the walk visits and what the
// output repeats, however wide or long the shared node is. So the budget
// counts what is read and written, not nodes:
//
//   - left, in units: a visit (walkSchema) takes one plus what the rules
//     read at the node (visitCost: its members, their elements or members,
//     the union branches' members and type names, a unit per value and
//     per 64 bytes of key or scalar); a node written (appendONode), a
//     name or property placed by propertyOrdering and an element moved by
//     a rule that reaches further down take one each; a tuple element
//     compared (commonSchema) one per node and per 64 bytes;
//   - out, in bytes: what appendONode writes (keys, scalars, punctuation),
//     the size of the schemas in the request and a little more
//     (schemaWorkFor): a tree writes about its size, a graph each path.
//
// Past either limit over is set and the walk and the writing stop; the
// translator answers 400. A nil *schemaWork does not count. For the units
// to bound the time, a visit must not do more than they count: the rules
// compare strings in place or decode them once (onode.str), and build a
// new list only when they change one.
type schemaWork struct {
	left int // units
	out  int // bytes
	over bool
}

// take spends n units; false once the budget is gone.
func (w *schemaWork) take(n int) bool {
	if w == nil {
		return true
	}
	if w.left < n {
		w.left, w.over = 0, true
		return false
	}
	w.left -= n
	return true
}

// write spends n bytes of output; false once they are gone.
func (w *schemaWork) write(n int) bool {
	if w == nil {
		return true
	}
	if w.out < n {
		w.out, w.over = 0, true
		return false
	}
	w.out -= n
	return true
}

func (w *schemaWork) spent() bool { return w != nil && w.over }

// appendONode writes n, a unit of w per node and the bytes written; it
// stops (output cut short) when w runs out.
func appendONode(dst []byte, n *onode, w *schemaWork) []byte {
	if !w.take(1) || !w.write(len(n.raw)+2) { // a scalar, or the brackets
		return dst
	}
	switch n.kind {
	case 'o':
		dst = append(dst, '{')
		for i, k := range n.keys {
			at := len(dst)
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, '"')
			dst = appendQuoted(dst, []byte(k))
			dst = append(dst, '"', ':')
			if !w.write(len(dst) - at) {
				return dst
			}
			if dst = appendONode(dst, n.vals[i], w); w.spent() {
				return dst
			}
		}
		return append(dst, '}')
	case 'a':
		dst = append(dst, '[')
		for i, v := range n.vals {
			if i > 0 {
				if !w.write(1) {
					return dst
				}
				dst = append(dst, ',')
			}
			if dst = appendONode(dst, v, w); w.spent() {
				return dst
			}
		}
		return append(dst, ']')
	}
	return append(dst, n.raw...)
}

func (n *onode) idx(k string) int {
	if n == nil || n.kind != 'o' {
		return -1
	}
	if len(n.keys) >= onodeIndexAt {
		if n.ix == nil {
			n.ix = make(map[string]int, len(n.keys))
			for i, kk := range n.keys {
				if _, dup := n.ix[kk]; !dup {
					n.ix[kk] = i
				}
			}
		}
		if i, ok := n.ix[k]; ok {
			return i
		}
		return -1
	}
	for i, kk := range n.keys {
		if kk == k {
			return i
		}
	}
	return -1
}

func (n *onode) get(k string) *onode {
	if i := n.idx(k); i >= 0 {
		return n.vals[i]
	}
	return nil
}

func (n *onode) set(k string, v *onode) {
	if i := n.idx(k); i >= 0 {
		n.vals[i] = v
		return
	}
	n.keys = append(n.keys, k)
	n.vals = append(n.vals, v)
	if n.ix != nil {
		n.ix[k] = len(n.keys) - 1
	}
}

func (n *onode) del(k string) bool {
	i := n.idx(k)
	if i < 0 {
		return false
	}
	n.ix = nil
	n.keys = append(n.keys[:i], n.keys[i+1:]...)
	n.vals = append(n.vals[:i], n.vals[i+1:]...)
	return true
}

func (n *onode) rename(from, to string) bool {
	i := n.idx(from)
	if i < 0 {
		return false
	}
	if n.idx(to) >= 0 {
		return n.del(from)
	}
	n.keys[i] = to
	n.ix = nil
	return true
}

func (n *onode) isStr() bool { return n != nil && n.kind == 's' && len(n.raw) > 0 && n.raw[0] == '"' }

// str is the value of a string node, decoded once (raw does not change),
// "" for other nodes.
func (n *onode) str() string {
	if !n.isStr() {
		return ""
	}
	if n.dec == nil {
		v := strValue(n.raw, span{0, len(n.raw)})
		n.dec = &v
	}
	return *n.dec
}

// strIs is n.str() == s without copying a string that has no escape.
func (n *onode) strIs(s string) bool {
	if n.isStr() && len(n.raw) >= 2 && n.dec == nil {
		if raw := n.raw[1 : len(n.raw)-1]; bytes.IndexByte(raw, '\\') < 0 {
			return string(raw) == s
		}
	}
	return n.str() == s
}

func strNode(s string) *onode { return &onode{kind: 's', raw: quoteJSON(s)} }
func objNode() *onode         { return &onode{kind: 'o'} }

func (n *onode) bytes() []byte { return appendONode(nil, n, nil) }

// bytesIn is bytes counted against w; nil when w ran out.
func (n *onode) bytesIn(w *schemaWork) []byte {
	b := appendONode(nil, n, w)
	if w.spent() {
		return nil
	}
	return b
}

// typeVals is the type keyword as a list: the node, when it is a string,
// or its elements, when an array (one holds the node); nil otherwise. The
// strings among them are the node's type names.
func (n *onode) typeVals(one *[1]*onode) []*onode {
	t := n.get("type")
	switch {
	case t == nil:
		return nil
	case t.isStr():
		one[0] = t
		return one[:]
	case t.kind == 'a':
		return t.vals
	}
	return nil
}

// hasType reports whether t is among the type names, without decoding
// them (the rules ask on every visit).
func (n *onode) hasType(t string) bool {
	var one [1]*onode
	for _, v := range n.typeVals(&one) {
		if v.isStr() && v.strIs(t) {
			return true
		}
	}
	return false
}

// hasTypeNames: the type keyword has a name.
func (n *onode) hasTypeNames() bool {
	var one [1]*onode
	for _, v := range n.typeVals(&one) {
		if v.isStr() {
			return true
		}
	}
	return false
}

// schema-valued positions
var (
	schemaMaps   = []string{"properties", "$defs", "definitions", "patternProperties"}
	schemaSingle = []string{"items", "additionalProperties", "not", "if", "then", "else", "contains"}
	schemaLists  = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
)

// walk visits every schema node; under is true anywhere below an anyOf or
// oneOf (not only its direct branches: a discriminated union keeps its enums
// in the branches' properties).
// Each visit takes visitCost units of w; the walk stops when w runs out (or
// fn spends the rest).
func walkSchema(n *onode, root, under bool, w *schemaWork, fn func(n *onode, root, inUnion bool)) {
	if n == nil || n.kind != 'o' || (w != nil && !w.take(visitCost(n))) {
		return
	}
	fn(n, root, under)
	for _, k := range schemaMaps {
		if m := n.get(k); m != nil && m.kind == 'o' {
			for _, v := range m.vals {
				if walkSchema(v, false, under, w, fn); w.spent() {
					return
				}
			}
		}
	}
	for _, k := range schemaSingle {
		if walkSchema(n.get(k), false, under, w, fn); w.spent() {
			return
		}
	}
	for _, k := range schemaLists {
		if l := n.get(k); l != nil && l.kind == 'a' {
			for _, v := range l.vals {
				if walkSchema(v, false, under || k == "anyOf" || k == "oneOf", w, fn); w.spent() {
					return
				}
			}
		}
	}
}

// visitCost is the units a visit of n takes: one, plus what layerA and
// layerB read there, a unit per value and per 64 bytes of key or scalar:
// n's members, the elements or members of each, and the members and type
// names of each union branch (items_beside_any_of asks each its type).
// What a rule reads further down it pays for itself. Computing it reads
// what it counts. Bytes no rule reads (deeper in default or examples) are
// only written: the write budget bounds them.
func visitCost(n *onode) int {
	units, raw := 1+len(n.vals), 0
	for i, v := range n.vals {
		units += len(v.vals)
		raw += len(n.keys[i]) + len(v.raw)
		for j, x := range v.vals {
			raw += len(x.raw)
			if v.kind == 'o' {
				raw += len(v.keys[j])
			}
		}
		if k := n.keys[i]; (k == "anyOf" || k == "oneOf") && v.kind == 'a' {
			for _, br := range v.vals {
				units += len(br.vals)
				if t := br.get("type"); t != nil {
					units += len(t.vals)
					raw += len(t.raw)
					for _, x := range t.vals {
						raw += len(x.raw)
					}
				}
			}
		}
	}
	return units + raw/64
}

var openAPIKeyRenames = [][2]string{
	{"any_of", "anyOf"}, {"one_of", "oneOf"}, {"all_of", "allOf"},
	{"additional_properties", "additionalProperties"}, {"prefix_items", "prefixItems"},
	{"property_ordering", "propertyOrdering"}, {"min_items", "minItems"}, {"max_items", "maxItems"},
}

// layerA: format conversion (OpenAPI subset -> JSON Schema), for every model.
func layerA(n *onode, root, _ bool, w *schemaWork) bool {
	changed := false
	for _, r := range openAPIKeyRenames {
		if n.rename(r[0], r[1]) {
			changed = true
		}
	}
	if t := n.get("type"); t != nil {
		if t.isStr() {
			s := t.str()
			if strings.EqualFold(s, "TYPE_UNSPECIFIED") {
				n.del("type")
				changed = true
			} else if l := strings.ToLower(s); l != s {
				n.set("type", strNode(l))
				changed = true
			}
		} else if t.kind == 'a' {
			for i, v := range t.vals {
				if v.isStr() {
					if l := strings.ToLower(v.str()); l != v.str() {
						t.vals[i] = strNode(l)
						changed = true
					}
				}
			}
		}
	}
	if nb := n.get("nullable"); nb != nil {
		n.del("nullable")
		changed = true
		if string(nb.raw) == "true" {
			if t := n.get("type"); t != nil && t.isStr() {
				n.set("type", &onode{kind: 'a', vals: []*onode{t, strNode("null")}})
			} else if a := n.get("anyOf"); a != nil && a.kind == 'a' {
				nul := objNode()
				nul.set("type", strNode("null"))
				a.vals = append(a.vals, nul)
			}
			if e := n.get("enum"); e != nil && e.kind == 'a' {
				e.vals = append(e.vals, &onode{kind: 's', raw: []byte("null")})
			}
		}
	}
	if po := n.get("propertyOrdering"); po != nil {
		// one unit of w per listed name and per property
		if props := n.get("properties"); props != nil && props.kind == 'o' && po.kind == 'a' && w.take(len(po.vals)+len(props.keys)) {
			// the listed properties in the listed order (a name listed twice
			// comes twice), then the others in their order; placed is the
			// set of names already in keys (a scan of keys per property was
			// quadratic)
			var keys []string
			var vals []*onode
			placed := make(map[string]struct{}, min(len(po.vals), len(props.keys)))
			for _, o := range po.vals {
				if i := props.idx(o.str()); i >= 0 {
					keys = append(keys, props.keys[i])
					vals = append(vals, props.vals[i])
					placed[props.keys[i]] = struct{}{}
				}
			}
			for i, k := range props.keys {
				if _, found := placed[k]; !found {
					keys = append(keys, k)
					vals = append(vals, props.vals[i])
				}
			}
			props.keys, props.vals = keys, vals
		}
		n.del("propertyOrdering")
		changed = true
	}
	if n.del("$schema") {
		changed = true
	}
	if n.del("propertyNames") {
		changed = true
	}
	if root && n.hasType("object") && n.get("properties") == nil {
		n.set("properties", objNode())
		changed = true
	}
	return changed
}

func isObjNode(n *onode) bool { return n != nil && n.kind == 'o' }

// layerB: shapes Copilot's Gemini models reject. Each rule only loosens.
func layerB(n *onode, root, inUnion bool, w *schemaWork) bool {
	changed := false
	if p := n.get("properties"); p != nil && p.kind != 'o' {
		n.del("properties")
		changed = true
	}
	if r := n.get("required"); r != nil && r.kind != 'a' {
		n.del("required")
		changed = true
	}
	if p := n.get("properties"); p != nil {
		for i, v := range p.vals {
			if v.kind != 'o' {
				s := objNode()
				s.set("type", strNode("string"))
				if v.isStr() {
					s.set("description", v)
				}
				p.vals[i] = s
				changed = true
			}
		}
	}
	// properties_no_type: properties without a type are rejected (top level,
	// under items, in a union branch alike; 2026-12-03 replay). Add object, the
	// author's intent; with items as well, split into object | array | any so
	// nothing that passed before is refused. A sibling anyOf is merged below
	// (root_union, any_of_beside_properties); a sibling oneOf / allOf may stay
	// beside a type.
	if n.get("properties") != nil && n.get("type") == nil && n.get("anyOf") == nil {
		if n.get("items") == nil || n.get("oneOf") != nil || n.get("allOf") != nil {
			n.set("type", strNode("object"))
		} else {
			obj := objNode()
			obj.set("type", strNode("object"))
			moveTypeKeys(n, obj, "object")
			arr := objNode()
			arr.set("type", strNode("array"))
			moveTypeKeys(n, arr, "array")
			n.set("anyOf", &onode{kind: 'a', vals: []*onode{obj, arr, objNode()}})
		}
		changed = true
	}
	// nested_union: a branch that is only {anyOf:[...]} is flattened
	for _, k := range []string{"anyOf", "oneOf"} {
		if l := n.get(k); l != nil && l.kind == 'a' {
			var out []*onode
			flat := false
			for _, br := range l.vals {
				if isObjNode(br) && len(br.keys) == 1 && (br.keys[0] == "anyOf" || br.keys[0] == "oneOf") && br.vals[0].kind == 'a' {
					if !w.take(len(br.vals[0].vals)) {
						return changed
					}
					out = append(out, br.vals[0].vals...)
					flat = true
				} else {
					out = append(out, br)
				}
			}
			if flat {
				l.vals = out
				changed = true
			}
		}
	}
	// root_union: merge union branches into one object
	if root {
		for _, k := range []string{"anyOf", "oneOf"} {
			if l := n.get(k); l != nil {
				props := n.get("properties")
				if props == nil || props.kind != 'o' {
					props = objNode()
				}
				if l.kind == 'a' {
					for _, br := range l.vals {
						if bp := br.get("properties"); isObjNode(bp) {
							if !w.take(len(bp.keys)) {
								return changed
							}
							for i, pk := range bp.keys {
								if props.idx(pk) < 0 {
									props.set(pk, bp.vals[i])
								}
							}
						}
					}
				}
				n.del(k)
				n.del("required")
				n.set("type", strNode("object"))
				n.set("properties", props)
				changed = true
			}
		}
	}
	// tuple_items
	tuple := false
	if pi := n.get("prefixItems"); pi != nil {
		n.del("prefixItems")
		if n.get("items") == nil || n.get("items").kind == 'a' {
			n.set("items", commonSchema(pi, w))
		}
		tuple = true
	}
	if it := n.get("items"); it != nil && it.kind == 'a' {
		n.set("items", commonSchema(it, w))
		tuple = true
	}
	if tuple {
		if n.get("type") == nil {
			n.set("type", strNode("array"))
		}
		changed = true
	}
	// items_no_type: items without a type are rejected (2026-12-03 replay; it
	// passed on 2026-11-23). JSON Schema reads it as "if an array, items apply;
	// otherwise anything", so rewrite it as exactly that: anyOf [array, rest].
	// Constraints for non-array values go to the second branch.
	// A sibling oneOf / allOf may stay beside the added anyOf (accepted, replay).
	if isObjNode(n.get("items")) && n.get("type") == nil && n.get("properties") == nil && n.get("anyOf") == nil {
		arr := objNode()
		arr.set("type", strNode("array"))
		moveTypeKeys(n, arr, "array")
		rest := objNode()
		for _, t := range []string{"string", "number", "object", "format", "value"} {
			moveTypeKeys(n, rest, t)
		}
		n.set("anyOf", &onode{kind: 'a', vals: []*onode{arr, rest}})
		changed = true
	}
	// items_beside_any_of: items without a type beside an anyOf (left, for one,
	// by any_of_beside_type below) is rejected. "If an array, items apply" holds
	// in every branch, so give each branch that is an array or untyped the array
	// constraints it lacks (accepted, replay) and drop them here.
	if isObjNode(n.get("items")) && n.get("type") == nil && n.get("properties") == nil {
		if a := n.get("anyOf"); a != nil && a.kind == 'a' {
			for _, br := range a.vals {
				if !isObjNode(br) || (br.get("type") != nil && !br.hasType("array")) {
					continue
				}
				for _, k := range schemaTypeKeys["array"] {
					if v := n.get(k); v != nil && br.get(k) == nil {
						br.set(k, v)
					}
				}
			}
			for _, k := range schemaTypeKeys["array"] {
				n.del(k)
			}
			changed = true
		}
	}
	// type_union_split: a type list with two or more non-null types including
	// array or object, or a non-object type carrying properties, is rejected;
	// the equivalent anyOf (one branch per type, each with its own constraints
	// and enum values) is accepted (2026-12-03 replay), also beside a oneOf /
	// allOf. A list of scalar types alone, or empty properties on a scalar
	// type, passes and is left as is. Before enum_on_array, so an enum on
	// ["string","array"] stays with the string branch.
	if types, split := typeUnionSplit(n); split && n.get("anyOf") == nil {
		alts := make([]*onode, 0, len(types))
		for _, t := range types {
			b := objNode()
			b.set("type", strNode(t))
			copyTypeKeys(n, b, t)
			copyValueKeys(n, b, t)
			alts = append(alts, b)
		}
		n.del("type")
		n.del("default")
		for _, ks := range schemaTypeKeys {
			for _, k := range ks {
				n.del(k)
			}
		}
		n.set("anyOf", &onode{kind: 'a', vals: alts})
		changed = true
	}
	// enum_on_array: string values move to items (created if missing) when
	// items can take them; otherwise the constraint is dropped
	if e := n.get("enum"); e != nil && n.hasType("array") {
		if e.kind == 'a' && allStrNodes(e) {
			it := n.get("items")
			if it == nil {
				it = objNode()
				it.set("type", strNode("string"))
				n.set("items", it)
			}
			if isObjNode(it) && it.get("enum") == nil && it.get("anyOf") == nil && it.get("oneOf") == nil &&
				(it.get("type") == nil || (it.get("type").isStr() && it.get("type").strIs("string"))) {
				it.set("enum", e)
				if it.get("type") == nil {
					it.set("type", strNode("string"))
				}
			}
		}
		n.del("enum")
		changed = true
	}
	// enum_empty_string (the list is built only when it changes: a shared
	// node is visited once per path)
	if e := n.get("enum"); e != nil && e.kind == 'a' {
		empty := func(v *onode) bool { return v.isStr() && v.strIs("") }
		if k := countNodes(e.vals, empty); k > 0 {
			changed = true
			if k == len(e.vals) {
				n.del("enum")
			} else {
				e.vals = dropNodes(e.vals, k, empty)
			}
		}
	}
	// items_on_non_array
	if n.get("items") != nil {
		if n.hasTypeNames() && !n.hasType("array") {
			n.del("items")
			changed = true
		}
	}
	// any_of_beside_properties (before any_of_beside_type)
	if a := n.get("anyOf"); a != nil && n.get("properties") != nil {
		props := n.get("properties")
		if a.kind == 'a' {
			for _, br := range a.vals {
				if bp := br.get("properties"); isObjNode(bp) {
					if !w.take(len(bp.keys)) {
						return changed
					}
					for i, pk := range bp.keys {
						if props.idx(pk) < 0 {
							props.set(pk, bp.vals[i])
						}
					}
				}
			}
		}
		n.del("anyOf")
		if n.get("type") == nil {
			n.set("type", strNode("object"))
		}
		changed = true
	}
	if n.get("anyOf") != nil && n.get("type") != nil {
		n.del("type")
		changed = true
	}
	// array_no_items; with a type list even an empty items is rejected
	if n.hasType("array") {
		typeList := n.get("type") != nil && n.get("type").kind == 'a'
		it := n.get("items")
		switch {
		case typeList && (it == nil || (isObjNode(it) && len(it.keys) == 0)):
			s := objNode()
			s.set("type", strNode("string"))
			n.set("items", s)
			changed = true
		case it == nil:
			n.set("items", objNode())
			changed = true
		}
	}
	// enum_no_type. Below a union, an enum without type is rejected whatever
	// its values: type it from the non-null values, or drop it when they are
	// mixed or a sibling anyOf forbids a type. Elsewhere it is accepted, and
	// typed when the values agree.
	if n.get("type") == nil {
		if e := n.get("enum"); e != nil && e.kind == 'a' {
			union := n.get("anyOf") != nil || n.get("oneOf") != nil
			if inUnion {
				if t := enumType(e, true); t == "" || union {
					n.del("enum")
				} else {
					n.set("type", strNode(t))
				}
				changed = true
			} else if t := enumType(e, false); t != "" && !union {
				n.set("type", strNode(t))
				changed = true
			}
		}
	}
	// required_unknown (as enum_empty_string)
	if r := n.get("required"); r != nil && r.kind == 'a' {
		props := n.get("properties")
		unknown := func(v *onode) bool { return props == nil || props.idx(v.str()) < 0 }
		if k := countNodes(r.vals, unknown); k > 0 {
			changed = true
			if k == len(r.vals) {
				n.del("required")
			} else {
				r.vals = dropNodes(r.vals, k, unknown)
			}
		}
	}
	return changed
}

// schemaTypeKeys: keywords that only mean something for one type
// (type_union_split / items_no_type sort them into branches). Number
// constraints also go to integer; format follows string, else number.
var schemaTypeKeys = map[string][]string{
	"array":  {"items", "prefixItems", "minItems", "maxItems", "uniqueItems", "contains"},
	"object": {"properties", "required", "additionalProperties", "minProperties", "maxProperties", "propertyNames", "patternProperties"},
	"string": {"minLength", "maxLength", "pattern"},
	"number": {"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"},
	"format": {"format"},
	"value":  {"enum", "const"}, // moved whole by items_no_type; split by value in copyValueKeys
}

var knownSchemaTypes = [...]string{"string", "number", "integer", "boolean", "array", "object", "null"}

// typeUnionSplit returns the branch types for type_union_split (deduplicated,
// in order), split=false when the node does not need it. It reads the type
// names in place: a list of them may be long, and shared (a visit per path).
func typeUnionSplit(n *onode) (types []string, split bool) {
	t := n.get("type")
	if t == nil {
		return nil, false
	}
	var seen [len(knownSchemaTypes)]bool
	nonNull := 0
	hasObject, hasArray := false, false
	var one [1]*onode
	for _, v := range n.typeVals(&one) {
		k := 0
		for k < len(knownSchemaTypes) && !(v.isStr() && v.strIs(knownSchemaTypes[k])) {
			k++
		}
		if k == len(knownSchemaTypes) || seen[k] {
			continue
		}
		seen[k] = true
		x := knownSchemaTypes[k]
		types = append(types, x)
		if x != "null" {
			nonNull++
		}
		hasObject = hasObject || x == "object"
		hasArray = hasArray || x == "array"
	}
	p := n.get("properties")
	props := p != nil && (p.kind != 'o' || len(p.keys) > 0)
	switch {
	case t.kind == 'a' && nonNull >= 2 && (hasObject || hasArray):
		if props && !hasObject {
			types = append(types, "object")
		}
		return types, true
	case props && len(types) >= 1 && !hasObject:
		return append(types, "object"), true
	}
	return nil, false
}

func copyTypeKeys(from, to *onode, t string) {
	keys := schemaTypeKeys[t]
	if t == "integer" {
		keys = schemaTypeKeys["number"]
	}
	if t == "string" || ((t == "number" || t == "integer") && !from.hasType("string")) {
		keys = append(append([]string(nil), keys...), schemaTypeKeys["format"]...)
	}
	for _, k := range keys {
		if v := from.get(k); v != nil {
			to.set(k, v)
		}
	}
}

func moveTypeKeys(from, to *onode, t string) {
	copyTypeKeys(from, to, t)
	for _, k := range schemaTypeKeys[t] {
		from.del(k)
	}
}

// copyValueKeys gives to the enum / const / default values of type t (none
// for null; an enum left empty is not set).
func copyValueKeys(from, to *onode, t string) {
	if t == "null" {
		return
	}
	if e := from.get("enum"); e != nil && e.kind == 'a' {
		var kept []*onode
		for _, v := range e.vals {
			if jsonValueIs(v, t) {
				kept = append(kept, v)
			}
		}
		if len(kept) > 0 {
			to.set("enum", &onode{kind: 'a', vals: kept})
		}
	}
	for _, k := range []string{"const", "default"} {
		if v := from.get(k); v != nil && jsonValueIs(v, t) {
			to.set(k, v)
		}
	}
}

// jsonValueIs reports whether v is a JSON value of type t (integer: whole).
func jsonValueIs(v *onode, t string) bool {
	switch v.kind {
	case 'o':
		return t == "object"
	case 'a':
		return t == "array"
	}
	r := string(v.raw)
	switch {
	case v.isStr():
		return t == "string"
	case r == "true" || r == "false":
		return t == "boolean"
	case r == "null":
		return t == "null"
	}
	// An out-of-range number (1e400) matches no type, so the split drops it:
	// the upstream rejects the literal itself (replay, 2026-12-04).
	f, err := strconv.ParseFloat(r, 64)
	return err == nil && (t == "number" || (t == "integer" && f == math.Trunc(f)))
}

// enumType is the JSON Schema type shared by all enum values, "" if mixed
// or empty. Integers alone give "integer".
// enumType is the type the enum values agree on, "" when they do not;
// without the nulls if skipNull.
func enumType(e *onode, skipNull bool) string {
	t := ""
	for _, v := range e.vals {
		if skipNull && v.kind == 's' && string(v.raw) == "null" {
			continue
		}
		var k string
		switch {
		case v.isStr():
			k = "string"
		case v.kind == 's' && (string(v.raw) == "true" || string(v.raw) == "false"):
			k = "boolean"
		case v.kind == 's' && string(v.raw) != "null":
			k = "integer"
			if bytes.ContainsAny(v.raw, ".eE") {
				k = "number"
			}
		default:
			return ""
		}
		switch {
		case t == "" || t == k:
		case (t == "integer" && k == "number") || (t == "number" && k == "integer"):
			k = "number"
		default:
			return ""
		}
		t = k
	}
	return t
}

// countNodes is how many of vals drop reports.
func countNodes(vals []*onode, drop func(*onode) bool) int {
	k := 0
	for _, v := range vals {
		if drop(v) {
			k++
		}
	}
	return k
}

// dropNodes is vals without the k that drop reports, in a new slice.
func dropNodes(vals []*onode, k int, drop func(*onode) bool) []*onode {
	out := make([]*onode, 0, len(vals)-k)
	for _, v := range vals {
		if !drop(v) {
			out = append(out, v)
		}
	}
	return out
}

// compareBytes appends n as appendONode writes it, to compare, not to
// output: it takes a unit of w per node and one per 64 bytes, as a visit
// does for what it reads, and nothing of the write budget, which is the
// output's (charged there, a tuple nested k deep counted k+1 times its
// size). Each level of nesting compares again and pays again.
func compareBytes(dst []byte, n *onode, w *schemaWork) []byte {
	if w == nil {
		return appendONode(dst, n, nil)
	}
	at := len(dst)
	c := schemaWork{left: w.left, out: math.MaxInt}
	dst = appendONode(dst, n, &c)
	w.left = c.left
	if c.over {
		w.left, w.over = 0, true
		return dst
	}
	w.take((len(dst) - at) / 64)
	return dst
}

func allStrNodes(e *onode) bool {
	for _, v := range e.vals {
		if !v.isStr() {
			return false
		}
	}
	return len(e.vals) > 0
}

// commonSchema merges positional item schemas into one: the distinct ones
// (by their bytes, the first of each kept), in order. seen is a set: a scan
// of the distinct ones per item was quadratic. Comparing the items takes
// units of w (compareBytes); when it runs out the result does not matter
// (the request fails).
func commonSchema(list *onode, w *schemaWork) *onode {
	var distinct []*onode
	seen := make(map[string]struct{}, len(list.vals))
	var buf []byte
	for _, v := range list.vals {
		b := compareBytes(buf[:0], v, w)
		if w.spent() {
			return objNode()
		}
		buf = b
		if _, dup := seen[string(b)]; !dup {
			seen[string(b)] = struct{}{}
			distinct = append(distinct, v)
		}
	}
	switch len(distinct) {
	case 0:
		return objNode()
	case 1:
		return distinct[0]
	}
	u := objNode()
	u.set("anyOf", &onode{kind: 'a', vals: distinct})
	return u
}

// cleanSchema runs the A layer (and the B layer when geminiRules) to a
// fixpoint, at most 8 rounds. unresolved reports rules still firing.
func cleanSchema(root *onode, geminiRules bool) (unresolved bool) {
	return cleanSchemaIn(root, geminiRules, nil)
}

// cleanSchemaIn is cleanSchema counting its visits against w; when w runs
// out it stops where it is (w.spent()).
func cleanSchemaIn(root *onode, geminiRules bool, w *schemaWork) (unresolved bool) {
	for round := 0; round < 8; round++ {
		changed := false
		walkSchema(root, true, false, w, func(n *onode, isRoot, inUnion bool) {
			if layerA(n, isRoot, inUnion, w) {
				changed = true
			}
			if geminiRules && layerB(n, isRoot, inUnion, w) {
				changed = true
			}
		})
		if w.spent() {
			return true
		}
		if !changed {
			return false
		}
	}
	return true
}
