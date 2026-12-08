package main

import (
	"bytes"
	"strconv"
	"strings"
)

// Tool-call history repair for chat requests to Gemini models.
//
// Copilot converts an OpenAI history to Gemini's and finds each tool result's
// function name through its tool_call_id. A call that never got a result, or
// a result whose id matches no call, fails the whole request with 400 "Tool
// name is required for Gemini requests". Clients leave such histories behind
// when a tool is interrupted, when the user types instead of answering an
// interactive tool, or when they trim old messages.
//
// The Gemini entry repairs the same shapes while translating (gemini_req.go).
// Here the body is passed through, so the repair works on spans: messages
// that stay are copied byte for byte, and a history that is already valid is
// not rewritten at all.

// isGeminiModel reports whether an upstream model name is a Gemini model.
func isGeminiModel(up string) bool { return strings.HasPrefix(up, "gemini") }

// msgKeys are the members of one chat message the repair looks at. With
// duplicate keys each is the last one, as in encoding/json and in the
// decoders upstream, so the repair judges the message they will see.
type msgKeys struct {
	role, calls, callID, content, name span
	bad                                bool // an object, but not one that parses member by member
}

func (k *msgKeys) isRole(b []byte, role string) bool { return strEquals(b, k.role, role) }

// scanMsg skips the array element at b[i] like skipValue and, when it is an
// object, notes the members above on the way. That is the same single pass
// over the element: values are skipped, never decoded. An object that does
// not parse member by member still gets its end by bracket counting, with no
// members and bad set.
func scanMsg(b []byte, i int) (k msgKeys, end int, ok bool) {
	if i >= len(b) || b[i] != '{' {
		end, ok = skipValue(b, i)
		return k, end, ok
	}
	j := skipWS(b, i+1)
	if j < len(b) && b[j] == '}' {
		return k, j + 1, true
	}
	for j < len(b) && b[j] == '"' {
		ke, sok := skipString(b, j)
		if !sok {
			break
		}
		key := b[j+1 : ke-1]
		if j = skipWS(b, ke); j >= len(b) || b[j] != ':' {
			break
		}
		j = skipWS(b, j+1)
		ve, vok := skipValue(b, j)
		if !vok {
			break
		}
		switch v := (span{j, ve}); string(key) {
		case "role":
			k.role = v
		case "tool_calls":
			k.calls = v
		case "tool_call_id":
			k.callID = v
		case "content":
			k.content = v
		case "name":
			k.name = v
		}
		if j = skipWS(b, ve); j >= len(b) {
			break
		}
		if b[j] == '}' {
			return k, j + 1, true
		}
		if b[j] != ',' {
			break
		}
		j = skipWS(b, j+1)
	}
	end, ok = skipValue(b, i)
	return msgKeys{bad: true}, end, ok
}

// hasToolTurn reports whether a chat message is a tool result or an assistant
// message with tool calls. This is the gate of the repair.
func (k *msgKeys) hasToolTurn(b []byte) bool {
	if k.isRole(b, "tool") {
		return true
	}
	if k.isRole(b, "assistant") && isArray(b, k.calls) {
		_, _, ok := nextElem(b[:k.calls.end], k.calls.start+1)
		return ok
	}
	return false
}

// chatTail walks the messages array once. It returns the initiator (see
// initiator) and whether any message takes part in tool calling.
func chatTail(b []byte, msgs span) (init string, toolTurns bool) {
	if !isArray(b, msgs) {
		return "user", false
	}
	arr := b[:msgs.end]
	var last msgKeys
	n := 0
	for i := msgs.start + 1; ; n++ {
		// element boundaries as in nextElem
		i = skipWS(arr, i)
		if i < len(arr) && arr[i] == ',' {
			i = skipWS(arr, i+1)
		}
		if i >= len(arr) || arr[i] == ']' {
			break
		}
		k, end, ok := scanMsg(arr, i)
		if !ok {
			break
		}
		if k.bad { // keep what field() used to find in such an element
			k.role = field(b, span{i, end}, "role")
		}
		last, i = k, end
		if !toolTurns {
			toolTurns = k.hasToolTurn(b)
		}
	}
	if n == 0 || last.isRole(b, "user") {
		return "user", toolTurns
	}
	return "agent", toolTurns
}

// histFix counts what one repair changed.
type histFix struct {
	added   int // placeholder results for calls that had none
	orphans int // tool results without a call, turned into user text
}

// sameString reports whether two JSON string literals hold the same value.
func sameString(b []byte, x, y span) bool {
	xi, yi := interior(b, x), interior(b, y)
	if bytes.IndexByte(xi, '\\') < 0 && bytes.IndexByte(yi, '\\') < 0 {
		return bytes.Equal(xi, yi)
	}
	return strValue(b, x) == strValue(b, y)
}

// usableID reports whether sp is a non-empty string literal. Ids of any other
// kind (missing, null, numbers, "") are not ones the repair can pair by.
func usableID(b []byte, sp span) bool { return isString(b, sp) && sp.end-sp.start > 2 }

// toolCallRef is one tool call of the history.
type toolCallRef struct {
	id   span // a non-empty string literal
	call span // the call object
	open bool // still waiting for its result
}

// repairToolHistory returns a replacement for the messages array at msgs in
// which every tool call has its result and every tool result has its call,
// or nil when the history already is like that.
//
//   - Calls stay open across assistant, system and developer messages (so
//     calls split over consecutive assistant messages, answered together,
//     are left alone). A call still open at the next user message, or at
//     the end, gets {"role":"tool","tool_call_id":id,"content":noResult}
//     there.
//   - A tool message whose tool_call_id matches no open call becomes a user
//     message "[tool result <name or id>] <content>". It is placed behind
//     the tool results it was among; while calls are open, behind their
//     results or placeholders.
//
// Anything the repair cannot judge makes it step aside and return nil: a
// message that is not a well-formed object, a call id or tool_call_id that
// is not a non-empty string, an array that does not parse to its end.
//
// Everything before the first change is copied as one block, whitespace
// included, and the output depends on the input alone, so a prompt cache
// keeps its prefix from turn to turn.
func repairToolHistory(b []byte, msgs span) ([]byte, histFix) {
	var fix histFix
	if !isArray(b, msgs) {
		return nil, histFix{}
	}
	var (
		out     []byte           // nil until the first change
		n       int              // messages emitted so far
		prevEnd = msgs.start + 1 // end of the last message kept before the first change
		calls   []toolCallRef    // every call so far
		nOpen   int
		orphans []byte // converted messages waiting for their place
		nOrphan int
	)
	begin := func() {
		if out == nil {
			out = make([]byte, 0, msgs.end-msgs.start+512)
			out = append(out, b[msgs.start:prevEnd]...)
		}
	}
	sep := func() {
		if n > 0 {
			out = append(out, ',')
		}
		n++
	}
	putOrphans := func() {
		if nOrphan > 0 {
			if n > 0 {
				out = append(out, ',')
			}
			out = append(out, orphans...)
			n += nOrphan
			orphans, nOrphan = orphans[:0], 0
		}
	}
	closeCalls := func() {
		for k := range calls {
			if !calls[k].open {
				continue
			}
			calls[k].open = false
			begin()
			sep()
			out = append(out, `{"role":"tool","tool_call_id":`...)
			out = append(out, b[calls[k].id.start:calls[k].id.end]...)
			out = append(out, `,"content":"`...)
			out = append(out, noResult...)
			out = append(out, `"}`...)
			fix.added++
		}
		nOpen = 0
		putOrphans()
	}
	arr := b[:msgs.end]
	closing := msgs.end - 1
	if b[closing] != ']' {
		return nil, histFix{}
	}
	for i, first := msgs.start+1, true; ; first = false {
		if i = skipWS(arr, i); i == closing {
			break
		}
		if !first {
			if i > closing || arr[i] != ',' {
				return nil, histFix{}
			}
			i = skipWS(arr, i+1)
		}
		k, end, ok := scanMsg(arr, i)
		if !ok || k.bad || end > closing {
			return nil, histFix{}
		}
		el := span{i, end}
		i = end
		switch {
		case k.isRole(b, "tool"):
			if !usableID(b, k.callID) {
				return nil, histFix{}
			}
			// newest first: a result nearly always answers one of the last calls
			hit, known := -1, -1
			for c := len(calls) - 1; c >= 0 && hit < 0; c-- {
				if sameString(b, calls[c].id, k.callID) {
					if known < 0 {
						known = c
					}
					if calls[c].open {
						hit = c
					}
				}
			}
			if hit < 0 {
				// label: the function the id once belonged to, else the
				// message's own name, else the id
				label := k.callID
				if usableID(b, k.name) {
					label = k.name
				}
				if known >= 0 {
					if fn := field(b, field(b, calls[known].call, "function"), "name"); usableID(b, fn) {
						label = fn
					}
				}
				begin()
				if nOrphan > 0 {
					orphans = append(orphans, ',')
				}
				orphans = appendOrphanText(orphans, b, label, k.content)
				nOrphan++
				fix.orphans++
				continue
			}
			calls[hit].open = false
			nOpen--
		case k.isRole(b, "user"):
			closeCalls()
		default:
			if nOpen == 0 {
				putOrphans()
			}
		}
		if out == nil {
			n++
			prevEnd = el.end
		} else {
			sep()
			out = append(out, b[el.start:el.end]...)
		}
		if k.isRole(b, "assistant") && isArray(b, k.calls) {
			bad := false
			forEachElem(b, k.calls, func(call span) bool {
				id := field(b, call, "id")
				if bad = !usableID(b, id); bad {
					return false
				}
				calls = append(calls, toolCallRef{id: id, call: call, open: true})
				nOpen++
				return true
			})
			if bad {
				return nil, histFix{}
			}
		}
	}
	closeCalls()
	if out == nil {
		return nil, histFix{}
	}
	return append(out, ']'), fix
}

// appendOrphanText appends the user message that replaces a tool result
// without a call: "[tool result <label>] <content>". label is a string
// literal. String content and content parts are spliced in as they are;
// any other value is kept as its JSON text.
func appendOrphanText(dst, b []byte, label, c span) []byte {
	dst = append(dst, `{"role":"user","content":`...)
	if isArray(b, c) {
		dst = append(dst, `[{"type":"text","text":`...)
	}
	dst = append(dst, `"[tool result `...)
	dst = append(dst, interior(b, label)...)
	dst = append(dst, ']')
	switch {
	case isString(b, c):
		dst = append(dst, ' ')
		dst = append(dst, interior(b, c)...)
		dst = append(dst, '"')
	case isArray(b, c):
		dst = append(dst, `"}`...)
		if inner := bytes.TrimSpace(b[c.start+1 : c.end-1]); len(inner) > 0 {
			dst = append(dst, ',')
			dst = append(dst, inner...)
		}
		dst = append(dst, ']')
	case c.ok() && string(b[c.start:c.end]) != "null":
		dst = append(dst, ' ')
		dst = appendQuoted(dst, b[c.start:c.end])
		dst = append(dst, '"')
	default:
		dst = append(dst, '"')
	}
	return append(dst, '}')
}

// repairChatHistory applies repairToolHistory to a chat request for a Gemini
// model and records what it did. It returns nil when nothing changed.
func (s *server) repairChatHistory(ri *reqInfo, b []byte, msgs span) []byte {
	rep, fix := repairToolHistory(b, msgs)
	if rep == nil {
		return nil
	}
	s.stats.histRepaired.Add(1)
	s.stats.histResultsAdded.Add(uint64(fix.added))
	s.stats.histOrphans.Add(uint64(fix.orphans))
	logEvent("chat tool history repaired", "id", ri.requestID, "model", ri.upModel,
		"results_added", strconv.Itoa(fix.added), "orphan_results", strconv.Itoa(fix.orphans))
	return rep
}
