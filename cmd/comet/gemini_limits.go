package main

// Limits on what the Gemini translator builds per request (DESIGN.md 13.18).
//
// The translator materialises something per element: a message per content
// (unless it continues a model turn), per part what it becomes (a slice
// entry, a content part, a tool call and its bookkeeping, a tool message),
// per member of the objects it reads by name a map entry, per schema value
// a tree node. Those cost from tens to hundreds of bytes while the element
// can be two bytes of JSON ({} or 0,), so a small body could make it
// allocate hundreds of MiB. readGemini weighs and counts them on the raw
// bytes before anything is built and answers 400 past the limits.

const (
	// gemMaxConv: the weight of what translating contents and
	// systemInstruction builds, per request. A content weighs convContent
	// (a message), or convMerged when it continues a model turn (a model
	// content right after one: its parts join the same message). A part
	// weighs convPart, convModelPart in a model turn, and convHeavy with a
	// functionCall, functionResponse, inlineData or fileData member (either
	// spelling); the parts of a functionResponse weigh as parts, those of
	// systemInstruction as a user turn's. A unit stands for at most about
	// 45 bytes the translator holds (DESIGN.md 13.18 has the measurements):
	// a text part of a model turn is a slice entry, of a user turn a content
	// part; a message is a chat message; a call its record, its pending
	// entry, its names and a placeholder result. So a long streamed answer
	// kept chunk by chunk (one model content of one text part per chunk, as
	// the SDKs' chat helpers keep it) weighs 3 a chunk.
	gemMaxConv    = 1_000_000
	convContent   = 10
	convMerged    = 1
	convPart      = 6
	convModelPart = 2
	convHeavy     = 32
	// convCountFrom: a body up to this size is not weighed (nor counted):
	// it weighs at most 5 a byte (a content of 10 takes at least 2 bytes,
	// a part of 6 also, a heavy part at least 14), half the limit.
	convCountFrom = gemMaxConv / 10
	// gemMaxSchemaValues: what the translator builds from tools, toolConfig
	// and generationConfig per request: an entry per member of the objects
	// it reads by name (tool objects, declarations, the configs), an
	// element per list (declarations, allowedFunctionNames,
	// responseModalities), a node per schema value. Each starts at its own
	// byte, so spans shorter than this are not counted.
	gemMaxSchemaValues = 100000
	// gemSchemaWork: units of work cleaning and writing the schemas may
	// take per request (schemaWork). A tree within gemMaxSchemaValues takes
	// a few per node (a visit reads a node's members and their elements,
	// once a round, 2 or 3 rounds in practice, at most 8; each node is
	// written once); one that a rule turns into a graph, up to 2^depth.
	gemSchemaWork = 8 * gemMaxSchemaValues
	// gemSchemaOutBase: writing the schemas may take the size of tools and
	// generationConfig plus this many bytes per request. Cleaning a tree
	// writes about its size (large tool sets 0.7 to 1.1 times; DESIGN.md
	// 13.18), a graph each path: a multiple of the size would let a body of
	// schema write that multiple of the body limit, and a larger base would
	// let a small body write more.
	gemSchemaOutBase = 1 << 20
)

var (
	errConvTooLarge = badArg("request is too large to translate: its contents and systemInstruction weigh more than %d, "+
		"the limit per request (a content %d, or %d when it continues a model turn; a part %d, or %d in a model turn, "+
		"or %d with functionCall, functionResponse, inlineData or fileData; a part of a functionResponse weighs as a part, "+
		"systemInstruction as a content)", gemMaxConv, convContent, convMerged, convPart, convModelPart, convHeavy)
	errTooManyValues = badArg("tools, toolConfig and generationConfig are too large: at most %d tools, function declarations, "+
		"schema nodes and settings are allowed per request", gemMaxSchemaValues)
)

// schemaWorkFor is the budget for the schemas of g (gemSchemaWork,
// gemSchemaOutBase).
func schemaWorkFor(g *gemBody) schemaWork {
	size := spanLen(g.m[gkTools].value) + spanLen(g.pick(gkGen, gkGen2))
	return schemaWork{left: gemSchemaWork, out: size + gemSchemaOutBase}
}

// schemaWorkError is the answer when the schemas took all of a budget that
// allowed out bytes.
func schemaWorkError(out int) *gemError {
	return badArg("tool and response schemas are too large: cleaning them would take more than %d units of work "+
		"or write more than %d bytes (the size of tools and generationConfig plus %d), the limits for this request",
		gemSchemaWork, out, gemSchemaOutBase)
}

// the top-level members of a Gemini request the translator reads
const (
	gkContents = iota
	gkSys
	gkSys2
	gkTools
	gkToolCfg
	gkToolCfg2
	gkGen
	gkGen2
	gkCached
	gkCached2
	gkN
)

var gemTopKeys = [gkN]string{"contents", "systemInstruction", "system_instruction", "tools", "toolConfig", "tool_config",
	"generationConfig", "generation_config", "cachedContent", "cached_content"}

// gemBody is a Gemini request body as readGemini found it.
type gemBody struct {
	in []byte
	m  [gkN]member
	// the tools in toolCache: their key when keyed, and what valueCount
	// counted in them (-1: not counted)
	toolsKey [32]byte
	keyed    bool
	values   int
}

// pick is the value of key a, or of its other spelling b.
func (g *gemBody) pick(a, b int) span {
	if g.m[a].found() {
		return g.m[a].value
	}
	return g.m[b].value
}

// readGemini reads the top level of a Gemini request and checks it against
// the limits, before anything is translated (the proxy calls it before
// fetching media). The contents are weighed in the scan that finds the
// members (skipContents), the rest counted with the walkers the
// translator uses; a body or spans too small to reach a limit are not. The
// count of tools comes from toolCache when it has them.
func readGemini(in []byte) (gemBody, *gemError) { return readGeminiWith(in, true) }

// readGeminiWith is readGemini, with toolCache for the tools when cache
// (tests compare with and without it).
func readGeminiWith(in []byte, cache bool) (gemBody, *gemError) {
	g := gemBody{in: in, values: -1}
	var cc convCount
	weigh := len(in) > convCountFrom
	ok := false
	if weigh {
		cc, ok = scanGeminiTop(in, &g.m)
	} else {
		ok = scanTop(in, g.m[:], gemTopKeys[:]...)
	}
	if !ok {
		return g, badArg("request body is not a JSON object")
	}
	if g.pick(gkCached, gkCached2).ok() {
		return g, badArg("cachedContent is not supported: Copilot caches prompts implicitly")
	}
	if weigh {
		if cc.odd {
			cc = convCountWalk(in, g.m[gkContents].value, gemMaxConv)
		}
		if sys := g.pick(gkSys, gkSys2); sys.ok() {
			cc.weight += systemWeight(in, sys)
		}
		if cc.weight > gemMaxConv {
			return g, errConvTooLarge
		}
	}
	tools, toolCfg, gen := g.m[gkTools].value, g.pick(gkToolCfg, gkToolCfg2), g.pick(gkGen, gkGen2)
	if cache && toolCacheable(spanLen(tools)) {
		g.toolsKey, g.keyed = toolCacheKey(in[tools.start:tools.end]), true
	}
	if spanLen(tools)+spanLen(toolCfg)+spanLen(gen) > gemMaxSchemaValues {
		// tools, then the rest: schemaValues counts them in this order and
		// stops past the limit
		vc := valueCount{b: in, max: gemMaxSchemaValues}
		vc.n = g.toolValues(tools)
		g.values = vc.n
		if !vc.over() {
			vc.schemaValues(span{}, toolCfg, gen)
		}
		if vc.over() {
			return g, errTooManyValues
		}
	}
	return g, nil
}

func spanLen(sp span) int {
	if sp.ok() {
		return sp.end - sp.start
	}
	return 0
}

// scanGeminiTop is scanTop(b, out[:], gemTopKeys[:]...) that also weighs
// the contents (the value out[gkContents] gets) as it skips them: the same
// loop (scanTopEnds without ends), with skipContents, which gives skipValue's
// end and ok, for an array value of "contents".
func scanGeminiTop(b []byte, out *[gkN]member) (convCount, bool) {
	var cc convCount
	*out = [gkN]member{}
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return cc, false
	}
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return cc, true
	}
	for i < len(b) {
		if b[i] != '"' {
			return cc, false
		}
		ks := i
		ke, ok := skipString(b, i)
		if !ok {
			return cc, false
		}
		key := b[ks+1 : ke-1]
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return cc, false
		}
		i = skipWS(b, i+1)
		var ve int
		if string(key) == gemTopKeys[gkContents] {
			var c convCount
			if ve, ok, c = skipContents(b, i); ok {
				cc = c // of the last "contents", the one out keeps
			}
		} else {
			ve, ok = skipValue(b, i)
		}
		if !ok {
			return cc, false
		}
		for k, want := range gemTopKeys {
			if string(key) == want {
				out[k] = member{key: ks, value: span{i, ve}}
			}
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return cc, false
		}
		if b[i] == '}' {
			return cc, true
		}
		if b[i] != ',' {
			return cc, false
		}
		i = skipWS(b, i+1)
	}
	return cc, false
}

// convCount is the weight (gemMaxConv) of what translating a contents
// array builds, and whether it could be read off bracket counting (odd: it
// could not).
type convCount struct {
	weight int
	odd    bool
}

// container kinds skipContents follows, by depth
const (
	ckNone     uint8 = iota
	ckContents       // depth 1: the contents array
	ckContent        // depth 2: an element of it that is an object
	ckParts          // depth 3: the value of its "parts"
	ckPart           // depth 4: an element of that which is an object
	ckFR             // depth 5: the value of its "functionResponse" or "function_response"
	ckFRParts        // depth 6: the value of that one's "parts"
	ckFRPart         // depth 7: an element of that which is an object
)

// where skipContents is in the container at the current depth
const (
	csKey   uint8 = iota // object, after '{' or ',': a key comes
	csColon              // object, after a key: its colon comes
	csValue              // after the colon, or in an array after '[' or ','
	csAfter              // after a value
)

// byte classes for skipContents
const (
	bcOther uint8 = iota
	bcWS
	bcComma
	bcColon
	bcQuote
	bcOpen
	bcClose
)

var byteClass = func() (t [256]uint8) {
	for _, c := range " \t\n\r" {
		t[c] = bcWS
	}
	t[','], t[':'], t['"'] = bcComma, bcColon, bcQuote
	t['{'], t['['], t['}'], t[']'] = bcOpen, bcOpen, bcClose, bcClose
	return
}()

// convScan is what skipContents follows beyond bracket counting.
type convScan struct {
	c         convCount
	kind      [ckFRPart + 1]uint8
	key       uint8 // what the value of the key just read opens, if it is a container
	role      bool  // the value coming is a content's role
	prevModel bool  // the content before was a model turn
	// the content open at depth 2: its last role is the string "model"
	// (unescaped), its members are not strict JSON (bad: the translator
	// may read none of them), it has no member yet (first), and its parts
	// so far, by weight
	model, bad, first bool
	light, heavy      int
	partHeavy         [2]bool // the part open at depth 4, at depth 7
}

// value notes a value at depth d starting with ch (str: the string, when
// it is one), in state st.
func (s *convScan) value(d int, st, ch uint8, str []byte) {
	if d >= len(s.kind) {
		return
	}
	switch s.kind[d] {
	case ckContents:
		if ch != '{' { // read as a content without parts
			s.c.weight += convContent
			s.prevModel = false
		}
	case ckContent:
		if st != csValue {
			s.bad = true
		}
		if s.role {
			s.model, s.role = string(str) == `"model"`, false
		}
	case ckParts, ckFRParts:
		if ch != '{' {
			s.light++
		}
	}
}

// open notes a container of kind k opening.
func (s *convScan) open(k uint8) {
	switch k {
	case ckContent:
		s.model, s.bad, s.first, s.role, s.light, s.heavy = false, false, true, false, 0, 0
	case ckPart:
		s.partHeavy[0] = false
	case ckFRPart:
		s.partHeavy[1] = false
	}
}

// member notes key k of the object at depth d.
func (s *convScan) member(d int, k []byte) {
	s.key = ckNone
	if d >= len(s.kind) {
		return
	}
	s.key = keyKind(s.kind[d], k)
	switch s.kind[d] {
	case ckContent:
		s.first, s.role = false, string(k) == "role"
	case ckPart:
		s.partHeavy[0] = s.partHeavy[0] || heavyPartKey(k)
	case ckFRPart:
		s.partHeavy[1] = s.partHeavy[1] || heavyPartKey(k)
	}
}

// close notes the container at depth d closing with ch, in state st.
func (s *convScan) close(d int, st, ch uint8) {
	if d >= len(s.kind) {
		return
	}
	switch s.kind[d] {
	case ckContent:
		if ch != '}' || (st != csAfter && (st != csKey || !s.first)) {
			s.bad = true
		}
		model := s.model && !s.bad
		w, pw := convContent, convPart
		if model {
			pw = convModelPart
			if s.prevModel {
				w = convMerged
			}
		}
		s.c.weight += w + s.light*pw + s.heavy*convHeavy
		s.prevModel = model
	case ckPart:
		s.part(s.partHeavy[0])
	case ckFRPart:
		s.part(s.partHeavy[1])
	}
}

func (s *convScan) part(heavy bool) {
	if heavy {
		s.heavy++
	} else {
		s.light++
	}
}

// heavyPartKey: a member that makes a part weigh convHeavy.
func heavyPartKey(k []byte) bool {
	switch string(k) {
	case "functionCall", "function_call", "functionResponse", "function_response", "inlineData", "inline_data", "fileData", "file_data":
		return true
	}
	return false
}

// skipContents is skipValue(b, i) for the value of "contents", weighing on
// the way what the translator will build from it.
//
// It reads like skipValueDepth (bracket counting; strings by skipString),
// and gives the same end and ok on any input. On top it follows the tokens:
// which container is an object, where keys and colons are, where a value
// starts, and the bare tokens (scalars). The translator's walkers (the
// descent of readContent, forEachElem, fields) read every value the way
// bracket counting does, except a bare token holding '"', '{' or '[': there
// skipValue on the token stops at a delimiter while bracket counting starts
// a string or a container, and from there the two may part (DESIGN.md
// 13.5). A bare token is a run from a value position up to one of , } ]
// or whitespace, ':' included (only the colon right after a key is
// structural); when such a run meets '"', '{' or '[', odd is set, the rest
// is bracket counting only (skipContentsOdd) and the weight is not used
// (readGemini weighs with the translator's own walk instead; only malformed
// JSON has such a token). Without one, every walker sees the containers
// bracket counting sees, and each element it yields in a weighed array
// starts where a value starts here: a string, a container, or a bare token
// (a colon too, in an array). So the weight is at least that of what the
// translator reads: an array that a walker gives up on early is weighed
// whole, every parts member is weighed, not only the last, and a part is
// heavy with any heavy member, not only the last of its key. A content is
// a model turn only when its members are strict JSON and its last role is
// "model" as is: the translator reads the same members then; otherwise
// it weighs as another turn, more, and so does the content after it.
func skipContents(b []byte, i int) (int, bool, convCount) {
	if i >= len(b) || b[i] != '[' {
		end, ok := skipValue(b, i)
		return end, ok, convCount{}
	}
	var s convScan
	var obj [maxJSONDepth/64 + 1]uint64 // bit d: the container at depth d is an object
	s.kind[1] = ckContents              // in the contents array, after its '['
	depth := 1
	i++
	st := csValue
	for i < len(b) {
		ch := b[i]
		switch byteClass[ch] {
		case bcWS:
			i++
		case bcComma:
			if depth == 2 && st != csAfter && s.kind[2] == ckContent {
				s.bad = true
			}
			if obj[depth>>6]&(1<<uint(depth&63)) != 0 {
				st = csKey
			} else {
				st = csValue
			}
			i++
		case bcQuote:
			e, ok := skipString(b, i)
			if !ok {
				return e, false, s.c
			}
			if st == csKey && obj[depth>>6]&(1<<uint(depth&63)) != 0 {
				s.member(depth, b[i+1:e-1])
				st = csColon
			} else {
				s.value(depth, st, '"', b[i:e])
				s.key = ckNone
				st = csAfter
			}
			i = e
		case bcOpen:
			s.value(depth, st, ch, nil)
			nk := ckNone
			if depth < len(s.kind) {
				nk = childKind(s.kind[depth], s.key, ch)
			}
			s.key = ckNone
			if depth++; depth > maxJSONDepth {
				return i, false, s.c
			}
			if ch == '{' {
				obj[depth>>6] |= 1 << uint(depth&63)
				st = csKey
			} else {
				obj[depth>>6] &^= 1 << uint(depth&63)
				st = csValue
			}
			if depth < len(s.kind) {
				s.kind[depth] = nk
				s.open(nk)
			}
			i++
		case bcClose:
			s.close(depth, st, ch)
			if depth--; depth == 0 {
				return i + 1, true, s.c
			}
			st = csAfter
			i++
		case bcColon:
			if st == csColon && obj[depth>>6]&(1<<uint(depth&63)) != 0 {
				st = csValue
				i++
				continue
			}
			fallthrough // not after a key: it starts a bare token
		default:
			// a bare token: up to , } ] or whitespace, ':' included
			s.value(depth, st, ch, nil)
			s.key = ckNone
			st = csAfter
			for i++; i < len(b); i++ {
				k := byteClass[b[i]]
				if k == bcOther || k == bcColon {
					continue
				}
				if k == bcQuote || k == bcOpen {
					s.c.odd = true
					end, ok := skipContentsOdd(b, i, depth)
					return end, ok, s.c
				}
				break
			}
		}
	}
	return i, false, s.c
}

// skipContentsOdd is skipValueDepth's bracket counting from b[i], at depth.
func skipContentsOdd(b []byte, i, depth int) (int, bool) {
	for i < len(b) {
		switch b[i] {
		case '"':
			var ok bool
			if i, ok = skipString(b, i); !ok {
				return i, false
			}
			continue
		case '{', '[':
			if depth++; depth > maxJSONDepth {
				return i, false
			}
		case '}', ']':
			if depth--; depth == 0 {
				return i + 1, true
			}
		}
		i++
	}
	return i, false
}

// keyKind: what a container value of key k opens in a container of kind
// parent (the raw key, as the translator's walkers compare keys).
func keyKind(parent uint8, k []byte) uint8 {
	switch parent {
	case ckContent:
		if string(k) == "parts" {
			return ckParts
		}
	case ckPart:
		if string(k) == "functionResponse" || string(k) == "function_response" {
			return ckFR
		}
	case ckFR:
		if string(k) == "parts" {
			return ckFRParts
		}
	}
	return ckNone
}

// childKind: the kind of a container opening with ch in one of kind parent,
// as the value of a key of kind key (objects) or as an element (arrays).
func childKind(parent, key uint8, ch byte) uint8 {
	switch {
	case parent == ckContents && ch == '{':
		return ckContent
	case parent == ckParts && ch == '{':
		return ckPart
	case parent == ckFRParts && ch == '{':
		return ckFRPart
	case (parent == ckContent || parent == ckFR) && ch == '[' && (key == ckParts || key == ckFRParts):
		return key
	case parent == ckPart && ch == '{' && key == ckFR:
		return ckFR
	}
	return ckNone
}

// convCountWalk weighs what translating contents builds with the
// translator's own walk: per content the descent of readContent (every
// parts member, every part, the parts of its functionResponse objects) or,
// where the descent meets a bare token holding a quote or a bracket, the
// skipping primitives of readContentSkipping, whose parts are then the ones
// translated; its role as the translator reads it. Used where skipContents
// could not weigh (odd); it reads each content once or twice, as the
// translator does, and stops once the weight passes limit. A content the
// translator stops at (one it cannot read) weighs nothing.
func convCountWalk(b []byte, sp span, limit int) convCount {
	var c convCount
	if !isArray(b, sp) {
		return c
	}
	arr := b[:sp.end]
	var r partRec
	lastModel := false
	i := sp.start + 1
	for {
		i = skipWS(arr, i)
		if i < len(arr) && arr[i] == ',' {
			i = skipWS(arr, i+1)
		}
		if i >= len(arr) || arr[i] == ']' {
			break
		}
		var w partWeights
		var cm [2]span
		past := false // the weight passed limit within this content
		more := func() bool {
			past = past || c.weight+w.light+w.heavy*convHeavy > limit
			return !past
		}
		d := descent{b: arr}
		end, ok := i, false
		if arr[i] != '{' {
			end, ok = d.skip(i)
		} else {
			end, ok = d.obj(i, contentKeys[:], cm[:], func(k, v int) (int, bool, bool) {
				if k != 1 || arr[v] != '[' {
					return 0, false, false
				}
				end, ok := d.arr(v, func(at int) (int, bool) {
					r = partRec{}
					end, ok := d.part(at, &r)
					w.add(arr, &r)
					return end, ok && more()
				})
				return end, ok, true
			})
		}
		if d.odd {
			w, cm, past = partWeights{}, [2]span{}, false
			if end, ok = skipValue(arr, i); ok {
				fields(b, span{i, end}, cm[:], contentKeys[:]...)
				forEachElem(b, cm[1], func(p span) bool {
					r = partRec{sp: p}
					readPartSkipping(b, &r)
					w.add(b, &r)
					return more()
				})
			}
		}
		if past {
			c.weight += w.light + w.heavy*convHeavy // more than limit
			break
		}
		if !ok {
			break
		}
		model := strValue(arr, cm[0]) == "model"
		cw, pw := convContent, convPart
		if model {
			pw = convModelPart
			if lastModel {
				cw = convMerged
			}
		}
		c.weight += cw + w.light*pw + w.heavy*convHeavy
		lastModel = model
		if c.weight > limit {
			break
		}
		i = end
	}
	return c
}

// partWeights: parts by weight, light (convPart or convModelPart) and
// heavy (convHeavy).
type partWeights struct{ light, heavy int }

// add weighs the part r and the parts of both its functionResponse
// records (user reads the one pick gives; their parts as fields reads
// them).
func (w *partWeights) add(b []byte, r *partRec) {
	w.one(&r.m)
	for j := range r.fr {
		forEachElem(b, r.fr[j].m[2], func(q span) bool {
			var qm [kPartN]span
			fields(b, q, qm[:], partKeys[:]...)
			w.one(&qm)
			return true
		})
	}
}

func (w *partWeights) one(m *[kPartN]span) {
	for _, k := range [...]int{kPartFR, kPartFR2, kPartInline, kPartInline2, kPartFile, kPartFile2, kPartCall, kPartCall2} {
		if m[k].ok() {
			w.heavy++
			return
		}
	}
	w.light++
}

// systemWeight weighs the system message and the parts system reads (each
// a text and, after the first, a separator).
func systemWeight(b []byte, sp span) int {
	w := convContent
	if isObject(b, sp) {
		forEachElem(b, field(b, sp, "parts"), func(span) bool {
			w += convPart
			return true
		})
	}
	return w
}

// normIs reports whether key k, normalised as normKey does, is want
// (lower case, no underscores), without building the string.
func normIs(k []byte, want string) bool {
	j := 0
	for _, c := range k {
		if c == '_' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if j >= len(want) || want[j] != c {
			return false
		}
		j++
	}
	return j == len(want)
}

// valueCount counts what tools, toolConfig and generationConfig make the
// translator build, walking them as it does (tools, genConfig): every
// member of the objects it reads into maps (normMembers), every element of
// the lists it reads, every node of the schemas it parses (parseONode, down
// to maxSchemaDepth, where it stops). Values it would not build are counted
// too: both spellings of a key, the parameters of a declaration it drops,
// a responseSchema without a JSON responseMimeType. The walk stops once n
// passes max.
type valueCount struct {
	b      []byte
	n, max int
}

func (c *valueCount) over() bool { return c.n > c.max }

// members counts the members of the object at sp, calling fn on each.
func (c *valueCount) members(sp span, fn func(k []byte, v span)) {
	eachMember(c.b, sp, func(k []byte, v span) bool {
		if c.n++; fn != nil && !c.over() {
			fn(k, v)
		}
		return !c.over()
	})
}

// elems counts the elements of the array at sp, calling fn on each.
func (c *valueCount) elems(sp span, fn func(el span)) {
	forEachElem(c.b, sp, func(el span) bool {
		if c.n++; fn != nil && !c.over() {
			fn(el)
		}
		return !c.over()
	})
}

// nodes counts the nodes parseONode(b, sp, depth) builds, or more.
func (c *valueCount) nodes(sp span, depth int) {
	if !sp.ok() || depth > maxSchemaDepth || c.over() {
		return
	}
	c.n++
	switch c.b[sp.start] {
	case '{':
		eachMember(c.b, sp, func(_ []byte, v span) bool {
			c.nodes(v, depth+1)
			return !c.over()
		})
	case '[':
		forEachElem(c.b, sp, func(el span) bool {
			c.nodes(el, depth+1)
			return !c.over()
		})
	}
}

func (c *valueCount) schemaValues(tools, toolCfg, gen span) {
	c.elems(tools, func(tool span) {
		c.members(tool, func(k []byte, v span) {
			if normIs(k, "functiondeclarations") {
				c.elems(v, func(d span) {
					c.members(d, func(k []byte, v span) {
						if normIs(k, "parameters") || normIs(k, "parametersjsonschema") {
							c.nodes(v, 0)
						}
					})
				})
			}
		})
	})
	c.members(toolCfg, func(k []byte, v span) {
		if normIs(k, "functioncallingconfig") {
			c.members(v, func(k []byte, v span) {
				if normIs(k, "allowedfunctionnames") {
					c.elems(v, nil)
				}
			})
		}
	})
	c.members(gen, func(k []byte, v span) {
		switch {
		case normIs(k, "responseschema"):
			c.nodes(v, 0)
		case normIs(k, "thinkingconfig"):
			c.members(v, nil)
		case normIs(k, "responsemodalities"):
			c.elems(v, nil)
		}
	})
}
