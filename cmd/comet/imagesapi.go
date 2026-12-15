package main

// OpenAI's image endpoints, passed through to Copilot. Measured on Copilot
// (2026-12): the catalog lists gpt-image models with supported_endpoints
// ["/v1/images/generations","/v1/images/edits"]; POST {api}/v1/images/
// generations takes the OpenAI body and answers OpenAI's JSON (data[].b64_json,
// usage, plus copilot_usage); "stream":true gets a 400 whose JSON body comes
// as text/plain.
//
// The body is read like any other (COMET_MAX_BODY, the body budget) and sent
// unchanged: no marker pass, attachments, image fitting, context check or
// model map. comet reads only the model, to refuse one the catalog serves
// elsewhere: from the JSON top level, or from the "model" field of a
// multipart edit. The answer is relayed as is, multi-MB base64 and all.

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
	"time"
)

// handleImages serves POST /v1/images/generations and /v1/images/edits. The
// caller has admitted the request and holds a concurrency slot.
func (s *server) handleImages(w http.ResponseWriter, r *http.Request, ca *clientAcct) {
	start := time.Now()
	ri := &reqInfo{ep: epImages, requestID: r.Header.Get("X-Request-Id"), acct: ca, initiator: "user"}
	ri.imgEdit = strings.HasSuffix(r.URL.Path, "/edits")
	le := logEntry{ep: "images_generations"}
	if ri.imgEdit {
		le.ep = "images_edits"
	}
	if ri.requestID == "" {
		ri.requestID = newUUID()
	}
	le.id = ri.requestID
	defer func() {
		le.dur = time.Since(start)
		s.stats.observe(epImages, &le)
		s.logAccess(&le)
	}()

	bb, err := s.readRequest(r.Context(), w, r)
	if err != nil {
		le.status = s.writeReadError(w, epImages, err)
		return
	}
	held := true
	defer func() {
		if held {
			bb.release()
		}
	}()
	le.in = int64(len(bb.b))

	if ct, boundary := multipartType(r.Header.Get("Content-Type")); boundary != "" {
		ri.ctype = ct
		ri.model = multipartModel(bb.b, boundary)
	} else {
		var m [2]member
		if !scanTop(bb.b, m[:], "model", "stream") {
			le.status = 400
			s.writeError(w, epImages, 400, "invalid_request_error", "request body is not a JSON object or multipart/form-data")
			return
		}
		ri.model = strValue(bb.b, m[0].value)
		le.stream = isTrue(bb.b, m[1].value) // forwarded all the same: Copilot answers 400
	}
	// No model map: a multipart body could not be renamed in place, and the
	// map's names are chat models'.
	ri.upModel = ri.model
	le.model, le.upModel, le.init = ri.model, ri.upModel, ri.initiator

	if ri.model != "" {
		want := bitImageGen
		if ri.imgEdit {
			want = bitImageEdit
		}
		if mask, known := ca.cat.lookup(ri.model); known && mask != 0 && mask&want == 0 {
			le.status = 400
			s.writeError(w, epImages, 400, "invalid_request_error",
				"model \""+ri.model+"\" is only served via "+describeMask(mask)+" on Copilot")
			return
		}
	}
	held = false
	s.dispatch(w, r, ri, bb, &le, start) // takes over bb
}

// multipartType returns the Content-Type and its boundary when it is
// multipart/form-data; boundary is "" otherwise.
func multipartType(ct string) (string, string) {
	mt, params, err := mime.ParseMediaType(ct)
	if err != nil || mt != "multipart/form-data" {
		return "", ""
	}
	return ct, params["boundary"]
}

// Limits of multipartModel: past them it gives up and Copilot judges the body.
const (
	mpMaxParts  = 64      // an edit has up to 16 images and a dozen fields
	mpMaxHeader = 8 << 10 // a part's header block
	mpMaxModel  = 256     // the model field's value
	mpMaxPad    = 256     // transport padding after a delimiter
	// where the first delimiter must start: deliberately conservative, since
	// mime/multipart only fails on a single preamble line past its 4 KB buffer
	mpMaxPreamble = 4<<10 - 1
	mpMaxBoundary = 70 // RFC 2046; mime/multipart fails on very long ones
)

var (
	crlf     = []byte("\r\n")
	crlfCRLF = []byte("\r\n\r\n")
)

// multipartModel returns the "model" form field of a multipart body (RFC
// 7578), "" when there is none or the body is not one it can read within its
// limits. It walks the bytes in place: the body is in memory and goes
// upstream unchanged, so nothing but the model's value is copied, and a body
// of many tiny parts or a huge header costs a bounded amount. Delimiters are
// recognised as mime/multipart does; where it would fail, this gives up.
func multipartModel(body []byte, boundary string) string {
	if len(boundary) > mpMaxBoundary {
		return ""
	}
	delim := []byte("\r\n--" + boundary)
	i, closed := -1, false
	if bytes.HasPrefix(body, delim[2:]) { // no preamble
		switch n, c, k := mpDelimLine(body, len(delim)-2); k {
		case mpIsDelim:
			i, closed = n, c
		case mpBad:
			return ""
		}
	}
	// the preamble: mime/multipart reads it line by line (lines end at LF), so
	// the first delimiter is any line that starts "--boundary", after a bare
	// LF too. It fails on a preamble line past its 4 KB buffer; this gives up
	// sooner, when the first delimiter starts past mpMaxPreamble bytes.
	pre := body[:min(len(body), mpMaxPreamble+len(delim)-2)] // a match starts in the first mpMaxPreamble bytes
	for from := 0; i < 0; {
		// bodyscan: bounded: the preamble, resuming after each hit
		j := bytes.Index(pre[from:], delim[1:])
		if j < 0 {
			return ""
		}
		switch n, c, k := mpDelimLine(body, from+j+len(delim)-1); k {
		case mpIsDelim:
			i, closed = n, c
		case mpBad:
			return ""
		}
		from += j + 1
	}
	for range mpMaxParts {
		if closed {
			return "" // the close delimiter: no model
		}
		var hdr []byte
		c := i + 2                            // where the content starts: after the empty line
		if !bytes.HasPrefix(body[i:], crlf) { // a part with headers
			// bodyscan: bounded: one part's header block, at most mpMaxHeader bytes
			end := bytes.Index(body[i:min(len(body), i+mpMaxHeader)], crlfCRLF)
			if end < 0 {
				return ""
			}
			// a delimiter inside the header block: mime/multipart fails on it
			// bodyscan: bounded: the header block just found
			if bytes.Contains(body[i-2:i+end+2], delim) {
				return ""
			}
			hdr, c = body[i:i+end], i+end+4
		}
		// from c-2: the empty line's CRLF may start the next delimiter (empty content)
		start, n, cl, ok := mpDelim(body, delim, c-2)
		if !ok {
			return ""
		}
		model, hok := isModelPart(hdr)
		if !hok {
			return ""
		}
		if model {
			if start < c || start-c > mpMaxModel {
				return ""
			}
			return strings.TrimSpace(string(body[c:start]))
		}
		i, closed = n, cl
	}
	return ""
}

// what follows "--boundary"
const (
	mpBad     = -1 // ends content as a delimiter would, but is not a valid line: mime/multipart fails
	mpNot     = 0  // "--boundaryX": content, not a delimiter
	mpIsDelim = 1
)

// mpDelimLine looks at the bytes after "--boundary" at p, as mime/multipart
// does: "--" closes; space, tab, CR or LF make a delimiter, whose line must
// then be transport padding (space, tab) and CRLF; anything else is content.
// next is the index after the line (after "--" when closed).
func mpDelimLine(body []byte, p int) (next int, closed bool, kind int) {
	if p >= len(body) {
		return 0, false, mpBad
	}
	switch c := body[p]; {
	case c == '-' && p+1 < len(body) && body[p+1] == '-':
		return p + 2, true, mpIsDelim
	case c == ' ' || c == '\t' || c == '\r' || c == '\n':
		k := p
		for k < len(body) && k-p < mpMaxPad && (body[k] == ' ' || body[k] == '\t') {
			k++
		}
		if !bytes.HasPrefix(body[k:], crlf) {
			return 0, false, mpBad // LF-only lines, padding that is not, too much of it
		}
		return k + 2, false, mpIsDelim
	}
	return 0, false, mpNot
}

// mpDelim finds the next delimiter ("\r\n--boundary" and a valid line) at
// or after from: start is where its CRLF begins, next the index after its
// line. ok is false when there is none or mime/multipart would fail on it.
//
// bodyscan: hot: images/edits only: the delimiter search, resuming after each
// hit, so one pass over the body to the model field in all
func mpDelim(body, delim []byte, from int) (start, next int, closed, ok bool) {
	for {
		j := bytes.Index(body[from:], delim)
		if j < 0 {
			return 0, 0, false, false
		}
		start = from + j
		switch n, c, k := mpDelimLine(body, start+len(delim)); k {
		case mpIsDelim:
			return start, n, c, true
		case mpBad:
			return 0, 0, false, false
		}
		from = start + 1
	}
}

// isModelPart reports whether a part's header block (at most mpMaxHeader
// bytes) names the form field "model" without a file name.
// ok is false for a header line mime/multipart would refuse (or might: no
// continuation lines, no bare LF), where the whole body is given up.
func isModelPart(hdr []byte) (model, ok bool) {
	var disp []byte
	found := false
	for len(hdr) > 0 {
		line := hdr
		if k := bytes.IndexByte(hdr, '\r'); k >= 0 {
			line, hdr = hdr[:k], hdr[k+1:]
			if len(hdr) == 0 || hdr[0] != '\n' {
				return false, false
			}
			hdr = hdr[1:]
		} else {
			hdr = nil
		}
		if bytes.IndexByte(line, '\n') >= 0 {
			return false, false // a bare LF: textproto ends the line or the block there
		}
		name, val, ok := bytes.Cut(line, []byte(":"))
		if !ok || len(name) == 0 {
			return false, false
		}
		for _, c := range name {
			if c <= ' ' || c >= 0x7f || c == ':' || c == '\n' {
				return false, false
			}
		}
		if !found && bytes.EqualFold(name, []byte("Content-Disposition")) {
			disp, found = val, true
		}
	}
	// bodyscan: bounded: one header line, within mpMaxHeader bytes
	if !found || !bytes.Contains(disp, []byte("model")) {
		return false, true // parsed only when it may name the model
	}
	d, params, err := mime.ParseMediaType(string(bytes.TrimSpace(disp)))
	if err != nil || d != "form-data" {
		return false, true
	}
	_, file := params["filename"]
	return params["name"] == "model" && !file, true
}

// jsonErrorType labels an upstream error body that is JSON as
// application/json whatever Copilot called it (its image endpoint sends
// {"error":...} as text/plain), so OpenAI SDKs read the error. f.header is
// the upstream response's, owned by the caller.
func jsonErrorType(f *failure) {
	if strings.HasPrefix(f.header.Get("Content-Type"), "application/json") {
		return
	}
	// bodyscan: bounded: an upstream error body, at most 64 KiB
	if b := bytes.TrimSpace(f.body); len(b) > 0 && b[0] == '{' && json.Valid(b) {
		if f.header == nil {
			f.header = http.Header{}
		}
		f.header.Set("Content-Type", "application/json")
	}
}
