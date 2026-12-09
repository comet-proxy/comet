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
	"errors"
	"io"
	"mime"
	"mime/multipart"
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
		switch {
		case errors.Is(err, errTooLarge):
			le.status = 413
			s.writeError(w, epImages, 413, "invalid_request_error", "request body too large")
		case errors.Is(err, errBudget):
			le.status = 503
			w.Header().Set("Retry-After", "5")
			s.writeError(w, epImages, 503, "overloaded_error", "server busy, retry later")
		default:
			le.status = 400
			s.writeError(w, epImages, 400, "invalid_request_error", "cannot read request body")
		}
		return
	}
	le.in = int64(len(bb.b))

	if ct, boundary := multipartType(r.Header.Get("Content-Type")); boundary != "" {
		ri.ctype = ct
		ri.model = multipartModel(bb.b, boundary)
	} else {
		var m [1]member
		if !scanTop(bb.b, m[:], "model") {
			bb.release()
			le.status = 400
			s.writeError(w, epImages, 400, "invalid_request_error", "request body is not a JSON object or multipart/form-data")
			return
		}
		ri.model = strValue(bb.b, m[0].value)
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
			bb.release()
			le.status = 400
			s.writeError(w, epImages, 400, "invalid_request_error",
				"model \""+ri.model+"\" is only served via "+describeMask(mask)+" on Copilot")
			return
		}
	}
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

// multipartModel returns the "model" form field of a multipart body, "" when
// there is none or the body does not parse (Copilot then judges it). File
// parts are skipped through, not copied: the body is already in memory and
// goes upstream unchanged.
func multipartModel(body []byte, boundary string) string {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			return ""
		}
		if p.FormName() == "model" && p.FileName() == "" {
			b, err := io.ReadAll(io.LimitReader(p, 257))
			if err != nil || len(b) > 256 {
				return ""
			}
			return strings.TrimSpace(string(b))
		}
	}
}

// jsonErrorType labels an upstream error body that is JSON as
// application/json whatever Copilot called it (its image endpoint sends
// {"error":...} as text/plain), so OpenAI SDKs read the error.
func jsonErrorType(f *failure) {
	if strings.HasPrefix(f.header.Get("Content-Type"), "application/json") {
		return
	}
	// bodyscan: bounded: an upstream error body, at most 64 KiB
	if b := bytes.TrimSpace(f.body); len(b) > 0 && b[0] == '{' && json.Valid(b) {
		h := f.header.Clone()
		if h == nil {
			h = http.Header{}
		}
		h.Set("Content-Type", "application/json")
		f.header = h
	}
}
