package main

// The stream filters' line rewriting as it was before the rewritten line was
// built in buffers the filter reuses: idPinner.fixLine, pinResponse and
// pinItem, toolIndexer.fixLine (chatfix.go), and spliceLine. Kept word for word, apart from the names (and
// applyEdits is refApplyEdits from applyedits_equiv_test.go), as the
// reference for streamequiv_test.go. Nothing here calls the code it is the
// reference for.

import (
	"bytes"
	"strconv"
	"strings"
)

type refIDPinner struct {
	lineFilter
	ids    map[int64]string
	ckpt   map[int64][]byte // compaction encrypted_content from output_item.done
	respID string
	edits  []edit
}

func newRefIDPinner() *refIDPinner {
	p := &refIDPinner{ids: map[int64]string{}}
	p.lineFilter = lineFilter{want: pinnable, fix: p.fixLine}
	return p
}

// refSpliceLine puts a rewritten JSON payload back into its SSE line.
func refSpliceLine(line, js, fixed []byte, start int) []byte {
	out := make([]byte, 0, len(line)-len(js)+len(fixed))
	out = append(out, line[:start]...)
	out = append(out, fixed...)
	return append(out, line[start+len(js):]...)
}

func (p *refIDPinner) fixLine(line []byte) []byte {
	js := bytes.TrimSpace(line[5:])
	start := bytes.Index(line, js)
	if start < 0 {
		return line
	}
	var m [5]member
	if !scanTop(js, m[:], "type", "output_index", "item_id", "item", "response") {
		return line
	}
	p.edits = p.edits[:0]
	if resp := m[4].value; isObject(js, resp) {
		p.pinResponse(js, resp)
	}
	if idx, ok := intValue(js, m[1].value); ok {
		typ := strValue(js, m[0].value)
		switch {
		case typ == "response.output_item.added" || typ == "response.output_item.done":
			if isObject(js, m[3].value) {
				p.pinItem(js, m[3].value, idx, typ == "response.output_item.done")
			}
		case m[2].found():
			if want, known := p.ids[idx]; known && isString(js, m[2].value) && !strEquals(js, m[2].value, want) {
				p.edits = append(p.edits, edit{span: m[2].value, rep: quoteJSON(want)})
			}
		}
	}
	if len(p.edits) == 0 {
		return line
	}
	return refSpliceLine(line, js, refApplyEdits(js, p.edits, nil), start)
}

// pinResponse keeps the first response id and pins the snapshot's output items.
func (p *refIDPinner) pinResponse(js []byte, resp span) {
	if id := field(js, resp, "id"); isString(js, id) {
		switch {
		case p.respID == "":
			p.respID = strValue(js, id)
		case !strEquals(js, id, p.respID):
			p.edits = append(p.edits, edit{span: id, rep: quoteJSON(p.respID)})
		}
	}
	var i int64
	forEachElem(js, field(js, resp, "output"), func(el span) bool {
		if isObject(js, el) {
			p.pinItem(js, el, i, false)
		}
		i++
		return true
	})
}

// pinItem gives the item at output_index idx its pinned id, recording one on
// first sight, and keeps a compaction item's first completed ciphertext.
func (p *refIDPinner) pinItem(js []byte, item span, idx int64, done bool) {
	id := field(js, item, "id")
	want, known := p.ids[idx]
	if !known {
		if want = strValue(js, id); want == "" {
			want = "oi_" + strconv.FormatInt(idx, 10) + "_" + strings.ReplaceAll(newUUID(), "-", "")[:16]
		}
		p.ids[idx] = want
	}
	switch {
	case id.ok():
		if !strEquals(js, id, want) {
			p.edits = append(p.edits, edit{span: id, rep: quoteJSON(want)})
		}
	default:
		rep := append([]byte(`"id":`), quoteJSON(want)...)
		if j := skipWS(js, item.start+1); j < item.end && js[j] != '}' {
			rep = append(rep, ',')
		}
		p.edits = append(p.edits, edit{span: span{item.start + 1, item.start + 1}, rep: rep})
	}
	if !strEquals(js, field(js, item, "type"), "compaction") {
		return
	}
	enc := field(js, item, "encrypted_content")
	if !isString(js, enc) {
		return
	}
	if kept, ok := p.ckpt[idx]; ok {
		if !bytes.Equal(js[enc.start:enc.end], kept) {
			p.edits = append(p.edits, edit{span: enc, rep: kept})
		}
	} else if done {
		if p.ckpt == nil {
			p.ckpt = map[int64][]byte{}
		}
		p.ckpt[idx] = bytes.Clone(js[enc.start:enc.end])
	}
}

// toolIndexer renumbers streamed tool calls 0, 1, 2… in order of appearance.
type refToolIndexer struct {
	lineFilter
	idx   map[int64]int64
	edits []edit
}

func newRefToolIndexer() *refToolIndexer {
	t := &refToolIndexer{idx: map[int64]int64{}}
	t.lineFilter = lineFilter{want: func(b []byte) bool { return bytes.Contains(b, toolCallsKey) }, fix: t.fixLine}
	return t
}

func (t *refToolIndexer) fixLine(line []byte) []byte {
	js := bytes.TrimSpace(line[5:])
	start := bytes.Index(line, js)
	var m [1]member
	if start < 0 || !scanTop(js, m[:], "choices") {
		return line
	}
	t.edits = t.edits[:0]
	forEachElem(js, m[0].value, func(c span) bool {
		forEachElem(js, field(js, field(js, c, "delta"), "tool_calls"), func(k span) bool {
			sp := field(js, k, "index")
			up, ok := intValue(js, sp)
			if !ok {
				return true
			}
			want, seen := t.idx[up]
			if !seen {
				want = int64(len(t.idx))
				t.idx[up] = want
			}
			if want != up {
				t.edits = append(t.edits, edit{span: sp, rep: strconv.AppendInt(nil, want, 10)})
			}
			return true
		})
		return true
	})
	if len(t.edits) == 0 {
		return line
	}
	return refSpliceLine(line, js, refApplyEdits(js, t.edits, nil), start)
}
