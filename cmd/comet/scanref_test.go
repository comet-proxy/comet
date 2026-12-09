package main

// The request scan as it was before the conversation array was read once by
// the top-level scan (scanTopEnds) and before skipString took nearby quotes
// eight bytes at a time. Kept word for word, apart from the names, as the
// reference for scanends_test.go: the new code must give the same answer on
// every input. Nothing here calls the code it is the reference for.

import "bytes"

func refSkipString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	j := i + 1
	for {
		k := bytes.IndexByte(b[j:], '"')
		if k < 0 {
			return len(b), false
		}
		q := j + k
		// count preceding backslashes
		n := 0
		for p := q - 1; p > i && b[p] == '\\'; p-- {
			n++
		}
		if n%2 == 0 {
			return q + 1, true
		}
		j = q + 1
	}
}

func refSkipValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch c := b[i]; c {
	case '"':
		return refSkipString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				var ok bool
				if i, ok = refSkipString(b, i); !ok {
					return i, false
				}
				continue
			case '{', '[':
				depth++
				if depth > maxJSONDepth {
					return i, false
				}
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		// number, true, false, null
		j := i
		for j < len(b) {
			switch b[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				if j == i {
					return j, false
				}
				return j, true
			}
			j++
		}
		return j, j > i
	}
}

func refScanTop(b []byte, out []member, keys ...string) bool {
	for k := range out {
		out[k] = member{}
	}
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return false
	}
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return true
	}
	for i < len(b) {
		if b[i] != '"' {
			return false
		}
		ks := i
		ke, ok := refSkipString(b, i)
		if !ok {
			return false
		}
		key := b[ks+1 : ke-1]
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return false
		}
		i = skipWS(b, i+1)
		ve, ok := refSkipValue(b, i)
		if !ok {
			return false
		}
		for k, want := range keys {
			if k < len(out) && string(key) == want {
				out[k] = member{key: ks, value: span{i, ve}}
			}
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return false
		}
		if b[i] == '}' {
			return true
		}
		if b[i] != ',' {
			return false
		}
		i = skipWS(b, i+1)
	}
	return false
}

func refNextElem(b []byte, i int) (span, int, bool) {
	i = skipWS(b, i)
	if i < len(b) && b[i] == ',' {
		i = skipWS(b, i+1)
	}
	if i >= len(b) || b[i] == ']' {
		return span{}, i, false
	}
	e, ok := refSkipValue(b, i)
	if !ok {
		return span{}, i, false
	}
	return span{i, e}, e, true
}

func refArrayEnds(b []byte, sp span) (first, last span, n int) {
	if !sp.ok() || b[sp.start] != '[' {
		return
	}
	arr := b[:sp.end]
	i := sp.start + 1
	for {
		el, next, ok := refNextElem(arr, i)
		if !ok {
			return
		}
		if n == 0 {
			first = el
		}
		last = el
		n++
		i = next
	}
}

func refField(b []byte, sp span, key string) span {
	if !sp.ok() || b[sp.start] != '{' {
		return span{}
	}
	var m [1]member
	if !refScanTop(b[sp.start:sp.end], m[:], key) || !m[0].found() {
		return span{}
	}
	return span{sp.start + m[0].value.start, sp.start + m[0].value.end}
}

func refScanRequest(b []byte, ri *reqInfo, sessHeader string) error {
	var m [kCount]member
	if !refScanTop(b, m[:], topKeys[:]...) {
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
		var in [1]member
		if refScanTop(b, in[:], "input") && in[0].found() && b[in[0].value.start] == '"' {
			sp := in[0].value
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
	case m[kMetadata].found() && refField(b, m[kMetadata].value, "user_id").ok():
		sp := refField(b, m[kMetadata].value, "user_id")
		ri.sess = hashBytes(b[sp.start:sp.end])
	default:
		h := fnvAddStr(fnvOffset, ri.model)
		for _, k := range [2]int{kSystem, kInstructions} {
			if sp := m[k].value; sp.ok() {
				h = fnvAdd(h, b[sp.start:min(sp.end, sp.start+2048)])
			}
		}
		conv := m[kMessages].value
		if !conv.ok() {
			conv = m[kInput].value
		}
		if conv.ok() {
			if b[conv.start] == '[' {
				first, _, _ := refArrayEnds(b, conv)
				if first.ok() {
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

	ri.initiator = refInitiator(b, ri.ep, &m)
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

func refInitiator(b []byte, ep endpoint, m *[kCount]member) string {
	switch ep {
	case epChat:
		_, last, n := refArrayEnds(b, m[kMessages].value)
		if n == 0 {
			return "user"
		}
		if strEquals(b, refField(b, last, "role"), "user") {
			return "user"
		}
		return "agent"
	case epResponses:
		sp := m[kInput].value
		if !sp.ok() || b[sp.start] == '"' {
			return "user"
		}
		_, last, n := refArrayEnds(b, sp)
		if n == 0 {
			return "user"
		}
		if strEquals(b, refField(b, last, "role"), "user") {
			if t := refField(b, last, "type"); !t.ok() || strEquals(b, t, "message") {
				return "user"
			}
		}
		return "agent"
	case epMessages:
		_, last, n := refArrayEnds(b, m[kMessages].value)
		if n == 0 {
			return "user"
		}
		if !strEquals(b, refField(b, last, "role"), "user") {
			return "agent"
		}
		if c := refField(b, last, "content"); c.ok() && c.end > c.start && b[c.start] == '[' &&
			scanMarks(b[c.start:c.end], mkToolResult) != 0 {
			return "agent"
		}
		return "user"
	}
	return "user"
}
