package main

// The request pipeline before dispatch as it was before scanRequest ran
// ahead of the attachment gate (proxy.go, prepareGenerate): the gate's own
// marker pass (ri.markers, so scanMarks), conversion, then scanRequest.
// Kept word for word from the middle of handleGenerate at a731bce, apart
// from the name, the returns (nil where it returned, ri at the end) and one
// call: scanRequest is prevScanRequest (topmarks_ref_test.go), which
// topmarks_test.go holds equal to the scanRequest of a731bce on every field
// of reqInfo. So nothing of topmarks.go takes part in this reference: it
// scans with scanTopEnds and scanMarks only.

import (
	"net/http"
	"strings"
)

func prevPrepareGenerate(s *server, w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint, bb *bodyBuf, le *logEntry) *reqInfo {
	ri := &reqInfo{ep: ep, requestID: r.Header.Get("X-Request-Id"), acct: ca}
	if ep == epResponses && strings.HasSuffix(r.URL.Path, "/compact") {
		ri.compact = true
		le.ep = "responses_compact"
	}
	if ri.requestID == "" {
		ri.requestID = newUUID()
	}
	le.id = ri.requestID
	// One pass answers the three marker gates: attachments (here), images
	// (scanRequest, fitImages) and unsupported parts (below).
	if ep == epChat && s.cfg.StripParts {
		ri.want |= mkParts
	}
	if s.wantsAttachments(ep) {
		ri.want |= mkAttach
		if ri.markers(bb.b)&mkAttach != 0 {
			if nb := s.convertAttachments(bb.b, ep); nb != nil {
				bb.replace(nb) // sole holder of the body here; spans below are taken from the new bytes
				le.upIn = int64(len(nb))
				ri.want, ri.marked = ri.want&^mkAttach, false // new bytes: scanRequest scans them
			}
		}
	}
	if err := prevScanRequest(bb.b, ri, r.Header.Get("X-Session-Id")); err != nil {
		le.status = 400
		s.writeError(w, ep, 400, "invalid_request_error", err.Error())
		return nil
	}
	le.model, le.stream, le.maxOut = ri.model, ri.stream, ri.maxOut
	if ri.model == "" {
		le.status = 400
		s.writeError(w, ep, 400, "invalid_request_error", "missing model")
		return nil
	}
	ri.upModel = s.models.resolve(ri.model, ri.acct.cat.has())
	le.upModel, le.init = ri.upModel, ri.initiator

	if bit := ep.bit(); bit != 0 {
		if mask, known := ri.acct.cat.lookup(ri.upModel); known && mask != 0 && mask&bit == 0 {
			le.status = 400
			s.writeError(w, ep, 400, "invalid_request_error",
				"model \""+ri.upModel+"\" is only served via "+describeMask(mask)+" on Copilot")
			return nil
		}
	}
	if ep != epEmbeddings && !ri.compact {
		if eb := s.precheckContext(&ri.acct.cat, ep, ri.upModel, bb.b); eb != nil {
			le.status, le.err = 400, "context check: prompt over limit"
			writeJSON(w, 400, eb)
			return nil
		}
	}

	// body edits
	edits := ri.edits
	if ri.upModel != ri.model && ri.modelSpan.ok() {
		edits = append(edits, edit{span: ri.modelSpan, rep: quoteJSON(ri.upModel)})
	}
	if ep == epChat && ri.markers(bb.b)&mkParts != 0 { // asked for above when COMET_STRIP_PARTS is on
		var m [1]member
		if scanTop(bb.b, m[:], "messages") && m[0].found() {
			if rep := stripChatParts(bb.b, m[0].value); rep != nil {
				edits = append(edits, edit{span: m[0].value, rep: rep})
			}
		}
	}
	if ep == epResponses && ri.cacheKeyMissing && !ri.compact {
		if e, ok := cacheKeyEdit(bb.b, ri.sess); ok {
			edits = append(edits, e)
		}
	}
	// fitImages asks whether the body may hold an image. The marker pass has
	// the answer for the body as it was before the edits.
	img, fit := imageMark(ep), s.cfg.ImageShrink || s.cfg.ImageTrim
	mayImage := fit && ri.markers(bb.b)&img != 0
	if len(edits) > 0 {
		// Edits are written in place where they can be (inplace.go): one not
		// longer than what it replaces (the model rename of every Claude Code
		// request) is padded with spaces; one that grows the body (the
		// prompt_cache_key member) uses the headroom readBody left in front
		// of it. Where the spaces would be too many (stripChatParts dropping
		// a large part) the body is compacted in the same buffer instead;
		// only growth beyond the headroom is copied. The handler is the sole
		// holder of the body: no reader exists yet. Nothing below uses spans
		// of the old bytes: ri.modelSpan and ri.edits are done with, the
		// edits' rep are copies, and apply leaves the edits describing the
		// new body for marksInEdits.
		bb.apply(edits, true)
		ri.marked = false
		switch {
		case !fit:
		case mayImage:
			// bodyscan: gated: a request with an image marker and edits: an edit may have removed the marker
			mayImage = scanMarks(bb.b, img) != 0
		default: // no marker before: only the edits can have brought one
			// bodyscan: gated: a request with edits: reads only what they wrote (applyEdits or editInPlace above sorted them)
			mayImage = marksInEdits(bb.b, edits, img) != 0
		}
	}

	if es := s.fitImagesIf(r.Context(), ep, bb.b, mayImage); es != nil {
		// Still the sole holder, no reader yet; findImages' spans die with
		// fitImagesIf. A trimmed or shrunk image makes the body shorter:
		// compacted in place (no padding: the bytes are applyEdits'), copied
		// only when growth in front of the first cut exceeds the headroom.
		bb.apply(es, false)
		ri.marked = false
		le.upIn = int64(len(bb.b))
	}
	return ri
}
