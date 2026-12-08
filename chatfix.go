package main

import (
	"bytes"
	"strconv"
)

// Copilot's /chat/completions answers Claude models the way Anthropic lays
// out content blocks, which OpenAI clients do not expect:
//
//   - A complete response puts each block in a choice of its own: the text in
//     one, every tool call in another, all without "index". SDKs read
//     choices[0] and lose the tool calls; clients that show every choice
//     repeat the turn. mergeChoices folds them into one choice.
//   - A stream numbers tool calls by block, so after a text block the first
//     call has index 1. Clients that collect calls into an array by index
//     leave a hole at 0. toolIndexer renumbers them from 0.
//
// Neither applies when the client asked for n > 1.

// chatMergeMax bounds the complete answer read for mergeChoices; a larger one
// passes through as it came.
const chatMergeMax = 32 << 20

// mergeChoices returns body with its choices folded into one, or ok=false
// when there is nothing to fold.
func mergeChoices(body []byte) ([]byte, bool) {
	var m [1]member
	if !scanTop(body, m[:], "choices") || !isArray(body, m[0].value) {
		return nil, false
	}
	var choices []span
	forEachElem(body, m[0].value, func(c span) bool {
		if !isObject(body, c) {
			choices = nil
			return false
		}
		choices = append(choices, c)
		return true
	})
	if len(choices) < 2 {
		return nil, false
	}
	var (
		texts    []string
		calls    [][]byte
		reason   span // reasoning_text
		opaque   span // reasoning_opaque
		finish   span
		hasCalls bool
	)
	for _, c := range choices {
		msg := field(body, c, "message")
		if !isObject(body, msg) {
			return nil, false
		}
		if s := field(body, msg, "content"); isString(body, s) {
			if t := strValue(body, s); t != "" {
				texts = append(texts, t)
			}
		}
		forEachElem(body, field(body, msg, "tool_calls"), func(k span) bool {
			calls = append(calls, body[k.start:k.end])
			hasCalls = true
			return true
		})
		if s := field(body, msg, "reasoning_text"); !reason.ok() && isString(body, s) && len(interior(body, s)) > 0 {
			reason = s
		}
		if s := field(body, msg, "reasoning_opaque"); !opaque.ok() && isString(body, s) && len(interior(body, s)) > 0 {
			opaque = s
		}
		if f := field(body, c, "finish_reason"); isString(body, f) && (!finish.ok() || strEquals(body, f, "tool_calls")) {
			finish = f
		}
	}

	out := make([]byte, 0, len(body)+64)
	out = append(out, body[:m[0].value.start]...)
	out = append(out, `[{"index":0`...)
	if finish.ok() {
		out = append(out, `,"finish_reason":`...)
		out = append(out, body[finish.start:finish.end]...)
	}
	// keep the first choice's other members (content_filter_results, logprobs)
	eachMember(body, choices[0], func(key []byte, val span) bool {
		switch string(key) {
		case "index", "finish_reason", "message":
		default:
			out = append(out, `,"`...)
			out = append(out, key...)
			out = append(out, `":`...)
			out = append(out, body[val.start:val.end]...)
		}
		return true
	})
	out = append(out, `,"message":{"role":"assistant","content":`...)
	switch len(texts) {
	case 0:
		out = append(out, "null"...)
	case 1:
		out = append(out, quoteJSON(texts[0])...)
	default:
		var joined []byte
		for i, t := range texts {
			if i > 0 {
				joined = append(joined, "\n\n"...)
			}
			joined = append(joined, t...)
		}
		out = append(out, quoteJSON(string(joined))...)
	}
	if reason.ok() {
		out = append(out, `,"reasoning_text":`...)
		out = append(out, body[reason.start:reason.end]...)
	}
	if opaque.ok() {
		out = append(out, `,"reasoning_opaque":`...)
		out = append(out, body[opaque.start:opaque.end]...)
	}
	if hasCalls {
		out = append(out, `,"tool_calls":[`...)
		for i, k := range calls {
			if i > 0 {
				out = append(out, ',')
			}
			out = append(out, k...)
		}
		out = append(out, ']')
	}
	out = append(out, "}}]"...)
	return append(out, body[m[0].value.end:]...), true
}

// toolIndexer renumbers streamed tool calls 0, 1, 2… in order of appearance.
// A rewritten line is built in buffers the indexer reuses, as idPinner does:
// it is valid until the next fixLine, and lineFilter.feed copies it at once.
type toolIndexer struct {
	lineFilter
	idx   map[int64]int64
	edits []edit
	reps  []byte // the new indexes of one line, one after another
	fixed []byte // the payload with edits applied
	line  []byte // the rewritten line
}

var toolCallsKey = []byte(`"tool_calls"`)

func newToolIndexer() *toolIndexer {
	t := &toolIndexer{idx: map[int64]int64{}}
	t.lineFilter = lineFilter{want: func(b []byte) bool { return bytes.Contains(b, toolCallsKey) }, fix: t.fixLine}
	return t
}

func (t *toolIndexer) fixLine(line []byte) []byte {
	js := bytes.TrimSpace(line[5:])
	start := bytes.Index(line, js)
	var m [1]member
	if start < 0 || !scanTop(js, m[:], "choices") {
		return line
	}
	t.edits = t.edits[:0]
	t.reps = t.reps[:0]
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
				// Should reps grow, the edits made so far keep the old
				// array, whose bytes do not change.
				n := len(t.reps)
				t.reps = strconv.AppendInt(t.reps, want, 10)
				t.edits = append(t.edits, edit{span: sp, rep: t.reps[n:len(t.reps):len(t.reps)]})
			}
			return true
		})
		return true
	})
	if len(t.edits) == 0 {
		return line
	}
	t.fixed = applyEdits(js, t.edits, t.fixed)
	t.line = spliceLine(t.line, line, js, t.fixed, start)
	return t.line
}
