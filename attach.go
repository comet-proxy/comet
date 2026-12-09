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
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// textConverter turns one file format into plain text.
type textConverter struct {
	label   string                                 // "Word document"
	accepts func(mime string) bool                 // cheap check before decoding
	match   func(mime string, raw []byte) bool     // confirm on the bytes
	text    func(raw []byte) (string, bool, error) // text, truncated, error
	stable  func(err error) bool                   // text's error follows from the bytes: may be cached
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
			stable: docxStableErr,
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
	return s.convertCached(mime, name, convRaw, raw, func() ([]byte, bool) { return raw, true })
}

// --- conversion cache ---
//
// An attachment stays in the conversation, so every later turn sends the same
// file again. What a converter made of it is kept by content hash, like
// imgCache: the file is read once, the text comes back byte for byte the same,
// and the counters and the failure log line still count per request.

const convCacheMaxBytes = 16 << 20

// Kinds of content a cache key is taken from. A key from the base64 as it
// stands in the body lets a hit skip unescaping and decoding as well; the
// same file arriving decoded (Gemini, downloads) or in another encoding gets
// its own entry.
const (
	convRaw     byte = 'r' // the file's bytes
	convB64     byte = 'b' // a JSON string interior holding the base64
	convDataURL byte = 'u' // a JSON string interior holding a data URL
)

// convOutcome is what one converter made of one file, without the file name.
type convOutcome struct {
	matched bool
	failed  bool
	rest    []byte // the note after "[<label> <name>", as a JSON string interior
	reason  string // for the failure log
	size    int    // file bytes, for the failure log
	head    string // first file bytes in hex, for the failure log
}

type convKey struct {
	sum   [32]byte
	label string
}

var convCache = struct {
	sync.Mutex
	m     map[convKey]convOutcome
	order []convKey
	bytes int
}{m: map[convKey]convOutcome{}}

func (o convOutcome) cost() int { return len(o.rest) + len(o.reason) + len(o.head) + 128 }

// convertCached is attachmentText for content that is the file (convRaw) or
// stands for it in the body; raw decodes it, on a miss only (ok=false: it
// does not decode, nothing is converted).
func (s *server) convertCached(mime, name string, kind byte, content []byte, raw func() ([]byte, bool)) ([]byte, bool) {
	var sum [32]byte
	hashed := false
	var file []byte
	decoded := false
	for _, c := range s.converters() {
		if !c.accepts(mime) {
			continue
		}
		if !hashed {
			h := sha256.New()
			h.Write([]byte{kind})
			h.Write([]byte(mime))
			h.Write([]byte{0})
			h.Write(content)
			h.Sum(sum[:0])
			hashed = true
		}
		k := convKey{sum, c.label}
		convCache.Lock()
		o, hit := convCache.m[k]
		convCache.Unlock()
		if !hit {
			if !decoded {
				var ok bool
				if file, ok = raw(); !ok {
					return nil, false
				}
				decoded = true
			}
			var keep bool
			o, keep = c.convert(mime, file)
			if keep {
				convPut(k, o)
			}
		}
		if !o.matched {
			continue
		}
		return c.render(o, name), true
	}
	return nil, false
}

func convPut(k convKey, o convOutcome) {
	if o.cost() > convCacheMaxBytes/4 {
		return
	}
	convCache.Lock()
	defer convCache.Unlock()
	if _, dup := convCache.m[k]; dup {
		return
	}
	convCache.m[k] = o
	convCache.order = append(convCache.order, k)
	convCache.bytes += o.cost()
	for convCache.bytes > convCacheMaxBytes && len(convCache.order) > 0 {
		old := convCache.order[0]
		convCache.order = convCache.order[1:]
		convCache.bytes -= convCache.m[old].cost()
		delete(convCache.m, old)
	}
}

// convert runs the converter on one file. keep: the outcome follows from the
// bytes alone (a failure the converter calls stable, or none), so it may be
// served again.
func (c textConverter) convert(mime string, raw []byte) (o convOutcome, keep bool) {
	if !c.match(mime, raw) {
		return convOutcome{}, true
	}
	o = convOutcome{matched: true, size: len(raw), head: fmt.Sprintf("%X", raw[:min(len(raw), 8)])}
	text, cut, err := c.text(raw)
	if err != nil || text == "" {
		// size and file signature only (no content): D0CF11E0 = OLE (legacy
		// .doc or an encrypted .docx), 504B0304 = zip. Converter errors carry
		// fixed text; the cap guards against one that does not.
		o.failed, o.reason = true, "empty"
		msg := " could not be read"
		if err != nil {
			o.reason = capReason(err.Error())
			msg += ": " + o.reason
		}
		o.rest = appendQuoted(nil, []byte(msg+"]"))
		return o, err == nil || (c.stable != nil && c.stable(err))
	}
	if cut {
		text += "\n[truncated at 1 MiB]"
	}
	o.rest = appendQuoted(nil, []byte(", converted to plain text; images and formatting are not included]\n"+text))
	return o, true
}

// render counts and logs one use of an outcome and returns the block text.
// appendQuoted escapes byte by byte, so quoting the head and the cached rest
// apart gives the bytes of quoting them together.
func (c textConverter) render(o convOutcome, name string) []byte {
	if o.failed {
		c.failed.Add(1)
		logEvent(c.label+" conversion failed", "bytes", strconv.Itoa(o.size), "head", o.head, "err", o.reason)
	} else {
		c.ok.Add(1)
	}
	head := "[" + c.label
	if name != "" {
		head += " " + name
	}
	out := appendQuoted(make([]byte, 0, len(head)+len(o.rest)), []byte(head))
	return append(out, o.rest...)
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

// findAttachments lists the file blocks of a chat or messages request.
// The proxy looks for them only in a body with a needle of mkFile
// (markers.go), which every block returned here has: the raw key
// "file_data" of a chat file, the "type" key with a value that may decode to
// "document" of a messages document. Whatever else this comes to accept must
// have a needle there too.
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

// wantsAttachments: is a converter on for this endpoint? Then the marker pass
// also looks for mkAttach and mkFile, and a request without both is not
// parsed for files.
func (s *server) wantsAttachments(ep endpoint) bool {
	return (ep == epChat || ep == epMessages) && len(s.converters()) > 0
}

// convertAttachments rewrites the file blocks of a chat or messages body that
// a converter handles. It returns the new body, or nil when nothing changed.
// The caller has seen mkAttach, asked for with mkFile, in the body.
func (s *server) convertAttachments(b []byte, ep endpoint) []byte {
	if !s.wantsAttachments(ep) {
		return nil
	}
	var edits []edit
	for _, a := range findAttachments(b, ep) {
		mime := a.mime
		kind := convB64
		if a.url {
			// look at the data URL's header before unescaping the payload
			head := interior(b, a.data)
			// bodyscan: bounded: the first 256 bytes of a payload
			head = bytes.ReplaceAll(head[:min(len(head), 256)], []byte(`\/`), []byte("/")) // some encoders escape '/'
			mt, _, ok := parseDataURL(string(head))
			if !ok || !s.acceptsAttachment(mt) {
				continue
			}
			mime, kind = mt, convDataURL
		} else if !s.acceptsAttachment(mime) {
			continue
		}
		// the payload is unescaped and decoded only on a cache miss; the
		// key is the string as it stands, which (with the kind and mime)
		// determines the file
		decode := func() ([]byte, bool) {
			var payload string
			if a.url {
				_, payload, _ = parseDataURL(strValue(b, a.data))
			} else {
				payload = strValue(b, a.data)
			}
			raw, err := base64.StdEncoding.DecodeString(payload)
			return raw, err == nil
		}
		text, ok := s.convertCached(mime, a.name, kind, interior(b, a.data), decode)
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
