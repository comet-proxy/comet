package main

// Gemini generateContent request -> Copilot /chat/completions (DESIGN.md 13.5).
// Large values (text, base64 image data, signatures) are copied as raw JSON
// string interiors and never decoded; only small structured parts are.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type gemAction uint8

const (
	gemGenerate gemAction = iota
	gemStreamGenerate
	gemCount
)

// gemReq is the per-request state the response side needs.
type gemReq struct {
	action          gemAction
	sse             bool
	includeThoughts bool
	names           map[string]string // upstream function name -> client name, only for renamed ones
	searchName      string            // emulated web search function ("" = off)
	msgsEnd         int               // offset of the messages array's closing ']' in the translated body
}

type gemOpts struct {
	clientModel  string
	upModel      string
	stream       bool
	stripParts   bool
	media        map[int][]cpart // prepared parts by part offset (media.go)
	attach       *server         // attachment-to-text converters (attach.go); nil: none
	search       bool            // emulate googleSearch (search.go)
	keepToolURLs bool            // leave data URL images in tool results as text (COMET_TOOL_RESULT_IMAGES=0)
}

type gemResult struct {
	g         gemReq
	initiator string
	vision    bool
	sess      uint64
}

type gemError struct {
	status int
	msg    string
}

func badArg(format string, a ...any) *gemError {
	return &gemError{status: 400, msg: fmt.Sprintf(format, a...)}
}

// --- intermediate chat messages; byte fields are escaped JSON string interiors ---

type cpart struct {
	img  bool
	text []byte
	mime string // images; svgMime on an SVG sent as text
	data []byte
}

type ccall struct {
	id, name string
	args     []byte // the args object as the client sent it, escaped when written; nil: {}
	seq      int
}

type cmsg struct {
	role      string // system, user, assistant, tool
	text      [][]byte
	rawText   bool // text holds raw JSON (a tool result object), escaped when written
	parts     []cpart
	calls     []ccall
	opaque    []byte
	opqOnCall bool
	toolID    string
	seq       int // tool messages: sequence of the call they answer
}

type pendCall struct {
	id, name string
	clientID bool
	seq      int
}

type nameMap struct {
	up    map[string]string
	taken map[string]string
	rev   map[string]string
}

func newNameMap() *nameMap {
	return &nameMap{up: map[string]string{}, taken: map[string]string{}, rev: map[string]string{}}
}

func sanitizeToolName(s string) string {
	b := make([]byte, 0, len(s)+1)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isLetter(c) || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b = append(b, c)
		} else {
			b = append(b, '_')
		}
	}
	if len(b) == 0 {
		b = append(b, '_')
	}
	if b[0] >= '0' && b[0] <= '9' {
		b = append([]byte{'_'}, b...)
	}
	if len(b) > 64 {
		b = b[:64]
	}
	return string(b)
}

func (m *nameMap) get(orig string) string {
	if u, ok := m.up[orig]; ok {
		return u
	}
	base := sanitizeToolName(orig)
	u := base
	for n := 2; ; n++ {
		if o, ok := m.taken[u]; !ok || o == orig {
			break
		}
		suf := "_" + strconv.Itoa(n)
		u = base
		if len(u)+len(suf) > 64 {
			u = u[:64-len(suf)]
		}
		u += suf
	}
	m.up[orig], m.taken[u] = u, orig
	if u != orig {
		m.rev[u] = orig
	}
	return u
}

// normCallID maps a client call id to one Copilot accepts; responses go
// through the same mapping so pairing still matches.
func normCallID(s string) string {
	if validCallID(s) {
		return s
	}
	return "call_" + strconv.FormatUint(hashStr(s), 16)
}

func validCallID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(isLetter(c) || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

type gtr struct {
	b          []byte
	o          gemOpts
	msgs       []cmsg
	pending    []pendCall
	names      *nameMap
	nameCount  map[string]int
	seq        int
	vision     bool
	lastModel  bool // previous content was a model turn (merge consecutive ones)
	jsonHint   []byte
	searchName string
	err        *gemError
}

var (
	textUnsupported = "[unsupported content omitted: "
	noResult        = []byte("(no result: this tool call was not completed)")
)

// translateGemini converts a Gemini request body into a chat completions body appended to dst.
func translateGemini(in, dst []byte, o gemOpts) ([]byte, gemResult, *gemError) {
	var res gemResult
	const (
		kContents = iota
		kSys
		kSys2
		kTools
		kToolCfg
		kToolCfg2
		kGen
		kGen2
		kCached
		kCached2
		kN
	)
	var m [kN]member
	if !scanTop(in, m[:], "contents", "systemInstruction", "system_instruction", "tools", "toolConfig", "tool_config",
		"generationConfig", "generation_config", "cachedContent", "cached_content") {
		return dst, res, badArg("request body is not a JSON object")
	}
	pick := func(a, b int) span {
		if m[a].found() {
			return m[a].value
		}
		return m[b].value
	}
	if pick(kCached, kCached2).ok() {
		return dst, res, badArg("cachedContent is not supported: Copilot caches prompts implicitly")
	}
	t := &gtr{b: in, o: o, names: newNameMap(), nameCount: map[string]int{}}

	// session key: raw client bytes, before translation
	sys := pick(kSys, kSys2)
	contents := m[kContents].value
	h := fnvAddStr(fnvOffset, "gemini")
	h = fnvAddStr(h, o.clientModel)
	if sys.ok() {
		h = fnvAdd(h, in[sys.start:min(sys.end, sys.start+2048)])
	}
	if first, _, n := arrayEnds(in, contents); n > 0 {
		h = fnvAdd(h, in[first.start:min(first.end, first.start+4096)])
	}
	if h == 0 {
		h = 1
	}
	res.sess = h

	if sys.ok() {
		t.system(sys)
	}
	toolsJSON, toolChoice, gerr := t.tools(m[kTools].value, pick(kToolCfg, kToolCfg2))
	if gerr != nil {
		return dst, res, gerr
	}
	if !isArray(in, contents) {
		return dst, res, badArg("contents is required and must be a list")
	}
	res.initiator = t.contents(contents)
	if t.err != nil {
		return dst, res, t.err
	}
	t.fillPending()
	gen, inclThoughts, gerr := t.genConfig(pick(kGen, kGen2))
	if gerr != nil {
		return dst, res, gerr
	}
	t.tailFixes()
	if t.jsonHint != nil {
		if len(t.msgs) > 0 && t.msgs[0].role == "system" {
			t.msgs[0].text = append(t.msgs[0].text, []byte(`\n\n`), t.jsonHint)
		} else {
			t.msgs = append([]cmsg{{role: "system", text: [][]byte{t.jsonHint}}}, t.msgs...)
		}
	}

	// serialise
	out := append(dst, `{"model":`...)
	out = append(out, quoteJSON(o.upModel)...)
	out = append(out, `,"messages":[`...)
	first := true
	for i := range t.msgs {
		if t.msgs[i].empty() {
			continue
		}
		if !first {
			out = append(out, ',')
		}
		first = false
		out = t.msgs[i].appendJSON(out)
	}
	res.g.msgsEnd = len(out) - len(dst)
	out = append(out, ']')
	if len(toolsJSON) > 0 {
		out = append(out, `,"tools":`...)
		out = append(out, toolsJSON...)
		if len(toolChoice) > 0 {
			out = append(out, `,"tool_choice":`...)
			out = append(out, toolChoice...)
		}
	}
	out = append(out, gen...)
	if o.stream || t.searchName != "" { // search rounds always stream upstream
		out = append(out, `,"stream":true,"stream_options":{"include_usage":true}`...)
	} else {
		out = append(out, `,"stream":false`...)
	}
	out = append(out, '}')

	res.vision = t.vision
	res.g.includeThoughts = inclThoughts
	res.g.searchName = t.searchName
	if len(t.names.rev) > 0 {
		res.g.names = t.names.rev
	}
	return out, res, nil
}

func (c *cmsg) empty() bool {
	switch c.role {
	case "user":
		return len(c.parts) == 0
	case "assistant":
		return len(c.calls) == 0 && textLen(c.text) == 0
	}
	return false
}

func textLen(t [][]byte) int {
	n := 0
	for _, x := range t {
		n += len(x)
	}
	return n
}

func (c *cmsg) appendJSON(out []byte) []byte {
	out = append(out, `{"role":"`...)
	out = append(out, c.role...)
	out = append(out, '"')
	switch c.role {
	case "system", "tool":
		if c.role == "tool" {
			out = append(out, `,"tool_call_id":`...)
			out = appendID(out, c.toolID)
		}
		out = append(out, `,"content":"`...)
		for _, t := range c.text {
			if c.rawText {
				out = appendQuoted(out, t)
			} else {
				out = append(out, t...)
			}
		}
		out = append(out, '"')
	case "user":
		if len(c.parts) == 1 && !c.parts[0].img {
			out = append(out, `,"content":"`...)
			out = append(out, c.parts[0].text...)
			out = append(out, '"')
			break
		}
		out = append(out, `,"content":[`...)
		for i, p := range c.parts {
			if i > 0 {
				out = append(out, ',')
			}
			if p.img {
				out = append(out, `{"type":"image_url","image_url":{"url":"data:`...)
				out = appendQuoted(out, []byte(p.mime))
				out = append(out, ";base64,"...)
				out = append(out, p.data...)
				out = append(out, `"}}`...)
			} else {
				out = append(out, `{"type":"text","text":"`...)
				out = append(out, p.text...)
				out = append(out, `"}`...)
			}
		}
		out = append(out, ']')
	case "assistant":
		if textLen(c.text) > 0 {
			out = append(out, `,"content":"`...)
			for _, t := range c.text {
				out = append(out, t...)
			}
			out = append(out, '"')
		} else {
			out = append(out, `,"content":null`...)
		}
		if len(c.calls) > 0 {
			out = append(out, `,"tool_calls":[`...)
			for i, k := range c.calls {
				if i > 0 {
					out = append(out, ',')
				}
				out = append(out, `{"id":`...)
				out = appendID(out, k.id)
				out = append(out, `,"type":"function","function":{"name":`...)
				out = appendID(out, k.name)
				out = append(out, `,"arguments":"`...)
				if k.args == nil {
					out = append(out, "{}"...)
				} else {
					out = appendQuoted(out, k.args)
				}
				out = append(out, `"}}`...)
			}
			out = append(out, ']')
		}
		if len(c.opaque) > 0 {
			out = append(out, `,"reasoning_opaque":"`...)
			out = append(out, c.opaque...)
			out = append(out, '"')
		}
	}
	return append(out, '}')
}

// system: a string, {parts:[{text}]} or {text}.
func (t *gtr) system(sp span) {
	b := t.b
	var texts [][]byte
	switch {
	case isString(b, sp):
		texts = append(texts, interior(b, sp))
	case isObject(b, sp):
		if tx := field(b, sp, "text"); isString(b, tx) {
			texts = append(texts, interior(b, tx))
		}
		forEachElem(b, field(b, sp, "parts"), func(p span) bool {
			if tx := field(b, p, "text"); isString(b, tx) && len(interior(b, tx)) > 0 {
				texts = append(texts, interior(b, tx))
			}
			return true
		})
	}
	if len(texts) == 0 {
		return
	}
	msg := cmsg{role: "system"}
	for i, x := range texts {
		if i > 0 {
			msg.text = append(msg.text, []byte(`\n\n`))
		}
		msg.text = append(msg.text, x)
	}
	t.msgs = append(t.msgs, msg)
}

// contents walks the conversation; returns the initiator.
func (t *gtr) contents(sp span) string {
	b := t.b
	initiator := "user"
	ci := 0
	forEachElem(b, sp, func(c span) bool {
		var cm [2]span
		fields(b, c, cm[:], "role", "parts")
		role, parts := strValue(b, cm[0]), cm[1]
		if role == "model" {
			t.model(parts)
			initiator = "agent"
		} else {
			hasFR := t.user(parts, ci)
			if hasFR {
				initiator = "agent"
			} else {
				initiator = "user"
			}
		}
		ci++
		return t.err == nil
	})
	return initiator
}

func (t *gtr) model(parts span) {
	b := t.b
	var msg *cmsg
	if t.lastModel && len(t.msgs) > 0 && t.msgs[len(t.msgs)-1].role == "assistant" {
		msg = &t.msgs[len(t.msgs)-1]
	} else {
		t.fillPending()
		t.msgs = append(t.msgs, cmsg{role: "assistant"})
		msg = &t.msgs[len(t.msgs)-1]
	}
	t.lastModel = true
	forEachElem(b, parts, func(p span) bool {
		const (
			kSig = iota
			kSig2
			kCall
			kCall2
			kThought
			kText
			kN
		)
		var pm [kN]span
		fields(b, p, pm[:], "thoughtSignature", "thought_signature", "functionCall", "function_call", "thought", "text")
		sig := either(pm[:], kSig, kSig2)
		fc := either(pm[:], kCall, kCall2)
		if fc.ok() {
			t.modelCall(msg, fc)
			if s := interior(b, sig); len(s) > 0 && (msg.opaque == nil || !msg.opqOnCall) {
				msg.opaque, msg.opqOnCall = s, true
			}
			return true
		}
		if s := interior(b, sig); len(s) > 0 && msg.opaque == nil {
			msg.opaque = s
		}
		if isTrue(b, pm[kThought]) {
			return true
		}
		if tx := pm[kText]; isString(b, tx) {
			msg.text = append(msg.text, interior(b, tx))
		}
		return true
	})
}

func (t *gtr) modelCall(msg *cmsg, fc span) {
	b := t.b
	var fm [3]span
	fields(b, fc, fm[:], "name", "args", "id")
	name := strValue(b, fm[0])
	var args []byte // escaped only when written (appendJSON)
	if a := fm[1]; isObject(b, a) {
		args = b[a.start:a.end]
	}
	if name == "" {
		// a nameless fragment right after an argument-less call belongs to it;
		// argument-less is what is written as {} (raw {} escapes to itself)
		if n := len(msg.calls); n > 0 && (msg.calls[n-1].args == nil || string(msg.calls[n-1].args) == "{}") && args != nil {
			msg.calls[n-1].args = args
		}
		return
	}
	up := t.names.get(name)
	cid := strValue(b, fm[2])
	clientID := cid != ""
	switch {
	case cid != "":
		cid = normCallID(cid)
	default:
		cid = "call_" + up + "_" + strconv.Itoa(t.nameCount[up])
	}
	t.nameCount[up]++
	t.seq++
	msg.calls = append(msg.calls, ccall{id: cid, name: up, args: args, seq: t.seq})
	t.pending = append(t.pending, pendCall{id: cid, name: up, clientID: clientID, seq: t.seq})
}

// fillPending answers every open call with a placeholder tool message.
func (t *gtr) fillPending() {
	for _, p := range t.pending {
		t.msgs = append(t.msgs, cmsg{role: "tool", toolID: p.id, text: [][]byte{noResult}, seq: p.seq})
	}
	t.pending = t.pending[:0]
}

// pair finds the pending call a functionResponse answers (DESIGN 13.5.5).
func (t *gtr) pair(id, name string) (pendCall, bool) {
	idx := -1
	if id != "" {
		id = normCallID(id)
		for i, p := range t.pending {
			if p.id == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			for i, p := range t.pending {
				if p.name == name && !p.clientID {
					idx = i
					break
				}
			}
		}
	} else {
		for i, p := range t.pending {
			if p.name == name {
				idx = i
				break
			}
		}
	}
	if idx < 0 && len(t.pending) > 0 {
		idx = 0
	}
	if idx < 0 {
		return pendCall{}, false
	}
	p := t.pending[idx]
	t.pending = append(t.pending[:idx], t.pending[idx+1:]...)
	return p, true
}

// user handles a user-side content; reports whether it carried function responses.
func (t *gtr) user(parts span, ci int) bool {
	b := t.b
	t.lastModel = false
	var tools []cmsg
	var up []cpart
	hasFR := false
	pi := 0
	forEachElem(b, parts, func(p span) bool {
		defer func() { pi++ }()
		if rep, ok := t.o.media[p.start]; ok {
			for _, c := range rep {
				if c.img {
					t.vision = true
				}
			}
			up = append(up, rep...)
			return true
		}
		var pm [kPartN]span
		fields(b, p, pm[:], partKeys[:]...)
		if fr := either(pm[:], kPartFR, kPartFR2); fr.ok() {
			hasFR = true
			var fm [4]span
			fields(b, fr, fm[:], "name", "response", "parts", "id")
			name := strValue(b, fm[0])
			upName := ""
			if name != "" {
				upName = t.names.get(name)
			}
			content, raw := frContent(b, fm[1])
			var imgs, files []cpart
			// screenshots a tool returned as data URL strings: images, not text
			// (as text a 3 MB screenshot counts as ~2 million tokens)
			if !t.o.keepToolURLs {
				if raw && hasCtl(content) {
					// only on raw bytes without control characters does the
					// search give what it gives on the escaped text (toolText)
					content, raw = appendQuoted(nil, content), false
				}
				if nc, found := extractDataURLImages(content); len(found) > 0 {
					content, imgs = nc, found
					t.vision = true
				}
			}
			forEachElem(b, fm[2], func(q span) bool {
				if rep, ok := t.o.media[q.start]; ok { // a rendered SVG
					for _, c := range rep {
						t.vision = t.vision || c.img
					}
					imgs = append(imgs, rep...)
					return true
				}
				var qm [kPartN]span
				fields(b, q, qm[:], partKeys[:]...)
				if p, ok := t.inline(&qm, ci, pi); ok {
					if p.img || p.mime == svgMime {
						imgs = append(imgs, p)
					} else {
						// a converted attachment (docx, text) or an unsupported-media
						// note: it follows the tool result, like images do
						files = append(files, p)
					}
				}
				return t.err == nil
			})
			if pc, ok := t.pair(strValue(b, fm[3]), upName); ok {
				tools = append(tools, cmsg{role: "tool", toolID: pc.id, text: [][]byte{content}, rawText: raw, seq: pc.seq})
			} else {
				txt := appendQuoted(nil, []byte("[tool result "+name+"] "))
				if raw {
					txt = appendQuoted(txt, content)
				} else {
					txt = append(txt, content...)
				}
				up = append(up, cpart{text: txt})
			}
			if len(files) > 0 {
				up = append(up, cpart{text: appendQuoted(nil, []byte("[file from tool "+name+"]"))})
				up = append(up, files...)
			}
			if len(imgs) > 0 {
				up = append(up, cpart{text: appendQuoted(nil, []byte("[image from tool "+name+"]"))})
				up = append(up, imgs...)
			}
			return true
		}
		if tx := pm[kPartText]; isString(b, tx) {
			if len(interior(b, tx)) > 0 {
				up = append(up, cpart{text: interior(b, tx)})
			}
			return true
		}
		if cp, ok := t.inline(&pm, ci, pi); ok {
			up = append(up, cp)
		}
		return t.err == nil
	})
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].seq < tools[j].seq })
	t.msgs = append(t.msgs, tools...)
	if len(up) > 0 {
		t.fillPending()
		t.msgs = append(t.msgs, cmsg{role: "user", parts: up})
	}
	return hasFR
}

// frContent: a single output/result/content string is used as is, else the
// whole response JSON. resp is the functionResponse's response member. With
// raw set, text is that JSON as the client sent it, to be escaped when it is
// written (appendQuoted), not copied here; otherwise it is escaped already.
func frContent(b []byte, resp span) (text []byte, raw bool) {
	if !resp.ok() {
		return []byte("{}"), false
	}
	if isObject(b, resp) {
		n := 0
		var only span
		var key string
		eachMember(b, resp, func(k []byte, v span) bool {
			n++
			only, key = v, string(k)
			return true
		})
		if n == 1 && (key == "output" || key == "result" || key == "content") && isString(b, only) {
			return interior(b, only), false
		}
	}
	if isString(b, resp) {
		return interior(b, resp), false
	}
	return b[resp.start:resp.end], true
}

// hasCtl reports whether raw holds a byte below 0x20.
//
// toolText: extractDataURLImages run on raw JSON R, with the text it returns
// escaped afterwards, gives the same bytes as when it is run on
// appendQuoted(R), provided R has no such byte. Escaping then only turns
// '"' into \" and '\' into \\. The search skips backslashes and stops at
// '"' in both forms, its "data:image" contains neither, and the trailing
// backslashes it gives back before a '"' are the escaped run plus the
// escape of the quote, so every cut falls on the image of the same raw
// position. A control byte becomes letters (\n, \u001d) that the escaped
// search reads as part of a media type or payload, or as the 'd' of
// "data:image"; those results are kept by escaping first, as before.
func hasCtl(raw []byte) bool {
	for _, c := range raw {
		if c < 0x20 {
			return true
		}
	}
	return false
}

// The members of a user-side part the translator reads, fetched with one scan
// (fields): the part kinds. inline reads the inlineData and fileData ones.
var partKeys = [...]string{"functionResponse", "function_response", "text", "inlineData", "inline_data", "fileData", "file_data"}

const (
	kPartFR = iota
	kPartFR2
	kPartText
	kPartInline
	kPartInline2
	kPartFile
	kPartFile2
	kPartN
)

// inline converts inlineData / fileData parts; pm holds the part's members
// (partKeys). ok=false for parts that carry nothing.
func (t *gtr) inline(pm *[kPartN]span, ci, pi int) (cpart, bool) {
	b := t.b
	if id := either(pm[:], kPartInline, kPartInline2); id.ok() {
		var im [5]span
		fields(b, id, im[:], "mimeType", "mime_type", "data", "displayName", "display_name")
		mime := strings.ToLower(strValue(b, either(im[:], 0, 1)))
		data := im[2]
		if mime == "" || mime == "application/octet-stream" {
			mime = sniffImageB64(interior(b, data), mime) // an image with no declared type is still an image
		}
		switch {
		case isSVGMime(mime):
			// upstreams take raster images only; rendered SVGs were replaced
			// in the media pass (svg.go)
			if dec, err := decodeB64(strValue(b, data)); err == nil {
				if text, ok := svgText(dec); ok {
					return cpart{text: text, mime: svgMime}, true
				}
			}
		case strings.HasPrefix(mime, "image/"):
			raw := interior(b, data)
			if len(raw) == 0 {
				return cpart{}, false
			}
			t.vision = true
			return cpart{img: true, mime: mime, data: raw}, true
		case strings.HasPrefix(mime, "text/") || mime == "application/json":
			dec, err := base64.StdEncoding.DecodeString(strValue(b, data))
			if err == nil && len(dec) <= 1<<20 {
				return cpart{text: appendQuoted(nil, dec)}, true
			}
		case t.o.attach != nil && t.o.attach.acceptsAttachment(mime):
			if dec, err := base64.StdEncoding.DecodeString(strValue(b, data)); err == nil {
				name := strValue(b, either(im[:], 3, 4))
				if text, ok := t.o.attach.attachmentText(mime, name, dec); ok {
					return cpart{text: text}, true
				}
			}
		}
		return t.unsupported(mime, ci, pi)
	}
	if fd := either(pm[:], kPartFile, kPartFile2); fd.ok() {
		var fm [2]span
		fields(b, fd, fm[:], "mimeType", "mime_type")
		mime := strValue(b, either(fm[:], 0, 1))
		if mime == "" {
			mime = "fileData"
		}
		return t.unsupported(mime, ci, pi)
	}
	return cpart{}, false
}

func (t *gtr) unsupported(mime string, ci, pi int) (cpart, bool) {
	if !t.o.stripParts {
		t.err = badArg("contents[%d].parts[%d]: %s is not supported by Copilot", ci, pi, mime)
		return cpart{}, false
	}
	return cpart{text: appendQuoted(nil, []byte(textUnsupported+mime+"]"))}, true
}

func (t *gtr) tailFixes() {
	hasText := false
	lastUser := -1
	last := -1
	for i := range t.msgs {
		c := &t.msgs[i]
		if c.empty() || c.role == "system" {
			continue
		}
		last = i
		switch c.role {
		case "user":
			lastUser = i
			for _, p := range c.parts {
				if !p.img && len(p.text) > 0 {
					hasText = true
				}
			}
		default:
			if textLen(c.text) > 0 {
				hasText = true
			}
		}
	}
	if !hasText {
		if lastUser >= 0 {
			t.msgs[lastUser].parts = append(t.msgs[lastUser].parts, cpart{text: []byte(".")})
		} else {
			t.msgs = append(t.msgs, cmsg{role: "user", parts: []cpart{{text: []byte(".")}}})
			last = len(t.msgs) - 1
		}
	}
	if last >= 0 && strings.HasPrefix(t.o.upModel, "gemini") {
		if c := t.msgs[last]; c.role == "assistant" && len(c.calls) == 0 {
			t.msgs = append(t.msgs, cmsg{role: "user", parts: []cpart{{text: []byte("Continue.")}}})
		}
	}
}

var builtinTools = map[string]string{
	"googlesearch": "googleSearch", "googlesearchretrieval": "googleSearchRetrieval", "codeexecution": "codeExecution",
	"urlcontext": "urlContext", "computeruse": "computerUse", "filesearch": "fileSearch", "googlemaps": "googleMaps",
}

// normKey lower-cases and drops underscores so camelCase and snake_case match.
func normKey(k []byte) string {
	out := make([]byte, 0, len(k))
	for _, c := range k {
		if c == '_' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out = append(out, c)
	}
	return string(out)
}

func normMembers(b []byte, obj span) map[string]span {
	m := map[string]span{}
	eachMember(b, obj, func(k []byte, v span) bool {
		m[normKey(k)] = v
		return true
	})
	return m
}

func (t *gtr) tools(toolsSp, cfgSp span) (toolsJSON, choice []byte, gerr *gemError) {
	b := t.b
	gemini := strings.HasPrefix(t.o.upModel, "gemini")
	builtin := ""
	searchTool := false
	type decl struct {
		up     string
		desc   span
		schema []byte
	}
	var decls []decl
	seen := map[string]bool{}
	forEachElem(b, toolsSp, func(tool span) bool {
		for k, v := range normMembers(b, tool) {
			if k == "functiondeclarations" {
				forEachElem(b, v, func(d span) bool {
					dm := normMembers(b, d)
					name := strValue(b, dm["name"])
					if name == "" || seen[name] {
						return true
					}
					seen[name] = true
					ps, ok := dm["parametersjsonschema"]
					if !ok {
						ps = dm["parameters"]
					}
					schema := []byte(`{"type":"object","properties":{}}`)
					if isObject(b, ps) {
						if n, ok := parseONode(b, ps, 0); ok {
							if cleanSchema(n, gemini) {
								logEvent("schema cleaning did not converge", "function", name)
							}
							if n.get("type") == nil && n.get("anyOf") == nil && n.get("oneOf") == nil {
								n.set("type", strNode("object"))
								if n.get("properties") == nil {
									n.set("properties", objNode())
								}
							}
							schema = n.bytes()
						}
					}
					decls = append(decls, decl{up: t.names.get(name), desc: dm["description"], schema: schema})
					return true
				})
			} else if bn, ok := builtinTools[k]; ok {
				if k == "googlesearch" || k == "googlesearchretrieval" {
					searchTool = true
				}
				if builtin == "" {
					builtin = bn
				}
			}
		}
		return true
	})
	if searchTool && t.o.search {
		name := "web_search"
		for _, d := range decls {
			if d.up == name {
				name = "comet_web_search"
			}
		}
		t.searchName = name
		decls = append(decls, decl{up: name, schema: []byte(searchSchema)})
		builtin = ""
	}
	if len(decls) == 0 {
		if builtin != "" {
			return nil, nil, badArg("tool %q is not available via Copilot", builtin)
		}
		return nil, nil, nil
	}

	// toolConfig.functionCallingConfig
	mode, allowed := "", []string(nil)
	if cfgSp.ok() {
		cm := normMembers(b, cfgSp)
		if fcc, ok := cm["functioncallingconfig"]; ok {
			fm := normMembers(b, fcc)
			mode = strings.ToUpper(strValue(b, fm["mode"]))
			forEachElem(b, fm["allowedfunctionnames"], func(el span) bool {
				if s := strValue(b, el); s != "" {
					allowed = append(allowed, t.names.get(s))
				}
				return true
			})
		}
	}
	keep := func(up string) bool { return true }
	if t.searchName != "" && len(decls) == 1 {
		mode = "" // only the emulated search: let the model decide
	}
	switch mode {
	case "NONE":
		choice = []byte(`"none"`)
	case "ANY":
		switch len(allowed) {
		case 0:
			choice = []byte(`"required"`)
		case 1:
			choice = append(append([]byte(`{"type":"function","function":{"name":`), quoteJSON(allowed[0])...), "}}"...)
		default:
			choice = []byte(`"required"`)
			set := map[string]bool{}
			for _, a := range allowed {
				set[a] = true
			}
			set[t.searchName] = true
			keep = func(up string) bool { return set[up] }
		}
	default:
		choice = []byte(`"auto"`)
	}
	out := []byte{'['}
	n := 0
	for _, d := range decls {
		if !keep(d.up) {
			continue
		}
		if n > 0 {
			out = append(out, ',')
		}
		n++
		out = append(out, `{"type":"function","function":{"name":`...)
		out = append(out, quoteJSON(d.up)...)
		if isString(b, d.desc) {
			out = append(out, `,"description":`...)
			out = append(out, b[d.desc.start:d.desc.end]...)
		} else if d.up == t.searchName {
			out = append(out, `,"description":`...)
			out = append(out, quoteJSON(searchFuncDescription)...)
		}
		out = append(out, `,"parameters":`...)
		out = append(out, d.schema...)
		out = append(out, "}}"...)
	}
	if n == 0 {
		return nil, nil, nil
	}
	return append(out, ']'), choice, nil
}

func usesMaxCompletionTokens(model string) bool {
	for _, p := range []string{"gpt-5", "o1", "o3", "o4"} {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (t *gtr) genConfig(sp span) (out []byte, includeThoughts bool, gerr *gemError) {
	if !sp.ok() {
		return nil, false, nil
	}
	b := t.b
	g := normMembers(b, sp)
	raw := func(k string) []byte {
		if v, ok := g[k]; ok && string(b[v.start:v.end]) != "null" {
			return b[v.start:v.end]
		}
		return nil
	}
	if v := raw("temperature"); v != nil {
		out = append(append(out, `,"temperature":`...), v...)
	}
	if v := raw("topp"); v != nil {
		out = append(append(out, `,"top_p":`...), v...)
	}
	if v := raw("maxoutputtokens"); v != nil {
		if usesMaxCompletionTokens(t.o.upModel) {
			out = append(out, `,"max_completion_tokens":`...)
		} else {
			out = append(out, `,"max_tokens":`...)
		}
		out = append(out, v...)
	}
	if v, ok := g["stopsequences"]; ok {
		switch {
		case isString(b, v):
			out = append(append(append(out, `,"stop":[`...), b[v.start:v.end]...), ']')
		case isArray(b, v) && !isNullOrEmptyArray(b, v):
			out = append(append(out, `,"stop":`...), b[v.start:v.end]...)
		}
	}
	if v := raw("candidatecount"); v != nil {
		if n, err := strconv.Atoi(string(v)); err == nil && n > 1 {
			return nil, false, badArg("candidateCount > 1 is not supported")
		}
	}
	forbidden := ""
	forEachElem(b, g["responsemodalities"], func(el span) bool {
		if s := strings.ToUpper(strValue(b, el)); s == "IMAGE" || s == "AUDIO" {
			forbidden = s
		}
		return true
	})
	if forbidden != "" {
		return nil, false, badArg("responseModalities %s is not supported", forbidden)
	}
	switch mime := strings.ToLower(strValue(b, g["responsemimetype"])); mime {
	case "", "text/plain":
	case "application/json":
		var schema []byte
		if v, ok := g["responsejsonschema"]; ok && isObject(b, v) {
			schema = b[v.start:v.end]
		} else if v, ok := g["responseschema"]; ok && isObject(b, v) {
			if n, ok := parseONode(b, v, 0); ok {
				cleanSchema(n, false)
				schema = n.bytes()
			}
		}
		if strings.HasPrefix(t.o.upModel, "gemini") {
			// Copilot ignores response_format for Gemini models (live test,
			// 2026-12-03), so the requirement also goes into the system prompt.
			hint := "Respond with only a single JSON value and nothing else: no prose, no markdown code fences."
			if schema != nil {
				hint += " It must conform to this JSON Schema: " + string(schema)
			}
			t.jsonHint = appendQuoted(nil, []byte(hint))
		}
		if schema == nil {
			out = append(out, `,"response_format":{"type":"json_object"}`...)
		} else {
			out = append(out, `,"response_format":{"type":"json_schema","json_schema":{"name":"response","schema":`...)
			out = append(out, schema...)
			out = append(out, "}}"...)
		}
	default:
		return nil, false, badArg("responseMimeType %q is not supported", mime)
	}
	if tc, ok := g["thinkingconfig"]; ok && isObject(b, tc) {
		tm := normMembers(b, tc)
		includeThoughts = isTrue(b, tm["includethoughts"])
		effort := ""
		if lv := strings.ToLower(strValue(b, tm["thinkinglevel"])); lv != "" {
			effort = strings.TrimPrefix(lv, "thinking_level_")
		} else if bs, ok := tm["thinkingbudget"]; ok {
			if n, err := strconv.Atoi(string(b[bs.start:bs.end])); err == nil {
				switch {
				case n < 0:
				case n <= 2048:
					effort = "low"
				case n <= 8192:
					effort = "medium"
				default:
					effort = "high"
				}
			}
		}
		if strings.HasPrefix(t.o.upModel, "gemini") {
			switch effort {
			case "none", "minimal":
				effort = "low"
			case "xhigh", "max":
				effort = "high"
			case "low", "medium", "high":
			default:
				effort = ""
			}
		} else if effort == "unspecified" {
			effort = ""
		}
		if effort != "" {
			out = append(out, `,"reasoning_effort":`...)
			out = append(out, quoteJSON(effort)...)
		}
	}
	return out, includeThoughts, nil
}

// randCallID makes an id for a response tool call that came without one.
func randCallID() string {
	return "call_" + strings.ReplaceAll(newUUID(), "-", "")[:24]
}

// minToolImageBytes: a tool-result data URL that decodes to less than this is
// left as text. Screenshots are kilobytes; literals in source code are tens of
// bytes.
const minToolImageBytes = 256

// toolImagePayload reports whether a tool-result data URL payload (escapes
// already removed) is an image worth moving: large enough, and its first bytes
// are an image header (a PNG must also give its size in IHDR). Only a prefix
// is decoded.
func toolImagePayload(p []byte) bool {
	if len(p)/4*3 < minToolImageBytes {
		return false
	}
	head := p[:min(len(p), 1024)]
	raw, err := base64.StdEncoding.DecodeString(string(head[:len(head)/4*4]))
	if err != nil || len(raw) < 12 {
		return false
	}
	if string(raw[4:8]) == "ftyp" { // ISO BMFF: HEIC / AVIF, which DetectContentType does not know
		switch string(raw[8:12]) {
		case "heic", "heix", "heif", "mif1", "msf1", "avif", "avis":
			return true
		}
		return false
	}
	mt := http.DetectContentType(raw)
	if !strings.HasPrefix(mt, "image/") {
		return false
	}
	if mt == "image/png" {
		return pngHeaderOK(raw)
	}
	return true
}

// pngHeaderOK: the first chunk is a 13-byte IHDR with a non-zero size. Read
// from the bytes, not image.DecodeConfig, which for a paletted PNG reads on to
// PLTE (up to 780 bytes) beyond the decoded prefix.
func pngHeaderOK(raw []byte) bool {
	return len(raw) >= 24 && string(raw[8:16]) == "\x00\x00\x00\x0dIHDR" &&
		binary.BigEndian.Uint32(raw[16:20]) > 0 && binary.BigEndian.Uint32(raw[20:24]) > 0
}

// sniffImageB64 returns the image type of a base64 payload from its first
// bytes, or def when it is not an image.
// bodyscan: bounded: the first 96 bytes of a payload
func sniffImageB64(b64 []byte, def string) string {
	head := bytes.ReplaceAll(b64[:min(len(b64), 96)], []byte(`\/`), []byte("/"))
	raw, err := base64.StdEncoding.DecodeString(string(head[:len(head)/4*4]))
	if err != nil || len(raw) == 0 {
		return def
	}
	if mt := http.DetectContentType(raw); strings.HasPrefix(mt, "image/") {
		return mt
	}
	return def
}

// extractDataURLImages moves "data:image/...;base64,..." URLs out of escaped
// JSON text (a tool result) into image parts, leaving "[image N attached]".
// The text may be escaped once or twice, so "\/" and "\\/" are read as "/".
// Only real images move: a tool result can also be source code the model read,
// with literals such as "data:image/png;base64,iVBORw0KGgo=" (a bare PNG
// signature) or a 1x1 GIF; moving those altered the source the model saw and
// sent a broken image upstream (internal proxy, 2026-12-03).
// bodyscan: hot: one pass over the text of each tool result of a Gemini request; the second scan only after a hit
func extractDataURLImages(text []byte) ([]byte, []cpart) {
	if !bytes.Contains(text, []byte("data:image")) {
		return text, nil
	}
	var out []byte
	var imgs []cpart
	i := 0
	for {
		j := bytes.Index(text[i:], []byte("data:image"))
		if j < 0 {
			break
		}
		j += i
		k := j + len("data:")
		var mime, payload []byte
		// media type up to ";base64,", with escaped slashes
		for k < len(text) && text[k] != ';' && len(mime) < 64 {
			if text[k] != '\\' {
				mime = append(mime, text[k])
			}
			k++
		}
		if !bytes.HasPrefix(text[k:], []byte(";base64,")) || !bytes.HasPrefix(mime, []byte("image/")) {
			out = append(out, text[i:j+5]...)
			i = j + 5
			continue
		}
		k += len(";base64,")
		for k < len(text) {
			c := text[k]
			switch {
			case c == '\\':
				k++ // escape before '/'
				continue
			case isLetter(c) || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=':
				payload = append(payload, c)
				k++
				continue
			}
			break
		}
		// a stray trailing backslash belongs to the next escape, not the payload
		for k > j && text[k-1] == '\\' {
			k--
		}
		if !toolImagePayload(payload) {
			out = append(out, text[i:k]...)
			i = k
			continue
		}
		imgs = append(imgs, cpart{img: true, mime: strings.ToLower(string(mime)), data: payload})
		out = append(out, text[i:j]...)
		out = append(out, "[image "+strconv.Itoa(len(imgs))+" attached]"...)
		i = k
	}
	if len(imgs) == 0 {
		return text, nil
	}
	return append(out, text[i:]...), imgs
}

// fields reads the members keys of the object at obj with one scan, as
// absolute spans in out (len(out) == len(keys) <= 8). It gives what one
// field(b, obj, key) call per key gives: the last occurrence of a key wins,
// a missing key is an empty span, and when obj is not an object or is
// malformed anywhere every key is empty, even the ones scanTop had already
// found before it stopped.
func fields(b []byte, obj span, out []span, keys ...string) {
	for i := range out {
		out[i] = span{}
	}
	if !obj.ok() || b[obj.start] != '{' {
		return
	}
	var m [8]member
	if !scanTop(b[obj.start:obj.end], m[:len(keys)], keys...) {
		return
	}
	for i := range out {
		if v := m[i].value; v.ok() {
			out[i] = span{obj.start + v.start, obj.start + v.end}
		}
	}
}

// either is field2 over the spans fields returned: out[a] when key a is
// present, else out[alt].
func either(out []span, a, alt int) span {
	if out[a].ok() {
		return out[a]
	}
	return out[alt]
}

// appendID appends a call id or an upstream function name as a JSON string.
// Both are made of [A-Za-z0-9_-] by construction (normCallID, the synthetic
// call_<name>_<n>, sanitizeToolName), which need no escaping, so they are
// appended as they are; anything else goes through quoteJSON as before
// (json.Marshal also escapes <, >, &, U+2028, U+2029 and invalid UTF-8,
// which appendQuoted does not).
func appendID(out []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(isLetter(c) || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return append(out, quoteJSON(s)...)
		}
	}
	out = append(out, '"')
	out = append(out, s...)
	return append(out, '"')
}
