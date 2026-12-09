package main

// Images that Copilot would reject, fixed on the upstream body of every
// protocol. Measured on Copilot (2026-12):
//
//   - /chat/completions answers 413 to a body over 5 MiB (5,240,106 bytes
//     passed, 5,250,106 failed). Gemini requests are translated to chat, so
//     they share the limit. /v1/messages and /responses took 16 MB.
//   - Claude models reject an image whose base64 is over 10 MiB, or with a
//     side over 8000 px, on /v1/messages and on /chat/completions alike.
//   - every endpoint answers 400 to an image it cannot decode ("Could not
//     process image", "could not parse image", "invalid request body", or a
//     bare "Bad Request").
//
// Three switches, all on by default and all inert on a request that fits:
//
//	COMET_IMAGE_SHRINK  downscale inline PNG/JPEG/GIF to COMET_IMAGE_MAX_SIDE
//	                    (JPEG; transparency on white) when the chat body is
//	                    over the limit, and on any endpoint for an image over
//	                    10 MiB or 8000 px (Claude's limits; Copilot's chat
//	                    endpoint enforces them for Claude models too). A
//	                    result is kept only if smaller, except for those.
//	COMET_IMAGE_TRIM    if still over, replace the oldest images with a text
//	                    note, in batches of 5 so the trimmed set changes
//	                    rarely and the prompt cache keeps its prefix.
//	COMET_IMAGE_CLEAN   on an upstream 400 for a body with images, drop the
//	                    images that do not decode and strip JPEG ICC
//	                    profiles, then resend once.
//
// Results are deterministic and cached by content hash, so the same history
// becomes the same bytes on every turn.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif" // image.Decode
	_ "image/png" // image.Decode
	"io"
	"net/http"
	"strings"
	"sync"
)

const (
	imgQuality       = 85
	imgMinShrink     = 200 << 10 // decoded bytes; smaller images are left alone when only the body is too big
	imgMaxPixels     = 50_000_000
	imgHardBase64    = 10 << 20 // Claude per-image limit
	imgHardSide      = 8000     // Claude per-side limit
	imgTrimBatch     = 5
	imgCacheMaxBytes = 64 << 20
)

var (
	imgTrimmedNote = "[earlier image omitted to fit Copilot's request size limit]"
	imgCorruptNote = "[an attached image was omitted because it could not be decoded]"
	imgSem         = make(chan struct{}, 2) // requests decoding images at once
)

// imgRef is one inline image in a request body.
type imgRef struct {
	part  span   // the content block, replaced when trimmed
	ptype string // image_url (chat), image (messages), input_image (responses)
	data  span   // JSON string: a data URL, or bare base64 (messages)
	url   bool
	mtype span // messages: source.media_type
	mime  string
}

// findImages lists the inline images of the conversation (messages or input,
// at any depth, so tool results count too), oldest first. System prompts
// are never touched.
func findImages(b []byte) []imgRef {
	var m [2]member
	if !scanTop(b, m[:], "messages", "input") {
		return nil
	}
	var out []imgRef
	for _, mm := range m {
		if isArray(b, mm.value) {
			w := imgWalk{b: b, out: out}
			if end, _, ok := w.value(mm.value.start, 0); ok && end == mm.value.end {
				out = w.out
				continue
			}
			// not plain enough for the one-pass walk (out is as it was before
			// it): the old walk decides
			walkImages(b, mm.value, 0, &out)
		}
	}
	return out
}

// imgWalk is findImages in one pass: each value is parsed once, and an
// object's members are read once for both questions the old walk asked
// with separate scans (is it an image block, which values to descend into).
//
// It gives what walkImages gives, or fails and leaves the decision to
// walkImages. The old walk takes spans from skipValue, which counts
// brackets and skips strings; field and eachMember then parse an object's
// members. This walk parses everything as eachMember and nextElem do, and
// fails on a scalar that holds '"', '{' or '[' (skipValue would read those
// as a string or a bracket). Without such a scalar, both see the same
// strings and brackets, so every value ends where skipValue ends it, an
// object parses here exactly when field's scan of it succeeds, and the last
// member with a key here is the one field returns. Nesting deeper than
// skipValue allows cannot occur: scanTop has skipped the whole array.
//
// The depth limit is kept: refs are added only at depth 64 or less, as
// walkImages does not look further, but deeper values are still parsed
// (their ends and members are needed above). Images found inside an object
// that turns out to be an image block itself are dropped again, as
// walkImages does not descend into image blocks.
type imgWalk struct {
	b   []byte
	out []imgRef
}

// imgMembers are the last members of an object, by key, that imageBlock
// reads from it when it is the image block's image_url or source object.
type imgMembers struct {
	typ, url, data, mediaType span
}

// value parses the value at i and returns its end; for an object, also its
// members of interest.
func (w *imgWalk) value(i, depth int) (int, imgMembers, bool) {
	b := w.b
	if i >= len(b) {
		return i, imgMembers{}, false
	}
	switch b[i] {
	case '"':
		e, ok := skipString(b, i)
		return e, imgMembers{}, ok
	case '{':
		return w.object(i, depth)
	case '[':
		e, ok := w.array(i, depth)
		return e, imgMembers{}, ok
	}
	// a number or literal, as skipValue reads one
	j := i
	for ; j < len(b); j++ {
		switch b[j] {
		case ',', '}', ']', ' ', '\t', '\n', '\r':
			return j, imgMembers{}, j > i
		case '"', '{', '[':
			return j, imgMembers{}, false
		}
	}
	return j, imgMembers{}, false
}

// array parses the array at i as forEachElem reads it.
func (w *imgWalk) array(i, depth int) (int, bool) {
	b := w.b
	i++
	for {
		i = skipWS(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipWS(b, i+1)
		}
		if i >= len(b) {
			return i, false
		}
		if b[i] == ']' {
			return i + 1, true
		}
		e, _, ok := w.value(i, depth+1)
		if !ok {
			return e, false
		}
		i = e
	}
}

// object parses the object at i as eachMember reads it, and decides whether
// it is an image block.
func (w *imgWalk) object(i, depth int) (int, imgMembers, bool) {
	b := w.b
	start, n := i, len(w.out)
	var mine imgMembers
	var imageURL, source span
	var imageURLm, sourcem imgMembers
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return i + 1, mine, true
	}
	for {
		if i >= len(b) || b[i] != '"' {
			return i, mine, false
		}
		ke, ok := skipString(b, i)
		if !ok {
			return ke, mine, false
		}
		key := b[i+1 : ke-1]
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return i, mine, false
		}
		i = skipWS(b, i+1)
		ve, m, ok := w.value(i, depth+1)
		if !ok {
			return ve, mine, false
		}
		v := span{i, ve}
		switch string(key) {
		case "type":
			mine.typ = v
		case "url":
			mine.url = v
		case "data":
			mine.data = v
		case "media_type":
			mine.mediaType = v
		case "image_url":
			imageURL, imageURLm = v, m
		case "source":
			source, sourcem = v, m
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return i, mine, false
		}
		if b[i] == '}' {
			break
		}
		if b[i] != ',' {
			return i, mine, false
		}
		i = skipWS(b, i+1)
	}
	end := i + 1
	if depth > 64 {
		return end, mine, true
	}
	obj := span{start, end}
	if r, ok := imageBlockOf(b, obj, mine.typ, imageURL, imageURLm, source, sourcem); ok {
		w.out = append(w.out[:n], r)
	}
	return end, mine, true
}

// imageBlockOf is imageBlock on members already found: typ, image_url and
// source of obj, and the members of those two when they are objects.
func imageBlockOf(b []byte, obj, t, imageURL span, iu imgMembers, src span, sm imgMembers) (imgRef, bool) {
	if !isString(b, t) {
		return imgRef{}, false
	}
	var typ string
	switch {
	case strEquals(b, t, "image_url"):
		typ = "image_url"
	case strEquals(b, t, "input_image"):
		typ = "input_image"
	case strEquals(b, t, "image"):
		if !isObject(b, src) || !strEquals(b, sm.typ, "base64") {
			return imgRef{}, false
		}
		d, mt := sm.data, sm.mediaType
		if !isString(b, d) || !isString(b, mt) {
			return imgRef{}, false
		}
		return imgRef{part: obj, ptype: "image", data: d, mtype: mt, mime: lower(strValue(b, mt))}, true
	default:
		return imgRef{}, false
	}
	u := imageURL
	if isObject(b, u) {
		u = iu.url
	}
	if !isString(b, u) {
		return imgRef{}, false
	}
	head := interior(b, u)
	// bodyscan: bounded: the first 128 bytes of a URL
	head = bytes.ReplaceAll(head[:min(len(head), 128)], []byte(`\/`), []byte("/"))
	mt, _, ok := parseDataURL(string(head))
	if !ok || !strings.HasPrefix(mt, "image/") {
		return imgRef{}, false
	}
	return imgRef{part: obj, ptype: typ, data: u, url: true, mime: mt}, true
}

// walkImages is the walk findImages falls back on when imgWalk fails.
func walkImages(b []byte, sp span, depth int, out *[]imgRef) {
	if depth > 64 {
		return
	}
	switch {
	case isArray(b, sp):
		forEachElem(b, sp, func(el span) bool {
			walkImages(b, el, depth+1, out)
			return true
		})
	case isObject(b, sp):
		if r, ok := imageBlock(b, sp); ok {
			*out = append(*out, r)
			return
		}
		eachMember(b, sp, func(_ []byte, v span) bool {
			if v.ok() && (b[v.start] == '{' || b[v.start] == '[') {
				walkImages(b, v, depth+1, out)
			}
			return true
		})
	}
}

// imageBlock recognises an inline image content block of any protocol.
func imageBlock(b []byte, obj span) (imgRef, bool) {
	t := field(b, obj, "type")
	if !isString(b, t) {
		return imgRef{}, false
	}
	switch typ := strValue(b, t); typ {
	case "image_url", "input_image":
		u := field(b, obj, "image_url")
		if isObject(b, u) {
			u = field(b, u, "url")
		}
		if !isString(b, u) {
			return imgRef{}, false
		}
		head := interior(b, u)
		// bodyscan: bounded: the first 128 bytes of a URL
		head = bytes.ReplaceAll(head[:min(len(head), 128)], []byte(`\/`), []byte("/"))
		mt, _, ok := parseDataURL(string(head))
		if !ok || !strings.HasPrefix(mt, "image/") {
			return imgRef{}, false
		}
		return imgRef{part: obj, ptype: typ, data: u, url: true, mime: mt}, true
	case "image":
		src := field(b, obj, "source")
		if strValue(b, field(b, src, "type")) != "base64" {
			return imgRef{}, false
		}
		d, mt := field(b, src, "data"), field(b, src, "media_type")
		if !isString(b, d) || !isString(b, mt) {
			return imgRef{}, false
		}
		return imgRef{part: obj, ptype: typ, data: d, mtype: mt, mime: lower(strValue(b, mt))}, true
	}
	return imgRef{}, false
}

// payload returns the base64 of an image.
func (r imgRef) payload(b []byte) string {
	s := strValue(b, r.data)
	if r.url {
		_, p, _ := parseDataURL(s)
		return p
	}
	return s
}

// b64Chars returns the payload as it stands in the body: after the comma of
// a data URL, escapes not undone, nothing copied.
func (r imgRef) b64Chars(b []byte) []byte {
	in := interior(b, r.data)
	if r.url {
		if i := bytes.IndexByte(in[:min(len(in), 256)], ','); i >= 0 {
			in = in[i+1:]
		}
	}
	return in
}

// head returns about the first n base64 characters without copying the
// whole payload (escaped slashes in that prefix are undone).
// bodyscan: bounded: about n bytes from the start of a payload
func (r imgRef) head(b []byte, n int) string {
	in := r.b64Chars(b)
	in = in[:min(len(in), n+n/8)]
	if bytes.IndexByte(in, '\\') >= 0 {
		in = bytes.ReplaceAll(in, []byte(`\/`), []byte("/"))
	}
	return string(in[:min(len(in), n)])
}

// replaceData returns the edits that set an image to a JPEG payload.
func (r imgRef) replaceData(b64 string) []edit {
	if r.url {
		return []edit{{span: r.data, rep: quoteJSON("data:image/jpeg;base64," + b64)}}
	}
	return []edit{{span: r.data, rep: quoteJSON(b64)}, {span: r.mtype, rep: []byte(`"image/jpeg"`)}}
}

// textBlock is the protocol's text block replacing a removed image.
func (r imgRef) textBlock(note string) []byte {
	typ := "text"
	if r.ptype == "input_image" {
		typ = "input_text"
	}
	return []byte(`{"type":"` + typ + `","text":` + string(quoteJSON(note)) + `}`)
}

// upstreamLimit is Copilot's body limit for an upstream endpoint, 0 if none known.
func (s *server) upstreamLimit(ep endpoint) int64 {
	if ep == epChat {
		return s.cfg.ChatUpstreamMax
	}
	return 0
}

// fitImages makes the images of an upstream body acceptable to Copilot
// (shrink, then trim). ep is the upstream endpoint. It returns the edits that
// do so, for bodyBuf.apply (or applyEdits); nil: nothing to change. The reps
// are new bytes, never pointing into b.
func (s *server) fitImages(ctx context.Context, ep endpoint, b []byte) []edit {
	if !s.cfg.ImageShrink && !s.cfg.ImageTrim {
		return nil
	}
	// bodyscan: hot: one pass over a translated Gemini request
	return s.fitImagesIf(ctx, ep, b, scanMarks(b, imageMark(ep)) != 0)
}

// fitImagesIf is fitImages for a caller that already knows whether b has the
// image marker of ep (the proxy path: the request's marker pass).
func (s *server) fitImagesIf(ctx context.Context, ep endpoint, b []byte, mayImage bool) []edit {
	if !mayImage || (!s.cfg.ImageShrink && !s.cfg.ImageTrim) {
		return nil
	}
	limit := s.upstreamLimit(ep)
	over := limit > 0 && int64(len(b)) > limit
	imgs := findImages(b)
	if len(imgs) == 0 {
		return nil
	}
	// imgSem is taken at the first image that must really be decoded (a cache
	// miss), not here: most requests with images need no work, and they must
	// not queue behind one that is shrinking large images.
	slot := imgSlot{ctx: ctx}
	defer slot.release()

	// per image: the bytes it will take, and its edits
	size := make([]int, len(imgs))
	edits := make([][]edit, len(imgs))
	total := len(b)
	for i, r := range imgs {
		size[i] = r.part.end - r.part.start
	}
	shrunk, trimmed := 0, 0
	setShrunk := func(i int, b64 string) {
		es := imgs[i].replaceData(b64)
		delta := 0
		for _, e := range es {
			delta += len(e.rep) - (e.end - e.start)
		}
		edits[i] = es
		size[i] += delta
		total += delta
		shrunk++
	}

	if s.cfg.ImageShrink {
		// hard per-image limits of Claude models (on /v1/messages and on chat,
		// which Copilot converts); harmless for the others
		{
			for i, r := range imgs {
				// cheap checks on the raw bytes first; the payload is copied only to shrink
				big := r.data.end-r.data.start > imgHardBase64 && len(r.payload(b)) > imgHardBase64
				if big || r.side(b) > imgHardSide {
					out, ok, canceled := shrinkCachedIn(&slot, r.payload(b), s.cfg.ImageMaxSide, false)
					if canceled {
						return nil
					}
					if ok {
						setShrunk(i, out)
					}
				}
			}
		}
		// body limit: every sizeable image, in parallel
		if over && int64(total) > limit {
			type res struct {
				out          string
				ok, canceled bool
			}
			results := make([]res, len(imgs))
			var wg sync.WaitGroup
			work := make(chan int)
			for w := 0; w < 3; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range work {
						p := imgs[i].payload(b)
						if len(p)*3/4 < imgMinShrink {
							continue
						}
						r := &results[i]
						r.out, r.ok, r.canceled = shrinkCachedIn(&slot, p, s.cfg.ImageMaxSide, true)
					}
				}()
			}
			for i := range imgs {
				if edits[i] == nil && ctx.Err() == nil {
					work <- i
				}
			}
			close(work)
			wg.Wait()
			for _, r := range results {
				if r.canceled {
					return nil
				}
			}
			for i, r := range results {
				if r.ok {
					setShrunk(i, r.out)
				}
			}
		}
	}

	if s.cfg.ImageTrim && over && int64(total) > limit {
		// oldest first, whole batches
		n, t := 0, total
		for ; n < len(imgs) && int64(t) > limit; n++ {
			t -= size[n] - len(imgs[n].textBlock(imgTrimmedNote))
		}
		n = min(len(imgs), (n+imgTrimBatch-1)/imgTrimBatch*imgTrimBatch)
		for i := 0; i < n; i++ {
			rep := imgs[i].textBlock(imgTrimmedNote)
			total -= size[i] - len(rep)
			edits[i] = []edit{{span: imgs[i].part, rep: rep}}
			trimmed++
		}
	}
	// counted only here: a request that gave up waiting for imgSem changed nothing
	s.stats.imagesShrunk.Add(uint64(shrunk))
	s.stats.imagesTrimmed.Add(uint64(trimmed))

	var all []edit
	for _, es := range edits {
		all = append(all, es...)
	}
	if len(all) == 0 {
		return nil
	}
	if over && int64(total) > limit {
		logEvent("request still over Copilot's body limit after image fitting", "bytes", itoa(total), "limit", itoa(int(limit)))
	}
	return all
}

// side returns the longer side of the image, 0 if unknown. PNG and GIF keep
// the size in the first bytes; a JPEG may need more (EXIF comes first).
func (r imgRef) side(b []byte) int {
	if n, ok := r.sideHeader(b); ok {
		return n
	}
	if n, ok := r.sideJPEG(b); ok {
		return n
	}
	return r.sideDecode(b)
}

// sideJPEG is side for a JPEG whose base64 is plain, without decoding the
// window into a buffer: image.DecodeConfig reads the payload through a
// b64Reader, which decodes 1024 characters at a time as the decoder asks for
// bytes. The decoder stops after the frame header (JFIF) or at the start of
// scan, so a photo whose EXIF block comes first costs that block, not 256
// KiB. ok=false: not a JPEG, a header pngHeaderOK accepts, or a character
// outside the alphabet where it matters; left to sideDecode.
//
// It gives what sideDecode gives. Let W be the first 256 KiB of the payload
// cut to a multiple of 4, and W1 its first 4 KiB. A round of sideDecode
// returns 0 when its window does not decode; when W1 (W) is plain, the first
// (second) round decodes exactly W1 (W), as head's truncation and the cut
// keep those characters and there is nothing to unescape. A plain prefix
// decodes to the same bytes in every round and here. image.DecodeConfig
// sniffs the same first bytes through Peek as through the bufio.Reader it
// wraps a bytes.Reader in, and the JPEG decoder reads its input in order and
// decides on the bytes it has read, however they are chunked. Every chunk
// b64Reader decoded was plain (it gives up otherwise), so on the bytes it
// gave:
//   - DecodeConfig fails: every round of sideDecode fails at the same byte,
//     runs out before it, or does not decode: 0;
//   - it succeeds and b64Reader decoded no more than W1: the first round
//     gives the same size once the rest of W1 is checked to be plain;
//   - it succeeds and b64Reader decoded past W1: with all of W checked to be
//     plain, the first round gives that size or fails for want of bytes, and
//     then the second round gives it.
//
// The second round runs only for an FF D8 header and a payload of 4 KiB or
// more; for a shorter one W is W1. pngHeaderOK, which sideDecode tries first
// in each round, sees the same 24 bytes in both and is checked here.
func (r imgRef) sideJPEG(b []byte) (int, bool) {
	in := r.b64Chars(b)
	w := in[:min(len(in), 256<<10)]
	w = w[:len(w)/4*4]
	k := min(len(w), 32)
	if k < 4 || !b64Plain(w[:k]) {
		return 0, false
	}
	var h [24]byte
	n, _ := base64.StdEncoding.Decode(h[:], w[:k]) // plain, a multiple of 4: no error
	if h[0] != 0xFF || h[1] != 0xD8 || pngHeaderOK(h[:n]) {
		return 0, false
	}
	d := &b64Reader{src: w}
	cfg, _, err := image.DecodeConfig(d)
	if d.bad {
		return 0, false
	}
	if err != nil {
		return 0, true
	}
	end := len(w)
	if d.pos <= 4<<10 {
		end = min(end, 4<<10)
	}
	if !b64Plain(w[d.pos:end]) {
		return 0, false
	}
	return max(cfg.Width, cfg.Height), true
}

// b64Reader gives the bytes that the plain base64 src decodes to, then
// io.EOF, decoding a chunk at a time as they are read. It has Peek, so
// image.DecodeConfig uses it as it is. A chunk with a character outside the
// alphabet sets bad and ends the stream with errB64NotPlain.
type b64Reader struct {
	src  []byte // a multiple of 4 characters
	pos  int    // src[:pos] is decoded
	bad  bool
	r, w int // buf[r:w]: decoded, not yet read
	buf  [768]byte
}

var (
	errB64NotPlain = errors.New("base64 not plain")
	errB64Peek     = errors.New("peek beyond the buffer")
)

// more moves the unread bytes to the front of buf and decodes the next chunk
// of src behind them.
func (d *b64Reader) more() error {
	if d.bad {
		return errB64NotPlain
	}
	if d.pos == len(d.src) {
		return io.EOF
	}
	n := copy(d.buf[:], d.buf[d.r:d.w])
	d.r, d.w = 0, n
	k := min(len(d.src)-d.pos, (len(d.buf)-n)/3*4)
	if k == 0 {
		return errB64Peek
	}
	c := d.src[d.pos : d.pos+k]
	if !b64Plain(c) {
		d.bad = true
		return errB64NotPlain
	}
	m, _ := base64.StdEncoding.Decode(d.buf[n:], c) // plain, a multiple of 4: no error
	d.w += m
	d.pos += k
	return nil
}

func (d *b64Reader) Read(p []byte) (int, error) {
	if d.r == d.w {
		if err := d.more(); err != nil {
			return 0, err
		}
	}
	n := copy(p, d.buf[d.r:d.w])
	d.r += n
	return n, nil
}

// Peek returns the next n bytes without reading them, or an error if fewer
// remain, as bufio.Reader does; n up to 766 (image formats' magic strings
// are a few bytes; the longest registered here is PNG's 8).
func (d *b64Reader) Peek(n int) ([]byte, error) {
	for d.w-d.r < n {
		if err := d.more(); err != nil {
			return d.buf[d.r:d.w], err
		}
	}
	return d.buf[d.r : d.r+n], nil
}

// sideHeader is side for a PNG or GIF payload whose first 4 KiB are plain
// base64, without decoding or copying them: the size is in the first 24
// bytes. ok=false: anything else, left to sideDecode.
//
// It gives what sideDecode gives. That decodes the first 4096 characters
// (fewer if the payload is shorter; escaped slashes undone) and returns 0 on
// a decoding error. Characters from the alphabet alone, L of them, always
// decode, to L/4*3 bytes, and leave nothing to undo. Then:
//   - PNG: pngHeaderOK reads bytes 8..24 only, so the first 32 characters
//     settle it;
//   - GIF (exact GIF87a / GIF89a header, which image.DecodeConfig hands to
//     image/gif): DecodeConfig reads the 13-byte screen descriptor and the
//     global colour table, if the flag in byte 10 says there is one, and
//     fails (side 0) when the decoded prefix is shorter than that.
func (r imgRef) sideHeader(b []byte) (int, bool) {
	in := r.b64Chars(b)
	in = in[:min(len(in), 4<<10)]
	if len(in) < 32 || !b64Plain(in[:32]) {
		return 0, false
	}
	var h [24]byte
	if n, err := base64.StdEncoding.Decode(h[:], in[:32]); err != nil || n != len(h) {
		return 0, false
	}
	var side, need int
	switch {
	case pngHeaderOK(h[:]):
		side = int(max(binary.BigEndian.Uint32(h[16:20]), binary.BigEndian.Uint32(h[20:24])))
	case string(h[:6]) == "GIF87a" || string(h[:6]) == "GIF89a":
		side = max(int(h[6])+int(h[7])<<8, int(h[8])+int(h[9])<<8)
		need = 13
		if h[10]&0x80 != 0 {
			need += 3 << (1 + h[10]&7)
		}
	default:
		return 0, false
	}
	if !b64Plain(in[32:]) {
		return 0, false
	}
	if len(in)/4*3 < need {
		return 0, true // a GIF cut short in its colour table: DecodeConfig fails
	}
	return side, true
}

// b64Std marks the characters of the standard base64 alphabet (no padding).
var b64Std = func() (t [256]bool) {
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/" {
		t[c] = true
	}
	return
}()

// b64Plain reports whether s holds only base64 alphabet characters. Sixteen
// bytes at a time, as two words: a byte is in the alphabet when it is below
// 0x80 and is in 'a'..'z' with bit 5 set (a letter of either case), or is in
// '/'..'9', or is '+' (b64Range).
func b64Plain(s []byte) bool {
	// the addends come from a variable so that they stay in registers: arm64
	// builds a constant this wide in four instructions, at every use
	k := b64Words
	for len(s) >= 16 {
		x, y := binary.LittleEndian.Uint64(s), binary.LittleEndian.Uint64(s[8:])
		vx := b64Range(x|k.case_, k.loAZ, k.hiAZ) | b64Range(x, k.lo09, k.hi09) | b64Range(x, k.loPlus, k.hiPlus)
		vy := b64Range(y|k.case_, k.loAZ, k.hiAZ) | b64Range(y, k.lo09, k.hi09) | b64Range(y, k.loPlus, k.hiPlus)
		// &^x fails a byte of 0x80 or more, whatever its sums carried into
		// the next byte; below 0x80 nothing carries
		if vx&^x&vy&^y&k.top != k.top {
			return false
		}
		s = s[16:]
	}
	for _, c := range s {
		if !b64Std[c] {
			return false
		}
	}
	return true
}

// b64Range sets the top bit of each byte of x that is in a range lo..hi
// (below 0x80), given addl = 0x80-lo and addh = 0x7F-hi in every byte, when
// all bytes of x are below 0x80: x+addl has the top bit of a byte set exactly
// when the byte is at least lo, x+addh has it clear exactly when the byte is
// at most hi, and neither sum carries into the next byte.
func b64Range(x, addl, addh uint64) uint64 {
	return (x + addl) &^ (x + addh)
}

// b64Words are b64Range's addends for 'a'..'z', '/'..'9' and '+'; case_
// sets bit 5 of every byte and top marks the top bits.
var b64Words = func() (k struct{ loAZ, hiAZ, lo09, hi09, loPlus, hiPlus, case_, top uint64 }) {
	const ones = 0x0101010101010101
	k.loAZ, k.hiAZ = (0x80-'a')*ones, (0x7F-'z')*ones
	k.lo09, k.hi09 = (0x80-'/')*ones, (0x7F-'9')*ones
	k.loPlus, k.hiPlus = (0x80-'+')*ones, (0x7F-'+')*ones
	k.case_, k.top = 0x20*ones, 0x80*ones
	return
}()

// sideDecode is side by decoding: the first 4 KiB of base64, and up to 256
// KiB for a JPEG whose frame header comes after them.
func (r imgRef) sideDecode(b []byte) int {
	for _, n := range []int{4 << 10, 256 << 10} {
		b64 := r.head(b, n)
		head, err := base64.StdEncoding.DecodeString(b64[:len(b64)/4*4])
		if err != nil {
			return 0
		}
		if pngHeaderOK(head) {
			// from IHDR, which comes first: DecodeConfig reads a paletted PNG on
			// to PLTE, which metadata (an ICC profile, text) can push past 4 KiB
			return int(max(binary.BigEndian.Uint32(head[16:20]), binary.BigEndian.Uint32(head[20:24])))
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(head)); err == nil {
			return max(cfg.Width, cfg.Height)
		}
		if len(b64) < n || !bytes.HasPrefix(head, []byte{0xFF, 0xD8}) {
			break // that was all of it, or not a JPEG (others keep the size up front)
		}
	}
	return 0
}

// --- shrinking ---

var imgCache = struct {
	sync.Mutex
	m     map[[32]byte]string
	order [][32]byte
	bytes int
}{m: map[[32]byte]string{}}

// imgSlot is one request's place in imgSem: taken at the first image that
// must really be decoded and kept until the request is done, so at most
// cap(imgSem) requests decode at once, each with its own workers, as before.
type imgSlot struct {
	ctx      context.Context
	mu       sync.Mutex
	held     bool
	canceled bool
}

// acquire waits for imgSem; false once the request's context has ended.
func (g *imgSlot) acquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return true
	}
	if g.canceled {
		return false
	}
	select {
	case imgSem <- struct{}{}:
		g.held = true
		return true
	case <-g.ctx.Done():
		g.canceled = true
		return false
	}
}

func (g *imgSlot) release() {
	g.mu.Lock()
	if g.held {
		<-imgSem
		g.held = false
	}
	g.mu.Unlock()
}

// shrinkCached downscales one base64 image to JPEG. With onlySmaller the
// result must be smaller than the input. "" results are cached too, here and
// in the instances' shared cache (imgshared.go).
func shrinkCached(b64 string, side int, onlySmaller bool) (string, bool) {
	v, ok, _ := shrinkCachedIn(nil, b64, side, onlySmaller)
	return v, ok
}

// shrinkCachedIn is shrinkCached for a request: a miss in both caches first
// takes the request's slot in imgSem (nil: none to take). canceled: the
// request's context ended while waiting for it; nothing was computed.
func shrinkCachedIn(slot *imgSlot, b64 string, side int, onlySmaller bool) (v string, ok, canceled bool) {
	h := sha256.New()
	var hdr [9]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(side))
	if onlySmaller {
		hdr[4] = 1
	}
	h.Write(hdr[:])
	h.Write([]byte(b64))
	var k [32]byte
	h.Sum(k[:0])
	imgCache.Lock()
	v, hit := imgCache.m[k]
	imgCache.Unlock()
	if hit {
		imgCacheHits.Add(1)
		return v, v != "", false
	}
	t := imgToolsCur.Load()
	enc := "go"
	if t != nil {
		enc = "tool"
	}
	sh := imgSharedCur.Load()
	if v, hit = sh.get(k, enc); hit {
		imgCacheShared.Add(1)
	} else {
		if slot != nil && !slot.acquire() {
			return "", false, true
		}
		imgCacheComputed.Add(1)
		var cacheable bool
		v, _, cacheable = shrinkImageWith(t, b64, side, onlySmaller)
		if !cacheable {
			return v, v != "", false // a stand-in result: not to be served again
		}
		sh.put(k, enc, v)
	}
	imgCache.Lock()
	if _, dup := imgCache.m[k]; !dup {
		imgCache.m[k] = v
		imgCache.order = append(imgCache.order, k)
		imgCache.bytes += len(v) + 64
		for imgCache.bytes > imgCacheMaxBytes && len(imgCache.order) > 0 {
			old := imgCache.order[0]
			imgCache.order = imgCache.order[1:]
			imgCache.bytes -= len(imgCache.m[old]) + 64
			delete(imgCache.m, old)
		}
	}
	imgCache.Unlock()
	return v, v != "", false
}

// shrinkImage: long side at most side, JPEG, transparency on white; through
// djpeg / cjpeg when available (imgtool.go).
func shrinkImage(b64 string, side int, onlySmaller bool) (string, bool) {
	v, ok, _ := shrinkImageWith(imgToolsCur.Load(), b64, side, onlySmaller)
	return v, ok
}

// boxResize averages source pixels per target pixel (downscaling only).
func boxResize(src *image.RGBA, nw, nh int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0, y1 := y*h/nh, (y+1)*h/nh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < nw; x++ {
			x0, x1 := x*w/nw, (x+1)*w/nw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, a, n uint32
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride+x0*4 : sy*src.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					r += uint32(row[i])
					g += uint32(row[i+1])
					bl += uint32(row[i+2])
					a += uint32(row[i+3])
					n++
				}
			}
			o := y*dst.Stride + x*4
			dst.Pix[o] = uint8(r / n)
			dst.Pix[o+1] = uint8(g / n)
			dst.Pix[o+2] = uint8(bl / n)
			dst.Pix[o+3] = uint8(a / n)
		}
	}
	return dst
}

// --- cleaning after an upstream 400 ---

// cleanImages drops images that do not decode and strips JPEG ICC profiles.
// nil: nothing to clean (the 400 had another cause).
func (s *server) cleanImages(b []byte, ep endpoint) []byte {
	// bodyscan: gated: runs after an upstream 400 about an image
	if scanMarks(b, imageMark(ep)) == 0 {
		return nil
	}
	var edits []edit
	for _, r := range findImages(b) {
		raw, err := decodeB64(r.payload(b))
		if err != nil {
			edits = append(edits, edit{span: r.part, rep: r.textBlock(imgCorruptNote)})
			s.stats.imagesCleaned.Add(1)
			continue
		}
		if fixed, ok := stripJPEGICC(raw); ok {
			enc := base64.StdEncoding.EncodeToString(fixed)
			if r.url {
				edits = append(edits, edit{span: r.data, rep: quoteJSON("data:image/jpeg;base64," + enc)})
			} else {
				edits = append(edits, edit{span: r.data, rep: quoteJSON(enc)}, edit{span: r.mtype, rep: []byte(`"image/jpeg"`)})
			}
			s.stats.imagesCleaned.Add(1)
			continue
		}
		if !decodes(raw) {
			edits = append(edits, edit{span: r.part, rep: r.textBlock(imgCorruptNote)})
			s.stats.imagesCleaned.Add(1)
		}
	}
	if len(edits) == 0 {
		return nil
	}
	return applyEdits(b, edits, nil)
}

func decodeB64(s string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
	}
	return raw, err
}

// decodes reports whether Go can decode the image. Formats Go does not read
// (WebP and others) and images too large to try count as fine.
func decodes(raw []byte) bool {
	switch http.DetectContentType(raw) {
	case "image/png", "image/jpeg", "image/gif":
	default:
		return true
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	if cfg.Width*cfg.Height > imgMaxPixels {
		return true
	}
	_, _, err = image.Decode(bytes.NewReader(raw))
	return err == nil
}

// stripJPEGICC removes APP2 "ICC_PROFILE" segments; false when there are none.
func stripJPEGICC(raw []byte) ([]byte, bool) {
	if len(raw) < 4 || raw[0] != 0xFF || raw[1] != 0xD8 {
		return nil, false
	}
	out := make([]byte, 0, len(raw))
	out = append(out, raw[:2]...)
	found := false
	i := 2
	for i+4 <= len(raw) {
		if raw[i] != 0xFF {
			return nil, false
		}
		marker := raw[i+1]
		if marker == 0xDA { // start of scan: entropy-coded data follows
			break
		}
		if marker == 0xFF { // fill byte
			out = append(out, raw[i])
			i++
			continue
		}
		n := int(binary.BigEndian.Uint16(raw[i+2 : i+4]))
		end := i + 2 + n
		if n < 2 || end > len(raw) {
			return nil, false
		}
		if marker == 0xE2 && bytes.HasPrefix(raw[i+4:end], []byte("ICC_PROFILE\x00")) {
			found = true
		} else {
			out = append(out, raw[i:end]...)
		}
		i = end
	}
	if !found {
		return nil, false
	}
	return append(out, raw[i:]...), true
}
