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
)

var (
	crlf     = []byte("\r\n")
	crlfCRLF = []byte("\r\n\r\n")
)

// multipartModel returns the "model" form field of a multipart body (RFC
// 7578), "" when there is none or the body is not one it can read within its
// limits. It walks the bytes in place: the body is in memory and goes
// upstream unchanged, so nothing but the model's value is copied, and a body
// of many tiny parts or a huge header costs a bounded amount.
//
// bodyscan: hot: images/edits only: one pass over the body to the model
// field, each delimiter search resuming where the previous part ended
func multipartModel(body []byte, boundary string) string {
	delim := []byte("\r\n--" + boundary)
	var i int
	if bytes.HasPrefix(body, delim[2:]) {
		i = len(delim) - 2
	} else { // a preamble before the first delimiter
		j := bytes.Index(body, delim)
		if j < 0 {
			return ""
		}
		i = j + len(delim)
	}
	for range mpMaxParts {
		if bytes.HasPrefix(body[i:], []byte("--")) {
			return "" // the close delimiter: no model
		}
		// bodyscan: bounded: transport padding, at most mpMaxPad bytes
		eol := bytes.Index(body[i:min(len(body), i+mpMaxPad)], crlf)
		if eol < 0 {
			return ""
		}
		i += eol + 2
		var hdr []byte
		if !bytes.HasPrefix(body[i:], crlf) { // a part with headers
			// bodyscan: bounded: one part's header block, at most mpMaxHeader bytes
			end := bytes.Index(body[i:min(len(body), i+mpMaxHeader)], crlfCRLF)
			if end < 0 {
				return ""
			}
			hdr, i = body[i:i+end], i+end+2
		}
		i += 2 // the empty line
		next := bytes.Index(body[i:], delim)
		if next < 0 {
			return ""
		}
		if isModelPart(hdr) {
			if next > mpMaxModel {
				return ""
			}
			return strings.TrimSpace(string(body[i : i+next]))
		}
		i += next + len(delim)
	}
	return ""
}

// isModelPart reports whether a part's header block (at most mpMaxHeader
// bytes) names the form field "model" without a file name.
func isModelPart(hdr []byte) bool {
	for len(hdr) > 0 {
		line := hdr
		if k := bytes.IndexByte(hdr, '\n'); k >= 0 {
			line, hdr = hdr[:k], hdr[k+1:]
		} else {
			hdr = nil
		}
		name, val, ok := bytes.Cut(line, []byte(":"))
		if !ok || !bytes.EqualFold(bytes.TrimSpace(name), []byte("Content-Disposition")) {
			continue
		}
		// bodyscan: bounded: one header line, within mpMaxHeader bytes
		if !bytes.Contains(val, []byte("model")) {
			return false // parsed only when it may name the model
		}
		d, params, err := mime.ParseMediaType(string(bytes.TrimSpace(val)))
		if err != nil || d != "form-data" {
			return false
		}
		_, file := params["filename"]
		return params["name"] == "model" && !file
	}
	return false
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
