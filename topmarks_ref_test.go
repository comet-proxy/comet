package main

// scanRequest as it was before its top-level scan took over the marker pass
// (scanTopMarks, topmarks.go): scanTopEnds, then the marker pass through
// ri.markers. Kept word for word, apart from the name, as the reference for
// topmarks_test.go. It calls only code that change left alone (scanTopEnds,
// initiator, reqInfo.markers and so scanMarks).

// prevScanRequest makes one pass over the top-level object and fills ri. It never
// decodes large values: message arrays are only walked by element boundaries,
// once, by the top-level scan itself (ends holds what arrayEnds would return
// for messages and input).
func prevScanRequest(b []byte, ri *reqInfo, sessHeader string) error {
	var m [kCount]member
	var ends [kCount]arrEnds
	if !scanTopEnds(b, m[:], ends[:], 1<<kMessages|1<<kInput, topKeys[:]...) {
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
