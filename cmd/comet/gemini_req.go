package main

// Gemini generateContent request -> Copilot /chat/completions (DESIGN.md 11.5).
// Large values (text, base64 image data, signatures) are copied as raw JSON
// string interiors and never decoded; only small structured parts are.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"slices"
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
	partsKept    int             // parts readContent keeps per content: 0 is partsKept; tests keep fewer (-1: none)
	noToolCache  bool            // tests: translate the tools without toolCache
}

type gemResult struct {
	g         gemReq
	initiator string
	vision    bool
	sess      uint64
	maxOut    int64 // the output limit written to the body (what maxOutOf reads from it), 0 if none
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
	done     bool     // answered (pendQueue.take)
	next     [3]int32 // indexed: per list (pendByID...), the position of the next call in it, -1 at the end
}

// pendQueue holds the calls waiting for a result, in order. A result may
// answer any of them (pair), so taking one out of the middle only marks it
// done. With more than pendIndexAt calls waiting, the lookups pair makes go
// through lists of the calls in order, per id, per name, and per name of the
// calls without a client id, linked through pendCall.next, instead of a
// scan. Before, each result scanned the queue and closed the gap: quadratic
// in a turn with thousands of calls.
type pendQueue struct {
	calls []pendCall
	head  int                     // calls[:head] are done
	left  int                     // calls not done
	lists [3]map[string]pendChain // pendByID, pendByName, pendByAuto; nil until indexed
	seen  int                     // calls first looked at, for tests: pairing stays linear
}

const (
	pendByID = iota
	pendByName
	pendByAuto
	pendIndexAt = 16 // calls waiting from which they are indexed
)

// pendChain is a list of calls, by position: the first and the last. Calls
// that are done are dropped from the front as the list is read.
type pendChain struct{ first, last int32 }

func (q *pendQueue) add(p pendCall) {
	q.calls = append(q.calls, p)
	q.left++
	switch {
	case q.lists[0] != nil:
		q.index(len(q.calls) - 1)
	case q.left > pendIndexAt:
		for l := range q.lists {
			q.lists[l] = map[string]pendChain{}
		}
		for i := q.head; i < len(q.calls); i++ {
			if !q.calls[i].done {
				q.index(i)
			}
		}
	}
}

func (q *pendQueue) index(i int) {
	p := &q.calls[i]
	q.link(pendByID, p.id, i)
	q.link(pendByName, p.name, i)
	if !p.clientID {
		q.link(pendByAuto, p.name, i)
	}
}

// link appends calls[i] to list l of key.
func (q *pendQueue) link(l int, key string, i int) {
	q.calls[i].next[l] = -1
	c, ok := q.lists[l][key]
	if ok {
		q.calls[c.last].next[l] = int32(i)
		c.last = int32(i)
	} else {
		c = pendChain{int32(i), int32(i)}
	}
	q.lists[l][key] = c
}

// first returns the position of the first call not done that ok accepts:
// from list l of key (whose calls are those ok accepts) when indexed, else
// by a scan. -1 if none.
func (q *pendQueue) first(l int, key string, ok func(p *pendCall) bool) int {
	m := q.lists[l]
	if m == nil {
		for i := q.head; i < len(q.calls); i++ {
			q.seen++
			if p := &q.calls[i]; !p.done && ok(p) {
				return i
			}
		}
		return -1
	}
	c, found := m[key]
	if !found {
		return -1
	}
	i := c.first
	for q.seen++; i >= 0 && q.calls[i].done; q.seen++ {
		i = q.calls[i].next[l]
	}
	if i < 0 {
		delete(m, key)
		return -1
	}
	if i != c.first {
		c.first = i
		m[key] = c
	}
	return int(i)
}

// take marks calls[i] done and returns it.
func (q *pendQueue) take(i int) pendCall {
	q.calls[i].done = true
	q.left--
	for q.head < len(q.calls) && q.calls[q.head].done {
		q.head++
	}
	return q.calls[i]
}

func (q *pendQueue) reset() {
	q.calls, q.head, q.left = q.calls[:0], 0, 0
	q.lists = [3]map[string]pendChain{}
}

type nameMap struct {
	up    map[string]string
	taken map[string]string
	rev   map[string]string
	next  map[nameKey]int // the first suffix worth trying: every lower one of its width is taken
}

// nameKey: the suffixed names prefix_N with N of digits digits.
type nameKey struct {
	prefix string
	digits int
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
	if o, ok := m.taken[u]; ok && o != orig {
		// base_2, base_3, ...: the first one free. The base is cut to leave
		// room for the suffix, so names whose bases differ only past the cut
		// share suffixed names: they are kept per cut base and suffix width
		// (nameKey). Names are never given back, so the suffixes below
		// next[k] are still taken; starting there keeps any number of names
		// sharing a cut base linear (from 2 every time it was quadratic,
		// with a string built per try).
		if m.next == nil {
			m.next = map[nameKey]int{}
		}
		for digits, lo, hi := 1, 2, 10; ; digits, lo, hi = digits+1, hi, hi*10 {
			k := nameKey{base[:min(len(base), 64-1-digits)], digits}
			n := max(lo, m.next[k])
			for ; n < hi; n++ {
				u = k.prefix + "_" + strconv.Itoa(n)
				if o, ok := m.taken[u]; !ok || o == orig {
					break
				}
			}
			if n < hi {
				m.next[k] = n + 1
				break
			}
			m.next[k] = hi
		}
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
	pending    pendQueue
	names      *nameMap
	nameCount  map[string]int
	seq        int
	vision     bool
	lastModel  bool // previous content was a model turn (merge consecutive ones)
	jsonHint   []byte
	searchName string
	err        *gemError
	maxOut     int64      // maxOutputTokens as written by genConfig
	work       schemaWork // tool and response schema cleaning (schemaWorkFor)
	workOut    int        // the bytes work allowed, for the error
	// the tools in toolCache, as readGemini found them (gemBody)
	toolsKey   [32]byte
	keyed      bool
	toolValues int
	// the content being translated: where its parts are, the first keep
	// of them (readContent) and whether there are more (contentParts), and
	// the record a part past those is read into
	cur   curContent
	keep  int
	parts []partRec
	more  bool
	part  *partRec
}

var (
	textUnsupported = "[unsupported content omitted: "
	noResult        = []byte("(no result: this tool call was not completed)")
)

// translateGemini converts a Gemini request body into a chat completions body appended to dst.
func translateGemini(in, dst []byte, o gemOpts) ([]byte, gemResult, *gemError) {
	g, gerr := readGeminiWith(in, !o.noToolCache)
	if gerr != nil {
		return dst, gemResult{}, gerr
	}
	return g.translate(dst, o)
}

// translate is translateGemini on a body readGemini accepted.
func (g *gemBody) translate(dst []byte, o gemOpts) ([]byte, gemResult, *gemError) {
	var res gemResult
	in, m, pick := g.in, &g.m, g.pick
	t := &gtr{b: in, o: o, names: newNameMap(), nameCount: map[string]int{}, work: schemaWorkFor(g),
		toolsKey: g.toolsKey, keyed: g.keyed, toolValues: g.values}
	t.workOut = t.work.out
	if t.keep = partsKept; o.partsKept != 0 {
		t.keep = max(o.partsKept, 0)
	}

	// session key: raw client bytes, before translation
	sys := pick(gkSys, gkSys2)
	contents := m[gkContents].value
	h := fnvAddStr(fnvOffset, "gemini")
	h = fnvAddStr(h, o.clientModel)
	if sys.ok() {
		h = fnvAdd(h, in[sys.start:min(sys.end, sys.start+2048)])
	}
	if isArray(in, contents) {
		// the first element (arrayEnds walked them all to find the last as well)
		if first, _, ok := nextElem(in[:contents.end], contents.start+1); ok {
			h = fnvAdd(h, in[first.start:min(first.end, first.start+4096)])
		}
	}
	if h == 0 {
		h = 1
	}
	res.sess = h

	if sys.ok() {
		t.system(sys)
	}
	toolsJSON, toolChoice, gerr := t.tools(m[gkTools].value, pick(gkToolCfg, gkToolCfg2))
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
	gen, inclThoughts, gerr := t.genConfig(pick(gkGen, gkGen2))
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

	res.vision, res.maxOut = t.vision, t.maxOut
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
//
// Single descent (DESIGN 11.5): each content element is read once, entering
// its parts, their functionCall / functionResponse / inlineData objects and
// the response object, instead of skipping each value and reading it again
// one level down. What is read is collected first (readContent) and only
// then translated, so field's and forEachElem's semantics hold: the last
// occurrence of a key wins, a malformed object has no keys, an array yields
// the elements before a malformed one.
func (t *gtr) contents(sp span) string {
	initiator := "user"
	ci := 0
	arr := t.b[:sp.end] // bounded like forEachElem
	i := sp.start + 1
	for {
		// nextElem, entering the element instead of skipping it
		i = skipWS(arr, i)
		if i < len(arr) && arr[i] == ',' {
			i = skipWS(arr, i+1)
		}
		if i >= len(arr) || arr[i] == ']' {
			break
		}
		var cm [2]span
		d := descent{b: arr}
		end, ok := t.readContent(&d, i, &cm)
		if d.odd {
			// a bare token holding a bracket or a quote: the descent may not
			// match the skipping primitives, use them (malformed input only)
			if end, ok = skipValue(arr, i); ok {
				t.readContentSkipping(span{i, end}, &cm)
			}
		}
		if !ok {
			break
		}
		t.cur = curContent{arr: arr, parts: cm[1], skipping: d.odd}
		if strValue(arr, cm[0]) == "model" {
			t.model()
			initiator = "agent"
		} else {
			hasFR := t.user(ci)
			if hasFR {
				initiator = "agent"
			} else {
				initiator = "user"
			}
		}
		ci++
		if t.err != nil {
			break
		}
		i = end
	}
	return initiator
}

// The members of a part the translator reads: the part kinds (user side)
// and the model side's.
var partKeys = [...]string{"functionResponse", "function_response", "text", "inlineData", "inline_data", "fileData", "file_data",
	"thoughtSignature", "thought_signature", "functionCall", "function_call", "thought"}

const (
	kPartFR = iota
	kPartFR2
	kPartText
	kPartInline
	kPartInline2
	kPartFile
	kPartFile2
	kPartSig
	kPartSig2
	kPartCall
	kPartCall2
	kPartThought
	kPartN
)

var (
	contentKeys = [...]string{"role", "parts"}
	callKeys    = [...]string{"name", "args", "id"}
	frKeys      = [...]string{"name", "response", "parts", "id"}
	inlineKeys  = [...]string{"mimeType", "mime_type", "data", "displayName", "display_name"}
)

// partRec is what is read from one element of a content's parts. The nested
// records belong to the last occurrence of their key and mean something only
// while that key is present in m.
type partRec struct {
	sp   span
	m    [kPartN]span // members (partKeys); all empty when the part is malformed
	call [2][3]span   // functionCall, function_call members (callKeys)
	fr   [2]frRec     // functionResponse, function_response
	inl  [2][5]span   // inlineData, inline_data members (inlineKeys)
}

// frRec: a functionResponse's members, and what frContent needs to know of
// its response object: the number of members and the last one, as
// eachMember counts them (up to a malformed member).
type frRec struct {
	m    [4]span // frKeys
	n    int
	key  []byte
	last span
}

// pick returns the record of key a when a is present, else that of alt
// (field2's preference, as either).
func pick[T any](m *[kPartN]span, recs *[2]T, a int) *T {
	if m[a].ok() {
		return &recs[0]
	}
	return &recs[1]
}

// partsKept is how many parts of a content readContent keeps (gtr.keep;
// tests keep fewer, gemOpts.partsKept). A content with more is read once
// more, a part at a time, as it is translated (contentParts): kept, each
// part cost a partRec (688 bytes, in a slice grown by copying), and a
// 0.5 MiB content of {} parts allocated 583 MiB.
const partsKept = 64

// curContent is the content being translated: where its parts are
// (contentKeys' parts member, cm[1]) and how they were read.
type curContent struct {
	arr      []byte // the body, cut after contents (the descent's buffer)
	parts    span   // the last parts member; not an array: no parts
	skipping bool   // read with the skipping primitives (readContentSkipping)
}

// readContent reads the content element at d.b[i] into cm (contentKeys) and
// the first t.keep of its parts into t.parts, setting t.more when there
// are others. end and ok are what skipValue gives for the element, unless
// d.odd is set.
func (t *gtr) readContent(d *descent, i int, cm *[2]span) (int, bool) {
	b := d.b
	t.parts, t.more = t.parts[:0], false
	if b[i] != '{' {
		return d.skip(i)
	}
	return d.obj(i, contentKeys[:], cm[:], func(k, v int) (int, bool, bool) {
		if k != 1 {
			return 0, false, false
		}
		t.parts, t.more = t.parts[:0], false // a later "parts" replaces an earlier one
		if b[v] != '[' {
			return 0, false, false
		}
		end, ok := d.arr(v, func(at int) (int, bool) {
			if len(t.parts) == t.keep {
				t.more = true
				return d.part(at, t.scratch()) // read for its end only
			}
			t.parts = append(t.parts, partRec{})
			end, ok := d.part(at, &t.parts[len(t.parts)-1])
			if !ok {
				t.parts = t.parts[:len(t.parts)-1]
			}
			return end, ok
		})
		return end, ok, true
	})
}

// scratch is t.part, cleared, made on first use.
func (t *gtr) scratch() *partRec {
	if t.part == nil {
		t.part = new(partRec)
	}
	*t.part = partRec{}
	return t.part
}

// contentParts yields the parts of t.cur with their index: those in
// t.parts, or, when there were more than t.keep, every part read again
// into t.part the way it was read the first time (the descent, or the
// skipping primitives). The same bytes read the same way give the same
// parts, so translating them as they come is translating the list.
func (t *gtr) contentParts(yield func(int, *partRec) bool) {
	c := &t.cur
	if !isArray(c.arr, c.parts) {
		return
	}
	if !t.more {
		for i := range t.parts {
			if !yield(i, &t.parts[i]) {
				return
			}
		}
		return
	}
	pi := 0
	if c.skipping {
		forEachElem(t.b, c.parts, func(p span) bool {
			r := t.scratch()
			r.sp = p
			readPartSkipping(t.b, r)
			pi++
			return yield(pi-1, r)
		})
		return
	}
	// the loop of descent.arr, which after a stop would skip the array
	// again for an end not needed here
	d := descent{b: c.arr}
	b, j := c.arr, c.parts.start+1
	for {
		j = skipWS(b, j)
		if j < len(b) && b[j] == ',' {
			j = skipWS(b, j+1)
		}
		if j >= len(b) || b[j] == ']' {
			return
		}
		r := t.scratch()
		end, ok := d.part(j, r)
		if !ok {
			return
		}
		pi++
		if !yield(pi-1, r) {
			return
		}
		j = end
	}
}

// part reads the part at d.b[at] into r.
func (d *descent) part(at int, r *partRec) (int, bool) {
	b := d.b
	if b[at] != '{' {
		end, ok := d.skip(at)
		r.sp = span{at, end}
		return end, ok
	}
	end, ok := d.obj(at, partKeys[:], r.m[:], func(k, v int) (int, bool, bool) {
		switch k {
		case kPartCall, kPartCall2:
			rec := &r.call[k-kPartCall]
			*rec = [3]span{}
			if b[v] == '{' {
				end, ok := d.obj(v, callKeys[:], rec[:], nil)
				return end, ok, true
			}
		case kPartFR, kPartFR2:
			rec := &r.fr[k-kPartFR]
			*rec = frRec{}
			if b[v] == '{' {
				end, ok := d.obj(v, frKeys[:], rec.m[:], func(k, v int) (int, bool, bool) {
					if k != 1 { // response
						return 0, false, false
					}
					rec.n, rec.key, rec.last = 0, nil, span{}
					if b[v] != '{' {
						return 0, false, false
					}
					// eachMember's count: the members before a malformed one count
					end, ok := d.members(v, func(key []byte, at int) (int, bool) {
						ve, ok := d.skip(at)
						if ok {
							rec.n++
							rec.key, rec.last = key, span{at, ve}
						}
						return ve, ok
					})
					if !ok {
						end, ok = skipValue(b, v)
					}
					return end, ok, true
				})
				return end, ok, true
			}
		case kPartInline, kPartInline2:
			rec := &r.inl[k-kPartInline]
			*rec = [5]span{}
			if b[v] == '{' {
				end, ok := d.obj(v, inlineKeys[:], rec[:], nil)
				return end, ok, true
			}
		}
		return 0, false, false
	})
	r.sp = span{at, end}
	return end, ok
}

// readContentSkipping fills cm and t.parts as readContent does, with the
// skipping primitives the translator used before the single descent.
func (t *gtr) readContentSkipping(c span, cm *[2]span) {
	b := t.b
	t.parts, t.more = t.parts[:0], false
	fields(b, c, cm[:], contentKeys[:]...)
	forEachElem(b, cm[1], func(p span) bool {
		if len(t.parts) == t.keep {
			t.more = true // contentParts reads them all again
			return false
		}
		t.parts = append(t.parts, partRec{sp: p})
		readPartSkipping(b, &t.parts[len(t.parts)-1])
		return true
	})
}

// readPartSkipping fills r (r.sp set) with the skipping primitives.
func readPartSkipping(b []byte, r *partRec) {
	p := r.sp
	fields(b, p, r.m[:], partKeys[:]...)
	for j := range 2 {
		fields(b, r.m[kPartCall+j], r.call[j][:], callKeys[:]...)
		fields(b, r.m[kPartInline+j], r.inl[j][:], inlineKeys[:]...)
		fr := &r.fr[j]
		fields(b, r.m[kPartFR+j], fr.m[:], frKeys[:]...)
		if resp := fr.m[1]; isObject(b, resp) {
			eachMember(b, resp, func(k []byte, v span) bool {
				fr.n++
				fr.key, fr.last = k, v
				return true
			})
		}
	}
}

func (t *gtr) model() {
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
	for _, r := range t.contentParts {
		sig := either(r.m[:], kPartSig, kPartSig2)
		if fc := either(r.m[:], kPartCall, kPartCall2); fc.ok() {
			t.modelCall(msg, pick(&r.m, &r.call, kPartCall))
			if s := interior(b, sig); len(s) > 0 && (msg.opaque == nil || !msg.opqOnCall) {
				msg.opaque, msg.opqOnCall = s, true
			}
			continue
		}
		if s := interior(b, sig); len(s) > 0 && msg.opaque == nil {
			msg.opaque = s
		}
		if isTrue(b, r.m[kPartThought]) {
			continue
		}
		if tx := r.m[kPartText]; isString(b, tx) {
			msg.text = append(msg.text, interior(b, tx))
		}
	}
}

// modelCall adds a functionCall; fm holds its members (callKeys).
func (t *gtr) modelCall(msg *cmsg, fm *[3]span) {
	b := t.b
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
	t.pending.add(pendCall{id: cid, name: up, clientID: clientID, seq: t.seq})
}

// fillPending answers every open call with a placeholder tool message.
func (t *gtr) fillPending() {
	q := &t.pending
	t.msgs = slices.Grow(t.msgs, q.left) // one growth, not one per 25%
	for i := q.head; i < len(q.calls); i++ {
		if p := &q.calls[i]; !p.done {
			t.msgs = append(t.msgs, cmsg{role: "tool", toolID: p.id, text: [][]byte{noResult}, seq: p.seq})
		}
	}
	q.reset()
}

// pair finds the pending call a functionResponse answers (DESIGN 11.5.5):
// the first one, in order, by id; else the first by name without a client
// id (with an id given) or by name (without one); else the first one.
func (t *gtr) pair(id, name string) (pendCall, bool) {
	q := &t.pending
	idx := -1
	if id != "" {
		id = normCallID(id)
		idx = q.first(pendByID, id, func(p *pendCall) bool { return p.id == id })
		if idx < 0 {
			idx = q.first(pendByAuto, name, func(p *pendCall) bool { return p.name == name && !p.clientID })
		}
	} else {
		idx = q.first(pendByName, name, func(p *pendCall) bool { return p.name == name })
	}
	if idx < 0 && q.left > 0 {
		idx = q.head
	}
	if idx < 0 {
		return pendCall{}, false
	}
	return q.take(idx), true
}

// user handles a user-side content; reports whether it carried function responses.
func (t *gtr) user(ci int) bool {
	b := t.b
	t.lastModel = false
	var tools []cmsg
	var up []cpart
	hasFR := false
	for pi, r := range t.contentParts {
		if rep, ok := t.o.media[r.sp.start]; ok {
			for _, c := range rep {
				if c.img {
					t.vision = true
				}
			}
			up = append(up, rep...)
			continue
		}
		if fr := either(r.m[:], kPartFR, kPartFR2); fr.ok() {
			hasFR = true
			rec := pick(&r.m, &r.fr, kPartFR)
			name := strValue(b, rec.m[0])
			upName := ""
			if name != "" {
				upName = t.names.get(name)
			}
			content, raw := frContent(b, rec)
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
			// files the tool returned: rare, read the usual way
			forEachElem(b, rec.m[2], func(q span) bool {
				if rep, ok := t.o.media[q.start]; ok { // a rendered SVG
					for _, c := range rep {
						t.vision = t.vision || c.img
					}
					imgs = append(imgs, rep...)
					return true
				}
				var qm [kPartN]span
				fields(b, q, qm[:], partKeys[:]...)
				if p, ok := t.inline(&qm, nil, ci, pi); ok {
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
			if pc, ok := t.pair(strValue(b, rec.m[3]), upName); ok {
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
			continue // even after an error in its files, as forEachElem did
		}
		if tx := r.m[kPartText]; isString(b, tx) {
			if len(interior(b, tx)) > 0 {
				up = append(up, cpart{text: interior(b, tx)})
			}
			continue
		}
		if cp, ok := t.inline(&r.m, pick(&r.m, &r.inl, kPartInline), ci, pi); ok {
			up = append(up, cp)
		}
		if t.err != nil {
			break
		}
	}
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].seq < tools[j].seq })
	t.msgs = append(t.msgs, tools...)
	if len(up) > 0 {
		t.fillPending()
		t.msgs = append(t.msgs, cmsg{role: "user", parts: up})
	}
	return hasFR
}

// frContent: a single output/result/content string is used as is, else the
// whole response JSON. With raw set, text is that JSON as the client sent it,
// to be escaped when it is written (appendQuoted), not copied here; otherwise
// it is escaped already.
func frContent(b []byte, fr *frRec) (text []byte, raw bool) {
	resp := fr.m[1]
	if !resp.ok() {
		return []byte("{}"), false
	}
	if isObject(b, resp) {
		if key := string(fr.key); fr.n == 1 && (key == "output" || key == "result" || key == "content") && isString(b, fr.last) {
			return interior(b, fr.last), false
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

// inline converts inlineData / fileData parts; pm holds the part's members
// (partKeys), im the inlineData object's (inlineKeys), nil: read them here.
// ok=false for parts that carry nothing.
func (t *gtr) inline(pm *[kPartN]span, im *[5]span, ci, pi int) (cpart, bool) {
	b := t.b
	if id := either(pm[:], kPartInline, kPartInline2); id.ok() {
		if im == nil {
			im = new([5]span)
			fields(b, id, im[:], inlineKeys[:]...)
		}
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

// toolDecl is a function declaration as translated: its name as declared
// (t.names.get gives the upstream name), where its description is in tools
// (relative to the start of tools; not ok when it has none) and its
// parameters, schemas[at:end] of its toolDecls.
type toolDecl struct {
	name    string
	desc    span
	at, end int
}

// toolDecls is what the function declarations of a tools array translate
// to. It depends only on the bytes of tools and on gemini (whether the
// Gemini rules apply), so it can be kept for the next request with the
// same tools (toolCache); tools() applies toolConfig, the search tool and
// the upstream names per request.
type toolDecls struct {
	decls       []toolDecl
	schemas     []byte
	builtin     string   // the built-in tool a request without declarations is refused for
	searchTool  bool     // googleSearch or googleSearchRetrieval
	unconverged []string // functions whose schema cleaning did not converge (logged per request)
	units, out  int      // what the walk took of its schemaWork
}

const emptyParams = `{"type":"object","properties":{}}`

// readToolDecls walks the declarations of the tools at sp, cleaning and
// writing their parameters against w; nil when w ran out.
func readToolDecls(b []byte, sp span, gemini bool, w *schemaWork) *toolDecls {
	d := &toolDecls{}
	units, out := w.left, w.out
	seen := map[string]bool{}
	forEachElem(b, sp, func(tool span) bool {
		named := "" // this tool object's built-in tool: the map's order must not pick it
		for k, v := range normMembers(b, tool) {
			if k == "functiondeclarations" {
				forEachElem(b, v, func(ds span) bool {
					dm := normMembers(b, ds)
					name := strValue(b, dm["name"])
					if name == "" || seen[name] {
						return true
					}
					seen[name] = true
					ps, ok := dm["parametersjsonschema"]
					if !ok {
						ps = dm["parameters"]
					}
					at := len(d.schemas)
					written := false
					if isObject(b, ps) {
						if n, ok := parseONode(b, ps, 0); ok {
							if cleanSchemaIn(n, gemini, w) && !w.spent() {
								logEvent("schema cleaning did not converge", "function", name)
								d.unconverged = append(d.unconverged, name)
							}
							if n.get("type") == nil && n.get("anyOf") == nil && n.get("oneOf") == nil {
								n.set("type", strNode("object"))
								if n.get("properties") == nil {
									n.set("properties", objNode())
								}
							}
							if d.schemas = appendONode(d.schemas, n, w); w.spent() {
								return false
							}
							written = true
						}
					}
					if !written {
						d.schemas = append(d.schemas, emptyParams...)
					}
					desc := dm["description"]
					if desc.ok() {
						desc.start, desc.end = desc.start-sp.start, desc.end-sp.start
					}
					d.decls = append(d.decls, toolDecl{name: name, desc: desc, at: at, end: len(d.schemas)})
					return true
				})
				if w.spent() {
					return false
				}
			} else if bn, ok := builtinTools[k]; ok {
				if k == "googlesearch" || k == "googlesearchretrieval" {
					d.searchTool = true
				}
				if named == "" || bn < named {
					named = bn
				}
			}
		}
		if d.builtin == "" {
			d.builtin = named
		}
		return true
	})
	if w.spent() {
		return nil
	}
	d.units, d.out = units-w.left, out-w.out
	return d
}

func (t *gtr) tools(toolsSp, cfgSp span) (toolsJSON, choice []byte, gerr *gemError) {
	b := t.b
	td := t.toolDecls(toolsSp, strings.HasPrefix(t.o.upModel, "gemini"))
	if td == nil {
		return nil, nil, schemaWorkError(t.workOut)
	}
	builtin, searchTool := td.builtin, td.searchTool
	type decl struct {
		up     string
		desc   span
		schema []byte
	}
	decls := make([]decl, 0, len(td.decls)+1)
	// the output's size, for its buffer: a declaration takes its name,
	// description and parameters and 71 bytes of JSON around them
	size := 2
	for _, d := range td.decls {
		desc := d.desc
		if desc.ok() {
			desc.start, desc.end = desc.start+toolsSp.start, desc.end+toolsSp.start
		}
		decls = append(decls, decl{up: t.names.get(d.name), desc: desc, schema: td.schemas[d.at:d.end]})
		size += 80 + len(d.name) + d.end - d.at + spanLen(desc)
	}
	if searchTool && t.o.search {
		name := "web_search"
		for _, d := range decls {
			if d.up == name {
				name = "comet_web_search"
			}
		}
		t.searchName = name
		decls = append(decls, decl{up: name, schema: []byte(searchSchema)})
		size += 80 + len(name) + len(searchSchema) + len(searchFuncDescription)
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
	out := append(make([]byte, 0, size), '[')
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
		if n, ok := intValue(v, span{0, len(v)}); ok {
			t.maxOut = n
		}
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
				cleanSchemaIn(n, false, &t.work)
				if schema = n.bytesIn(&t.work); schema == nil {
					return nil, false, schemaWorkError(t.workOut)
				}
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

// fields is fieldsOf (jsonscan.go) giving the values only: the members keys
// of the object at obj with one scan, as absolute spans in out (len(out) ==
// len(keys) <= 16). It gives what one field(b, obj, key) call per key gives:
// the last occurrence of a key wins, a missing key is an empty span, and
// when obj is not an object or is malformed anywhere every key is empty,
// even the ones the scan had already found before it stopped.
func fields(b []byte, obj span, out []span, keys ...string) {
	var m [16]member
	fieldsOf(b, obj, m[:len(keys)], keys...)
	for i := range out {
		out[i] = m[i].value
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

// --- single descent (contents) ---

// descent reads values inside the contents array the way the skipping
// primitives do (skipValue, scanTop through fields, eachMember, nextElem
// through forEachElem) and gives the same results, while letting the caller
// enter the values it needs instead of skipping them and reading them again.
//
// The top-level scanTop has already skipped the contents array with
// skipValue, so inside it strings end and brackets balance within 256
// levels. There an object or array that parses ends where skipValue says it
// ends: skipValue counts brackets outside strings, and the descent meets the
// same strings and brackets, except in a bare token. skipValue reads a token
// such as t{ or 1" as a scalar where a value stands (as the descent does),
// but counts its '{' or '"' when it skips an enclosing container. Such a
// token sets odd, and the caller reads the element again with the skipping
// primitives. Without one, the descent never reads past the span skipValue
// gives, so the members and elements it finds are those that scanTop,
// eachMember and forEachElem find on that span. A container that does not
// parse is skipped with skipValue for its end.
type descent struct {
	b   []byte
	odd bool // met a bare token holding '{', '[' or '"'
}

// skip is skipValue, noting an odd token.
func (d *descent) skip(at int) (int, bool) {
	end, ok := skipValue(d.b, at)
	if ok && !d.odd {
		if c := d.b[at]; c != '"' && c != '{' && c != '[' {
			for _, c := range d.b[at:end] {
				if c == '{' || c == '[' || c == '"' {
					d.odd = true
					break
				}
			}
		}
	}
	return end, ok
}

// members reads the members of the object at b[i] ('{') as scanTop does,
// calling member with each key's raw interior and the start of its value;
// member returns the value's end and false where skipValue fails. The
// result is the object's end and whether it is well formed.
func (d *descent) members(i int, member func(key []byte, at int) (int, bool)) (int, bool) {
	b := d.b
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return i + 1, true
	}
	for i < len(b) {
		if b[i] != '"' {
			return i, false
		}
		ke, ok := skipString(b, i)
		if !ok {
			return i, false
		}
		key := b[i+1 : ke-1]
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return i, false
		}
		i = skipWS(b, i+1)
		if i >= len(b) {
			return i, false // skipValue fails there
		}
		ve, ok := member(key, i)
		if !ok {
			return i, false
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return i, false
		}
		if b[i] == '}' {
			return i + 1, true
		}
		if b[i] != ',' {
			return i, false
		}
		i = skipWS(b, i+1)
	}
	return i, false
}

// obj reads the object at b[i] ('{') like fields: out[k] is the value of
// the last occurrence of keys[k], all empty when the object is malformed.
// enter, when not nil, may read the value of key k itself and return its
// end and skipValue's ok (handled), or leave it to skip. The result is what
// skipValue gives for the object.
func (d *descent) obj(i int, keys []string, out []span, enter func(k, at int) (end int, ok, handled bool)) (int, bool) {
	clear(out)
	end, ok := d.members(i, func(key []byte, at int) (int, bool) {
		k := -1
		for j, want := range keys {
			if string(key) == want {
				k = j
				break
			}
		}
		var ve int
		var ok, handled bool
		if k >= 0 && enter != nil {
			ve, ok, handled = enter(k, at)
		}
		if !handled {
			ve, ok = d.skip(at)
		}
		if ok && k >= 0 {
			out[k] = span{at, ve}
		}
		return ve, ok
	})
	if ok {
		return end, true
	}
	clear(out)
	return skipValue(d.b, i)
}

// arr reads the array at b[i] ('[') as forEachElem does, with elem reading
// each element and returning its end (false where skipValue fails, which
// ends the walk). The result is what skipValue gives for the array.
func (d *descent) arr(i int, elem func(at int) (int, bool)) (int, bool) {
	b := d.b
	j := i + 1
	for {
		j = skipWS(b, j)
		if j < len(b) && b[j] == ',' {
			j = skipWS(b, j+1)
		}
		if j >= len(b) || b[j] == ']' {
			break
		}
		e, ok := elem(j)
		if !ok {
			return skipValue(b, i)
		}
		j = e
	}
	if j < len(b) {
		return j + 1, true
	}
	return skipValue(b, i)
}
