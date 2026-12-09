package main

// Limits on what the Gemini translator builds per request (DESIGN.md 13.18).
//
// The translator materialises something per element: a message per content,
// per part a record and what it becomes (a content part, a tool call, a tool
// message), per member of the objects it reads by name a map entry, per
// schema value a tree node. Those cost from tens to hundreds of bytes while
// the element can be two bytes of JSON ({} or 0,), so a small body could
// make it allocate hundreds of MiB. readGemini counts them on the raw bytes
// before anything is built and answers 400 past the limits.

const (
	// gemMaxParts: contents elements and parts (of contents, of
	// systemInstruction and of functionResponse objects) per request.
	gemMaxParts = 50000
	// gemMaxSchemaValues: what the translator builds from tools, toolConfig
	// and generationConfig per request: an entry per member of the objects
	// it reads by name (tool objects, declarations, the configs), an
	// element per list (declarations, allowedFunctionNames,
	// responseModalities), a node per schema value.
	gemMaxSchemaValues = 100000
	// gemSchemaWork: units of work schema cleaning may take per request
	// (schemaWork: a node visited or written, a property placed). A tree
	// within gemMaxSchemaValues takes one to two per node (its objects are
	// visited once a round, 2 or 3 rounds in practice, at most 8, and each
	// node is written once); one that a rule turns into a graph, up to
	// 2^depth.
	gemSchemaWork = 8 * gemMaxSchemaValues
)

var (
	errTooManyParts = badArg("request has too many contents and parts: at most %d are allowed per request "+
		"(contents, their parts, functionResponse parts and systemInstruction parts together)", gemMaxParts)
	errTooManyValues = badArg("tools, toolConfig and generationConfig are too large: at most %d tools, function declarations, "+
		"schema nodes and settings are allowed per request", gemMaxSchemaValues)
	errSchemaWork = badArg("tool and response schemas are too large: cleaning them would visit or write more than %d schema nodes, "+
		"the limit per request", gemSchemaWork)
)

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
// fetching media). The contents are counted in the scan that finds the
// members (skipContents), the rest with the walkers the translator uses.
func readGemini(in []byte) (gemBody, *gemError) {
	g := gemBody{in: in}
	cc, ok := scanGeminiTop(in, &g.m)
	if !ok {
		return g, badArg("request body is not a JSON object")
	}
	if g.pick(gkCached, gkCached2).ok() {
		return g, badArg("cachedContent is not supported: Copilot caches prompts implicitly")
	}
	if cc.odd {
		cc = convCountWalk(in, g.m[gkContents].value, gemMaxParts)
	}
	parts := cc.contents + cc.parts
	if sys := g.pick(gkSys, gkSys2); sys.ok() {
		parts += systemParts(in, sys)
	}
	if parts > gemMaxParts {
		return g, errTooManyParts
	}
	vc := valueCount{b: in, max: gemMaxSchemaValues}
	vc.schemaValues(g.m[gkTools].value, g.pick(gkToolCfg, gkToolCfg2), g.pick(gkGen, gkGen2))
	if vc.over() {
		return g, errTooManyValues
	}
	return g, nil
}

// scanGeminiTop is scanTop(b, out[:], gemTopKeys[:]...) that also counts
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

// convCount is what translating a contents array builds: elements, parts
// (those of every parts member of a content, and of every parts member of a
// functionResponse in one), and whether the count could be read off
// bracket counting (odd: it could not).
type convCount struct {
	contents, parts int
	odd             bool
}

// add counts a value that starts in a container of kind k.
func (c *convCount) add(k uint8) {
	switch k {
	case ckContents:
		c.contents++
	case ckParts, ckFRParts:
		c.parts++
	}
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

// skipContents is skipValue(b, i) for the value of "contents", counting on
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
// is bracket counting only (skipContentsOdd) and the counts are not used
// (readGemini counts with the translator's own walk instead; only malformed
// JSON has such a token). Without one, every walker sees the containers
// bracket counting sees, and each element it yields in a counted array
// starts where a value starts here: a string, a container, or a bare token
// (a colon too, in an array). So the counts are at least what the
// translator reads: an array that a walker gives up on early is counted
// whole, and every parts member is counted, not only the last.
func skipContents(b []byte, i int) (int, bool, convCount) {
	var c convCount
	if i >= len(b) || b[i] != '[' {
		end, ok := skipValue(b, i)
		return end, ok, c
	}
	var obj [maxJSONDepth/64 + 1]uint64 // bit d: the container at depth d is an object
	var kind [ckFRParts + 1]uint8
	kind[1] = ckContents // in the contents array, after its '['
	depth := 1
	i++
	st := csValue
	key := ckNone // what the value of the key just read opens, if it is a container
	for i < len(b) {
		ch := b[i]
		switch byteClass[ch] {
		case bcWS:
			i++
		case bcComma:
			if obj[depth>>6]&(1<<uint(depth&63)) != 0 {
				st = csKey
			} else {
				st = csValue
			}
			i++
		case bcQuote:
			s := i
			e, ok := skipString(b, i)
			if !ok {
				return e, false, c
			}
			if st == csKey && obj[depth>>6]&(1<<uint(depth&63)) != 0 {
				key = ckNone
				if depth < len(kind) {
					key = keyKind(kind[depth], b[s+1:e-1])
				}
				st = csColon
			} else {
				if depth < len(kind) {
					c.add(kind[depth])
				}
				st = csAfter
			}
			i = e
		case bcOpen:
			if depth < len(kind) {
				c.add(kind[depth])
			}
			nk := ckNone
			if depth < len(kind) {
				nk = childKind(kind[depth], key, ch)
			}
			key = ckNone
			if depth++; depth > maxJSONDepth {
				return i, false, c
			}
			if ch == '{' {
				obj[depth>>6] |= 1 << uint(depth&63)
				st = csKey
			} else {
				obj[depth>>6] &^= 1 << uint(depth&63)
				st = csValue
			}
			if depth < len(kind) {
				kind[depth] = nk
			}
			i++
		case bcClose:
			if depth--; depth == 0 {
				return i + 1, true, c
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
			if depth < len(kind) {
				c.add(kind[depth])
			}
			st = csAfter
			for i++; i < len(b); i++ {
				k := byteClass[b[i]]
				if k == bcOther || k == bcColon {
					continue
				}
				if k == bcQuote || k == bcOpen {
					c.odd = true
					end, ok := skipContentsOdd(b, i, depth)
					return end, ok, c
				}
				break
			}
		}
	}
	return i, false, c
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
	case (parent == ckContent || parent == ckFR) && ch == '[' && (key == ckParts || key == ckFRParts):
		return key
	case parent == ckPart && ch == '{' && key == ckFR:
		return ckFR
	}
	return ckNone
}

// convCountWalk counts what translating contents builds with the
// translator's own walk: per content the descent of readContent (every
// parts member, every part, the parts of its functionResponse objects) or,
// where the descent meets a bare token holding a quote or a bracket, the
// skipping primitives of readContentSkipping, whose parts are then the ones
// translated. Used where skipContents could not count (odd); it reads each
// content once or twice, as the translator does, and stops once the count
// passes limit.
func convCountWalk(b []byte, sp span, limit int) convCount {
	var c convCount
	if !isArray(b, sp) {
		return c
	}
	over := func(n int) bool { return c.contents+c.parts+n > limit }
	arr := b[:sp.end]
	var r partRec
	i := sp.start + 1
	for {
		i = skipWS(arr, i)
		if i < len(arr) && arr[i] == ',' {
			i = skipWS(arr, i+1)
		}
		if i >= len(arr) || arr[i] == ']' {
			break
		}
		c.contents++
		n := 0 // parts of this content
		d := descent{b: arr}
		end, ok := i, false
		if arr[i] != '{' {
			end, ok = d.skip(i)
		} else {
			var cm [2]span
			end, ok = d.obj(i, contentKeys[:], cm[:], func(k, v int) (int, bool, bool) {
				if k != 1 || arr[v] != '[' {
					return 0, false, false
				}
				end, ok := d.arr(v, func(at int) (int, bool) {
					r = partRec{}
					end, ok := d.part(at, &r)
					n += 1 + frParts(arr, &r)
					return end, ok && !over(n)
				})
				return end, ok, true
			})
		}
		if d.odd {
			n = 0
			if end, ok = skipValue(arr, i); ok {
				var cm [2]span
				fields(b, span{i, end}, cm[:], contentKeys[:]...)
				forEachElem(b, cm[1], func(p span) bool {
					r = partRec{sp: p}
					readPartSkipping(b, &r)
					n += 1 + frParts(b, &r)
					return !over(n)
				})
			}
		}
		c.parts += n
		if !ok || over(0) {
			break
		}
		i = end
	}
	return c
}

// frParts counts the elements of the parts of both functionResponse
// records of r (user reads the one pick gives).
func frParts(b []byte, r *partRec) int {
	n := 0
	for j := range r.fr {
		forEachElem(b, r.fr[j].m[2], func(span) bool {
			n++
			return true
		})
	}
	return n
}

// systemParts counts the system message and the parts system reads.
func systemParts(b []byte, sp span) int {
	if !isObject(b, sp) {
		return 1
	}
	n := 1
	forEachElem(b, field(b, sp, "parts"), func(span) bool {
		n++
		return true
	})
	return n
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
