package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
)

type reqInfo struct {
	ep        endpoint
	model     string // as sent by the client
	upModel   string // as sent upstream
	stream    bool
	multi     bool   // chat: the client asked for n > 1 choices
	maxOut    int64  // max_tokens / max_completion_tokens / max_output_tokens
	initiator string // "user" or "agent"
	vision    bool
	sess      uint64
	requestID string
	acct      *clientAcct // the client's own Copilot account

	gem *gemReq // Gemini translation state; nil on passthrough paths

	cacheKeyMissing bool    // responses: no prompt_cache_key from the client
	compact         bool    // POST /responses/compact, forwarded as is
	imgEdit         bool    // POST /images/edits (imagesapi.go)
	ctype           string  // images/edits: the client's multipart Content-Type, sent upstream as is
	modelSpan       span    // value span of "model"
	want            markSet // marker groups the pipeline asks for besides the image one
	marks           markSet // result of the marker pass
	marked          bool    // marks is valid for the current body
	edits           []edit
}

// indices into the top-level member scan
const (
	kModel = iota
	kStream
	kMessages
	kInput
	kSystem
	kInstructions
	kPromptCacheKey
	kMetadata
	kStop
	kTools
	kToolChoice
	kMaxTokens
	kMaxCompletion
	kMaxOutput
	kN
	kCount
)

var topKeys = [kCount]string{"model", "stream", "messages", "input", "system", "instructions", "prompt_cache_key", "metadata", "stop", "tools", "tool_choice", "max_tokens", "max_completion_tokens", "max_output_tokens", "n"}

var errBadJSON = errors.New("request body is not a JSON object")

// scanRequest makes one pass over the top-level object and fills ri. It never
// decodes large values: message arrays are only walked by element boundaries,
// once, by the top-level scan itself (ends holds what arrayEnds would return
// for messages and input). On a generation request whose marker pass has not
// run yet, the same pass also finds what ri.markers would (scanTopMarks), so
// the body is read once. The attachment group's three words without a quote
// take a pass of their own (attachWords) when scanMarks would take it: the
// proxy asks for that group with mkFile, so only for a body that may hold a
// file block and has no .docx" (markers.go). The proxy runs it on a fresh
// ri: once, and once more on the new bytes when attachment conversion
// replaces them.
func scanRequest(b []byte, ri *reqInfo, sessHeader string) error {
	var m [kCount]member
	var ends [kCount]arrEnds
	const walk = 1<<kMessages | 1<<kInput
	want := ri.want | imageMark(ri.ep)
	if !ri.marked && want != 0 && ri.ep != epCount && ri.ep != epEmbeddings {
		marks, ok := scanTopMarks(b, m[:], ends[:], walk, want, topKeys[:]...)
		if !ok {
			return errBadJSON
		}
		ri.marks, ri.marked = marks, true // what ri.markers below would find
	} else if !scanTopEnds(b, m[:], ends[:], walk, topKeys[:]...) {
		return errBadJSON
	}
	ri.modelSpan = m[kModel].value
	ri.model = strValue(b, m[kModel].value)
	ri.stream = isTrue(b, m[kStream].value)
	if n, ok := intValue(b, m[kN].value); ok && n > 1 {
		ri.multi = true
	}
	for _, k := range [3]int{kMaxTokens, kMaxCompletion, kMaxOutput} {
		if v, ok := intValue(b, m[k].value); ok {
			ri.maxOut = v
		}
	}
	if ri.ep == epCount {
		return nil
	}
	if ri.ep == epEmbeddings {
		// Copilot's /embeddings only accepts an array input (a string is a bare 400).
		// (the scan above succeeded, so m[kInput] is what a scan for "input" alone finds)
		if sp := m[kInput].value; sp.ok() && b[sp.start] == '"' {
			rep := make([]byte, 0, sp.end-sp.start+2)
			rep = append(append(append(rep, '['), b[sp.start:sp.end]...), ']')
			ri.edits = append(ri.edits, edit{span: sp, rep: rep})
		}
		return nil
	}

	// session key
	switch {
	case sessHeader != "":
		ri.sess = hashStr(sessHeader)
	case m[kPromptCacheKey].found():
		ri.sess = hashBytes(b[m[kPromptCacheKey].value.start:m[kPromptCacheKey].value.end])
	case m[kMetadata].found() && field(b, m[kMetadata].value, "user_id").ok():
		sp := field(b, m[kMetadata].value, "user_id")
		ri.sess = hashBytes(b[sp.start:sp.end])
	default:
		h := fnvAddStr(fnvOffset, ri.model)
		for _, k := range [2]int{kSystem, kInstructions} {
			if sp := m[k].value; sp.ok() {
				h = fnvAdd(h, b[sp.start:min(sp.end, sp.start+2048)])
			}
		}
		ck := kMessages
		if !m[ck].value.ok() {
			ck = kInput
		}
		if conv := m[ck].value; conv.ok() {
			if b[conv.start] == '[' {
				if first := ends[ck].first; first.ok() {
					h = fnvAdd(h, b[first.start:min(first.end, first.start+4096)])
				}
			} else {
				h = fnvAdd(h, b[conv.start:min(conv.end, conv.start+4096)])
			}
		}
		ri.sess = h
	}
	if ri.sess == 0 {
		ri.sess = 1
	}

	ri.initiator = initiator(b, ri.ep, &m, &ends)
	ri.vision = ri.markers(b)&imageMark(ri.ep) != 0

	switch ri.ep {
	case epChat:
		// Gemini models on Copilot reject a string "stop": wrap it in a list.
		if sp := m[kStop].value; sp.ok() && b[sp.start] == '"' {
			rep := make([]byte, 0, sp.end-sp.start+2)
			rep = append(rep, '[')
			rep = append(rep, b[sp.start:sp.end]...)
			rep = append(rep, ']')
			ri.edits = append(ri.edits, edit{span: sp, rep: rep})
		}
		// tool_choice without tools is a 400 on some Copilot models.
		if m[kToolChoice].found() && (!m[kTools].found() || isNullOrEmptyArray(b, m[kTools].value)) {
			ri.edits = append(ri.edits, deleteMember(b, m[kToolChoice]))
		}
	case epResponses:
		ri.cacheKeyMissing = !m[kPromptCacheKey].found()
	}
	return nil
}

func isNullOrEmptyArray(b []byte, sp span) bool {
	v := bytes.TrimSpace(b[sp.start:sp.end])
	if string(v) == "null" {
		return true
	}
	if len(v) >= 2 && v[0] == '[' && len(bytes.TrimSpace(v[1:len(v)-1])) == 0 {
		return true
	}
	return false
}

// FNV-1a, inlined so hashing never allocates.
const (
	fnvOffset uint64 = 14695981039346656037
	fnvPrime  uint64 = 1099511628211
)

func fnvAdd(h uint64, b []byte) uint64 {
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime
	}
	return h
}

func fnvAddStr(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime
	}
	return h
}

func hashStr(s string) uint64   { return fnvAddStr(fnvOffset, s) }
func hashBytes(b []byte) uint64 { return fnvAdd(fnvOffset, b) }

// initiator: "agent" when the turn continues tool work rather than being typed
// by the user (Copilot does not bill agent turns as premium requests).
// ends is arrayEnds of messages and input, from scanTopEnds.
// bodyscan: hot: messages only, and only the content of the last message
func initiator(b []byte, ep endpoint, m *[kCount]member, ends *[kCount]arrEnds) string {
	switch ep {
	case epChat:
		last, n := ends[kMessages].last, ends[kMessages].n
		if n == 0 {
			return "user"
		}
		if strEquals(b, field(b, last, "role"), "user") {
			return "user"
		}
		return "agent"
	case epResponses:
		sp := m[kInput].value
		if !sp.ok() || b[sp.start] == '"' {
			return "user"
		}
		last, n := ends[kInput].last, ends[kInput].n
		if n == 0 {
			return "user"
		}
		var lf [2]member // one pass over the last item, which can be large
		fieldsOf(b, last, lf[:], "role", "type")
		if strEquals(b, lf[0].value, "user") {
			if t := lf[1].value; !t.ok() || strEquals(b, t, "message") {
				return "user"
			}
		}
		return "agent"
	case epMessages:
		last, n := ends[kMessages].last, ends[kMessages].n
		if n == 0 {
			return "user"
		}
		var lf [2]member // one pass over the last message, which can be large
		fieldsOf(b, last, lf[:], "role", "content")
		if !strEquals(b, lf[0].value, "user") {
			return "agent"
		}
		if c := lf[1].value; c.ok() && c.end > c.start && b[c.start] == '[' &&
			scanMarks(b[c.start:c.end], mkToolResult) != 0 {
			return "agent"
		}
		return "user"
	}
	return "user"
}

// markers returns the result of the request's one marker pass (markers.go):
// the image marker of the endpoint, plus what the pipeline put in ri.want.
// scanRequest leaves it here from its own top-level scan (scanTopMarks) for
// every chat, responses and messages request; the image, unsupported-part
// and attachment gates all read it. Whoever replaces or rewrites the body
// clears ri.marked, so that a later call scans the new bytes.
// bodyscan: gated: a pass only while ri.marked is false and a group is wanted: scanRequest marks every chat, responses and messages request, embeddings want nothing, and the proxy asks nothing once it clears the mark
func (ri *reqInfo) markers(b []byte) markSet {
	if !ri.marked {
		ri.marks, ri.marked = scanMarks(b, ri.want|imageMark(ri.ep)), true
	}
	return ri.marks
}

// cacheKeyEdit injects prompt_cache_key right after the opening brace.
func cacheKeyEdit(b []byte, sess uint64) (edit, bool) {
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return edit{}, false
	}
	var k [8]byte
	for j := 0; j < 8; j++ {
		k[j] = byte(sess >> (56 - 8*j))
	}
	rep := []byte(`"prompt_cache_key":"comet-` + hex.EncodeToString(k[:]) + `"`)
	j := skipWS(b, i+1)
	if j < len(b) && b[j] != '}' {
		rep = append(rep, ',')
	}
	return edit{span: span{i + 1, i + 1}, rep: rep}, true
}

// --- rare paths below decode with encoding/json; they only run when a cheap pre-filter hits ---

// stripChatParts rewrites the messages array keeping only text and image_url
// content parts (all Copilot chat accepts). Returns the replacement for the
// messages value, or nil when nothing changed.
// bodyscan: gated: runs when the marker pass saw an unsupported part (mkParts)
func stripChatParts(b []byte, msgs span) []byte {
	var arr []json.RawMessage
	if err := json.Unmarshal(b[msgs.start:msgs.end], &arr); err != nil {
		return nil
	}
	changed := false
	for i, raw := range arr {
		var msg map[string]json.RawMessage
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		c, ok := msg["content"]
		if !ok || len(c) == 0 || c[0] != '[' {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(c, &parts) != nil {
			continue
		}
		kept := parts[:0:0]
		for _, p := range parts {
			var t struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(p, &t)
			if t.Type == "text" || t.Type == "image_url" {
				kept = append(kept, p)
			}
		}
		if len(kept) == len(parts) {
			continue
		}
		if len(kept) == 0 {
			kept = append(kept, json.RawMessage(`{"type":"text","text":"[unsupported content omitted]"}`))
		}
		nc, _ := json.Marshal(kept)
		msg["content"] = nc
		arr[i], _ = json.Marshal(msg)
		changed = true
	}
	if !changed {
		return nil
	}
	out, _ := json.Marshal(arr)
	return out
}

var staleReasoningMarker = []byte("does not belong to this connection")

// stripEncryptedReasoning drops encrypted_content from reasoning items in a
// Responses input array. Returns the whole new body, or nil if nothing changed.
// bodyscan: gated: runs after an upstream 401 about stale reasoning, before the one resend
func stripEncryptedReasoning(b []byte) []byte {
	var m [1]member
	if !scanTop(b, m[:], "input") || !m[0].found() || b[m[0].value.start] != '[' {
		return nil
	}
	var arr []json.RawMessage
	if json.Unmarshal(b[m[0].value.start:m[0].value.end], &arr) != nil {
		return nil
	}
	changed := false
	for i, raw := range arr {
		if !bytes.Contains(raw, []byte(`"encrypted_content"`)) {
			continue
		}
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		var t string
		_ = json.Unmarshal(item["type"], &t)
		if t != "reasoning" {
			continue
		}
		delete(item, "encrypted_content")
		arr[i], _ = json.Marshal(item)
		changed = true
	}
	if !changed {
		return nil
	}
	nv, _ := json.Marshal(arr)
	return applyEdits(b, []edit{{span: m[0].value, rep: nv}}, nil)
}

func itoa(n int) string { return strconv.Itoa(n) }
