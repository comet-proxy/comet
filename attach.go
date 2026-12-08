package main

// Attachments to text, shared by every entry protocol.
//
// Copilot takes only text and images in chat content. A file attachment
// that can be read as text (today: Word .docx) is converted here once, no
// matter how it arrived:
//
//	Gemini      inlineData / downloaded fileData   (gemini_req.go, media.go)
//	chat        {"type":"file","file":{"file_data":"data:<mime>;base64,..."}}
//	messages    {"type":"document","source":{"type":"base64","media_type":...}}
//
// Two layers: textConverters know file formats and nothing about protocols;
// the per-protocol finders below only locate attachment blocks. A converted
// block is replaced by the protocol's text block, which is
// {"type":"text","text":...} for both chat and messages.

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

// textConverter turns one file format into plain text.
type textConverter struct {
	label   string                                 // "Word document"
	accepts func(mime string) bool                 // cheap check before decoding
	match   func(mime string, raw []byte) bool     // confirm on the bytes
	text    func(raw []byte) (string, bool, error) // text, truncated, error
	ok      *atomic.Uint64
	failed  *atomic.Uint64
}

func (s *server) converters() []textConverter {
	var cs []textConverter
	if s.cfg.DocxText {
		cs = append(cs, textConverter{
			label: "Word document",
			accepts: func(mime string) bool {
				return mime == docxMime || mime == "" || mime == "application/octet-stream" || mime == "application/zip"
			},
			match:  isDocx,
			text:   docxText,
			ok:     &s.stats.docxConverted,
			failed: &s.stats.docxFailed,
		})
	}
	return cs
}

// acceptsAttachment reports whether some converter may handle mime (no decoding).
func (s *server) acceptsAttachment(mime string) bool {
	for _, c := range s.converters() {
		if c.accepts(mime) {
			return true
		}
	}
	return false
}

// attachmentText converts raw file bytes. It returns the text as an escaped
// JSON string interior, ok=false when no converter applies. A file that
// matches but cannot be read yields a short note instead of failing the request.
func (s *server) attachmentText(mime, name string, raw []byte) ([]byte, bool) {
	for _, c := range s.converters() {
		if !c.accepts(mime) || !c.match(mime, raw) {
			continue
		}
		head := "[" + c.label
		if name != "" {
			head += " " + name
		}
		text, cut, err := c.text(raw)
		if err != nil || text == "" {
			c.failed.Add(1)
			// size and file signature only (no content): D0CF11E0 = OLE (legacy
			// .doc or an encrypted .docx), 504B0304 = zip. Converter errors carry
			// fixed text; the cap guards against one that does not.
			reason := "empty"
			if err != nil {
				reason = capReason(err.Error())
			}
			logEvent(c.label+" conversion failed", "bytes", strconv.Itoa(len(raw)),
				"head", fmt.Sprintf("%X", raw[:min(len(raw), 8)]), "err", reason)
			msg := head + " could not be read"
			if err != nil {
				msg += ": " + reason
			}
			return appendQuoted(nil, []byte(msg+"]")), true
		}
		c.ok.Add(1)
		if cut {
			text += "\n[truncated at 1 MiB]"
		}
		return appendQuoted(nil, []byte(head+", converted to plain text; images and formatting are not included]\n"+text)), true
	}
	return nil, false
}

// capReason bounds an error text that reaches the log or the model's note.
func capReason(s string) string {
	if len(s) > 120 {
		s = strings.ToValidUTF8(s[:120], "") + "…"
	}
	return s
}

// --- protocol adapters ---

// attachment is one file block found in a request body.
type attachment struct {
	block span   // the whole block, replaced on success
	mime  string // declared type, lower case
	name  string
	data  span // base64 payload (a JSON string, or a data URL string)
	url   bool // data holds "data:<mime>;base64,<payload>"
}

// attachmentMarkers gate the scan: a request without any of them is skipped
// without parsing.
var attachmentMarkers = [][]byte{[]byte("wordprocessingml"), []byte(`.docx"`), []byte("application/octet-stream"), []byte("application/zip")}

// bodyscan: hot: one pass per marker (4) over a chat or messages body while a converter is on (COMET_DOCX_TEXT)
func mayHaveAttachments(b []byte) bool {
	for _, m := range attachmentMarkers {
		if bytes.Contains(b, m) {
			return true
		}
	}
	return false
}

// findAttachments lists the file blocks of a chat or messages request.
func findAttachments(b []byte, ep endpoint) []attachment {
	var m [1]member
	if !scanTop(b, m[:], "messages") || !isArray(b, m[0].value) {
		return nil
	}
	var out []attachment
	forEachElem(b, m[0].value, func(msg span) bool {
		forEachElem(b, field(b, msg, "content"), func(blk span) bool {
			typ := strValue(b, field(b, blk, "type"))
			switch {
			case ep == epChat && typ == "file":
				f := field(b, blk, "file")
				if d := field(b, f, "file_data"); isString(b, d) {
					out = append(out, attachment{block: blk, name: strValue(b, field(b, f, "filename")), data: d, url: true})
				}
			case ep == epMessages && typ == "document":
				src := field(b, blk, "source")
				if strValue(b, field(b, src, "type")) != "base64" {
					return true
				}
				if d := field(b, src, "data"); isString(b, d) {
					out = append(out, attachment{block: blk, mime: lower(strValue(b, field(b, src, "media_type"))),
						name: strValue(b, field(b, blk, "title")), data: d})
				}
			}
			return true
		})
		return true
	})
	return out
}

func lower(s string) string { return string(bytes.ToLower([]byte(s))) }

// parseDataURL splits "data:<mime>;base64,<payload>"; ok=false for anything else.
func parseDataURL(s string) (mime, payload string, ok bool) {
	if len(s) < 5 || s[:5] != "data:" {
		return "", "", false
	}
	i := bytes.IndexByte([]byte(s[:min(len(s), 256)]), ',')
	if i < 0 {
		return "", "", false
	}
	meta := s[5:i]
	if len(meta) < 7 || meta[len(meta)-7:] != ";base64" {
		return "", "", false
	}
	return lower(meta[:len(meta)-7]), s[i+1:], true
}

// convertAttachments rewrites the file blocks of a chat or messages body that
// a converter handles. It returns the new body, or nil when nothing changed.
func (s *server) convertAttachments(b []byte, ep endpoint) []byte {
	if (ep != epChat && ep != epMessages) || len(s.converters()) == 0 || !mayHaveAttachments(b) {
		return nil
	}
	var edits []edit
	for _, a := range findAttachments(b, ep) {
		mime := a.mime
		var payload string
		if a.url {
			// look at the data URL's header before unescaping the payload
			head := interior(b, a.data)
			// bodyscan: bounded: the first 256 bytes of a payload
			head = bytes.ReplaceAll(head[:min(len(head), 256)], []byte(`\/`), []byte("/")) // some encoders escape '/'
			mt, _, ok := parseDataURL(string(head))
			if !ok || !s.acceptsAttachment(mt) {
				continue
			}
			_, payload, _ = parseDataURL(strValue(b, a.data))
			mime = mt
		} else {
			if !s.acceptsAttachment(mime) {
				continue
			}
			payload = strValue(b, a.data)
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			continue
		}
		text, ok := s.attachmentText(mime, a.name, raw)
		if !ok {
			continue
		}
		rep := make([]byte, 0, len(text)+32)
		rep = append(rep, `{"type":"text","text":"`...)
		rep = append(rep, text...)
		rep = append(rep, `"}`...)
		edits = append(edits, edit{span: a.block, rep: rep})
	}
	if len(edits) == 0 {
		return nil
	}
	return applyEdits(b, edits, nil)
}
