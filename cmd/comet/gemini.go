package main

// Gemini API entry points (DESIGN.md 11.2, 11.4, 11.10, 11.12).

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// routeGemini handles /v1beta/models..., /v1/models/{m}:action (seen here as
// /models/...). Returns false when the path is not a Gemini path.
func (s *server) routeGemini(w http.ResponseWriter, r *http.Request, path string) bool {
	rest := path
	switch {
	case strings.HasPrefix(rest, "/v1beta/"):
		rest = rest[len("/v1beta"):]
	case strings.HasPrefix(rest, "/models/"):
	default:
		return false
	}
	if rest == "/models" || rest == "/models/" {
		if r.Method != http.MethodGet {
			s.writeError(w, epGemini, 405, "", "method not allowed")
			return true
		}
		ca, ok := s.admit(w, r, epGemini)
		if !ok {
			return true
		}
		s.serveGeminiModels(w, ca, "")
		return true
	}
	if !strings.HasPrefix(rest, "/models/") {
		return false
	}
	name := rest[len("/models/"):]
	model, action, hasAction := strings.Cut(name, ":")
	model = strings.TrimPrefix(model, "models/")
	if !hasAction && !strings.HasPrefix(path, "/v1beta/") && !hasGeminiCreds(r) {
		// GET /v1/models/{id} from an OpenAI client: OpenAI's shape
		if r.Method != http.MethodGet {
			s.writeError(w, epChat, 405, "invalid_request_error", "method not allowed")
			return true
		}
		ca, ok := s.admit(w, r, epChat)
		if !ok {
			return true
		}
		s.serveModel(w, ca, model)
		return true
	}
	ca, ok := s.admit(w, r, epGemini)
	if !ok {
		return true
	}
	if !hasAction {
		if r.Method != http.MethodGet {
			s.writeError(w, epGemini, 405, "", "method not allowed")
			return true
		}
		s.serveGeminiModels(w, ca, model)
		return true
	}
	var act gemAction
	switch action {
	case "generateContent":
		act = gemGenerate
	case "streamGenerateContent":
		act = gemStreamGenerate
	case "countTokens":
		act = gemCount
	default:
		s.writeError(w, epGemini, 404, "", "method "+action+" is not supported by comet")
		return true
	}
	if r.Method != http.MethodPost {
		s.writeError(w, epGemini, 405, "", "method not allowed")
		return true
	}
	if model == "" {
		s.writeError(w, epGemini, 400, "", "missing model")
		return true
	}
	gep := epGemini
	if act == gemCount {
		gep = epGeminiCount // counted and logged as handleGeminiCount does
	}
	if ca, ok = s.enter(w, r, ca, gep, false); !ok {
		return true
	}
	defer s.leave(ca)
	if act == gemCount {
		s.handleGeminiCount(w, r) // an estimate: needs no account
		return true
	}
	s.handleGemini(w, r, ca, model, act, queryHas(r.URL.RawQuery, "alt", "sse"))
	return true
}

// queryParam extracts one query parameter without parsing the whole query.
func queryParam(raw, key string) string {
	for raw != "" {
		var kv string
		kv, raw, _ = strings.Cut(raw, "&")
		k, v, _ := strings.Cut(kv, "=")
		if k != key {
			continue
		}
		if strings.ContainsAny(v, "%+") {
			if d, err := url.QueryUnescape(v); err == nil {
				return d
			}
		}
		return v
	}
	return ""
}

func queryHas(raw, key, val string) bool { return queryParam(raw, key) == val }

func (s *server) handleGemini(w http.ResponseWriter, r *http.Request, ca *clientAcct, model string, act gemAction, sse bool) {
	start := time.Now()
	ctx := r.Context()
	le := logEntry{ep: epGemini.String()}
	defer func() {
		le.dur = time.Since(start)
		s.stats.observe(epGemini, &le)
		s.logAccess(&le)
	}()
	fail := func(status int, msg string) {
		le.status = status
		s.writeError(w, epGemini, status, "", msg)
	}
	// Room for the translated copy. With a known length it is taken before the
	// body, so no request holds one reservation while waiting for another.
	var extra int64
	if n := r.ContentLength; n > 0 && n <= s.cfg.MaxBody {
		if err := s.bud.acquire(ctx, n, 5*time.Second); err != nil {
			w.Header().Set("Retry-After", "5")
			fail(503, "server busy, retry later")
			return
		}
		extra = n
	}
	bb, err := s.readRequest(ctx, w, r)
	if err != nil {
		s.bud.release(extra)
		extra = 0
		switch {
		case errors.Is(err, errTooLarge):
			fail(413, "request body too large")
		case errors.Is(err, errBudget):
			w.Header().Set("Retry-After", "5")
			fail(503, "server busy, retry later")
		default:
			fail(400, "cannot read request body")
		}
		return
	}
	held := true
	defer func() {
		if held {
			bb.release()
		}
		s.bud.release(extra) // whatever is still held of the translation reservation
	}()
	le.in = int64(len(bb.b))
	ri := &reqInfo{ep: epGemini, model: model, stream: act == gemStreamGenerate, requestID: r.Header.Get("X-Request-Id"), acct: ca}
	if ri.requestID == "" {
		ri.requestID = newUUID()
	}
	le.id, le.model, le.stream = ri.requestID, model, ri.stream
	ri.upModel = s.models.resolve(model, ri.acct.cat.has())
	le.upModel = ri.upModel
	if mask, known := ri.acct.cat.lookup(ri.upModel); known && mask != 0 && mask&bitChat == 0 {
		fail(400, "model \""+ri.upModel+"\" is only served via "+describeMask(mask)+
			" on Copilot; the Gemini-compatible endpoint requires /chat/completions support")
		return
	}

	// the top level and the limits on what translating builds (DESIGN 11.13),
	// before any work on the body
	g, gerr := readGemini(bb.b)
	if gerr != nil {
		fail(gerr.status, gerr.msg)
		return
	}

	if eb := s.precheckContext(&ri.acct.cat, epGemini, ri.upModel, bb.b); eb != nil {
		le.status, le.err = 400, "context check: prompt over limit"
		writeJSON(w, 400, eb)
		return
	}

	// chunked body: reserve room for the translated copy now
	if extra == 0 {
		if err := s.bud.acquire(ctx, int64(len(bb.b)), 5*time.Second); err != nil {
			w.Header().Set("Retry-After", "5")
			fail(503, "server busy, retry later")
			return
		}
		extra = int64(len(bb.b))
	}
	opts := gemOpts{clientModel: model, upModel: ri.upModel, stream: ri.stream, stripParts: s.cfg.StripParts, search: s.cfg.WebSearch, keepToolURLs: !s.cfg.ToolResultImages}
	if len(s.converters()) > 0 {
		opts.attach = s
	}
	opts.media = s.prepareMedia(ctx, bb.b)
	dst := getBuf(len(bb.b) + len(bb.b)/8 + 4096)
	out, res, gerr := g.translate(dst, opts)
	if gerr != nil {
		s.bud.release(extra)
		extra = 0
		putBuf(dst)
		fail(gerr.status, gerr.msg)
		return
	}
	if int64(len(out)) > 2*s.cfg.MaxBody {
		s.bud.release(extra)
		extra = 0
		fail(413, "translated request too large")
		return
	}
	if cap(out) != cap(dst) {
		putBuf(dst)
	}
	bb.replace(out)
	s.bud.release(extra)
	extra = 0

	res.g.action, res.g.sse = act, sse
	ri.gem = &res.g
	if res.g.searchName != "" {
		ri.stream = true // search rounds always stream upstream
	}
	ri.initiator, ri.vision, ri.sess = res.initiator, res.vision, res.sess
	if h := r.Header.Get("X-Session-Id"); h != "" {
		ri.sess = hashStr(h)
	}
	if es := s.fitImages(ctx, epChat, bb.b); es != nil {
		// The translated body has no reader yet; the only offset into it kept
		// past here is msgsEnd (search rounds append there), and the images
		// lie in front of it: it moves by what the edits before it changed
		// (their spans are offsets into the body before the edits, so they
		// are compared with the old msgsEnd). Without headroom, compaction
		// works when no edit grows the body before others have cut as much;
		// otherwise apply copies.
		bb.apply(es, false)
		end := res.g.msgsEnd
		for _, e := range es {
			if e.end <= end {
				res.g.msgsEnd += len(e.rep) - (e.end - e.start)
			}
		}
	}
	// the limit the translator wrote: no second scan of the translated body for it
	le.init, le.upIn, le.maxOut = ri.initiator, int64(len(bb.b)), res.maxOut
	held = false
	s.dispatch(w, r, ri, bb, &le, start)
}

// serveGemini writes a successful upstream response in Gemini form. cont is
// the stream's continuation state (nil: off), bb the body it holds for it
// (nil: none), released here.
func (s *server) serveGemini(w http.ResponseWriter, r *http.Request, resp *http.Response, cancel func(), ri *reqInfo, le *logEntry, start time.Time, a *account, cont *streamCont, bb *bodyBuf) {
	if bb != nil {
		n := int64(len(bb.b))
		defer func() {
			bb.release()
			s.contHeld.Add(-n)
		}()
	}
	defer cancel()
	defer resp.Body.Close()
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	g := ri.gem
	clientStream := g.action == gemStreamGenerate
	array := clientStream && !g.sse
	upSSE := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	h := w.Header()
	copyResponseHeaders(h, resp.Header, clientStream)
	h.Del("Content-Length")
	if clientStream && !array {
		h.Set("Content-Type", "text/event-stream")
	} else {
		h.Set("Content-Type", "application/json")
	}
	le.status = 200
	le.ttfb = time.Since(start)

	if upSSE && clientStream {
		w.WriteHeader(200)
		st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true}
		if array {
			st.ping = []byte("\n\n")
		} else {
			st.ping = geminiPingSSE
		}
		_ = st.rc.Flush()
		f := newGemStream(g, array, ri.upModel, ri.requestID)
		if cont != nil {
			f.cont, f.stopUp = cont, cancel
			if bb != nil {
				cont.prompt = func() int64 { return int64(estimateTokensLow(bb.b)) }
			}
		}
		err := s.relay(st, resp.Body, true, cancel, f)
		if f.state == gsBreak {
			resp.Body.Close()
			cancel()
			err = s.continueGemini(r, st, f, ri, le, a, bb, err)
		}
		if cont != nil {
			le.cont = strings.Join(cont.events, ",")
		}
		le.out = st.written
		s.stats.streamBytes.Add(uint64(st.written))
		le.setGemUsage(f.usage)
		le.finish = f.finish
		if err != nil {
			le.err = err.Error()
		}
		return
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBody+1))
	if err != nil || int64(len(body)) > s.cfg.MaxBody {
		le.status = 502
		s.writeError(w, epGemini, 502, "", "cannot read upstream response")
		return
	}
	var conv []byte
	var u gemUsage
	ok := false
	if upSSE {
		// upstream streamed although we asked for JSON: transcode and keep the last full chunk set
		f := newGemStream(g, true, ri.upModel, ri.requestID)
		conv = append(conv, f.feed(body)...)
		conv = append(conv, f.flush(nil)...)
		u, ok = f.usage, true
		le.finish = f.finish
	} else {
		conv, u, ok = gemConvertJSON(nil, body, g, ri.upModel, ri.requestID)
		le.finish = mapFinish(lastStrAfter(body[max(0, len(body)-2048):], "finish_reason"))
	}
	if !ok {
		le.status = 502
		s.writeError(w, epGemini, 502, "", "cannot parse upstream response")
		return
	}
	le.setGemUsage(u)
	var out []byte
	switch {
	case upSSE:
		out = conv // already a JSON array
	case !clientStream:
		out = conv
	case array:
		out = append(append(append(out, '['), conv...), ']')
	default:
		out = append(append(append(out, "data: "...), conv...), "\n\n"...)
	}
	h.Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(200)
	n, _ := w.Write(out)
	le.out = int64(n)
}

var geminiPingSSE = []byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"\"}]},\"index\":0}]}\n\n")

// geminiStatus maps an HTTP status to the status Gemini clients see.
func geminiStatus(code int) (int, string) {
	switch code {
	case 400, 413:
		return code, "INVALID_ARGUMENT"
	case 422:
		return 400, "INVALID_ARGUMENT"
	case 401:
		return 401, "UNAUTHENTICATED"
	case 402:
		return 429, "RESOURCE_EXHAUSTED"
	case 403:
		return 403, "PERMISSION_DENIED"
	case 404:
		return 404, "NOT_FOUND"
	case 405, 501:
		return code, "UNIMPLEMENTED"
	case 408, 504:
		return code, "DEADLINE_EXCEEDED"
	case 429:
		return 429, "RESOURCE_EXHAUSTED"
	case 499:
		return 499, "CANCELLED"
	case 502, 503:
		return code, "UNAVAILABLE"
	}
	if code >= 500 {
		return code, "INTERNAL"
	}
	return code, "INVALID_ARGUMENT"
}

func appendGeminiError(dst []byte, code int, msg string) []byte {
	out, status := geminiStatus(code)
	dst = append(dst, `{"error":{"code":`...)
	dst = strconv.AppendInt(dst, int64(out), 10)
	dst = append(dst, `,"message":`...)
	dst = append(dst, quoteJSON(msg)...)
	dst = append(dst, `,"status":"`...)
	dst = append(dst, status...)
	return append(dst, `"}}`...)
}

// writeGeminiFailure rewrites an upstream error into Gemini's shape.
// bodyscan: bounded: an upstream error body, at most 64 KiB
func (s *server) writeGeminiFailure(w http.ResponseWriter, f *failure) {
	msg := ""
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(f.body, &e) == nil && len(e.Error) > 0 {
		var em struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(e.Error, &em) == nil && em.Message != "" {
			msg = em.Message
		} else {
			var es string
			if json.Unmarshal(e.Error, &es) == nil {
				msg = es
			}
		}
	}
	if msg == "" {
		msg = clip(bytes.TrimSpace(f.body), 500)
	}
	if msg == "" {
		msg = http.StatusText(f.status)
	}
	if f.status == 402 {
		msg = "Copilot premium quota exhausted: " + msg
	}
	copyResponseHeaders(w.Header(), f.header, false)
	w.Header().Del("Content-Length")
	code, _ := geminiStatus(f.status)
	b := appendGeminiError(nil, f.status, msg)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

// --- model list ---

type gemModels struct {
	list []byte
	byID map[string][]byte // each row is a slice of list
}

var noGemModels = &gemModels{list: []byte(`{"models":[]}`), byID: map[string][]byte{}}

// geminiModels converts the catalog's list once per distinct list: the
// result is kept with the shared catData, so every account with that list
// uses it.
// bodyscan: bounded: the model catalog, not a request
func geminiModels(cat *catalog) *gemModels {
	d := cat.data.Load()
	if d == nil {
		return noGemModels
	}
	if c := d.gem.Load(); c != nil {
		return c
	}
	var doc struct {
		Data []struct {
			ID           string   `json:"id"`
			Name         string   `json:"name"`
			Version      string   `json:"version"`
			Endpoints    []string `json:"supported_endpoints"`
			Capabilities struct {
				Type   string `json:"type"`
				Limits struct {
					Prompt int64 `json:"max_prompt_tokens"`
					Output int64 `json:"max_output_tokens"`
				} `json:"limits"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	_ = json.Unmarshal(d.body, &doc)
	type rowAt struct { // a row's place in list (not the package's span type)
		id         string
		start, end int
	}
	spans := make([]rowAt, 0, len(doc.Data))
	list := []byte(`{"models":[`)
	for _, m := range doc.Data {
		// only models the chat translation can serve: declared chat endpoint,
		// or (no endpoint list) a chat-type model
		if len(m.Endpoints) > 0 {
			if endpointMask(m.Endpoints)&bitChat == 0 {
				continue
			}
		} else if m.Capabilities.Type != "" && m.Capabilities.Type != "chat" {
			continue
		}
		if len(spans) > 0 {
			list = append(list, ',')
		}
		start := len(list)
		row := append(list, `{"name":`...)
		row = append(row, quoteJSON("models/"+m.ID)...)
		row = append(row, `,"baseModelId":`...)
		row = append(row, quoteJSON(m.ID)...)
		v := m.Version
		if v == "" {
			v = m.ID
		}
		row = append(row, `,"version":`...)
		row = append(row, quoteJSON(v)...)
		dn := m.Name
		if dn == "" {
			dn = m.ID
		}
		row = append(row, `,"displayName":`...)
		row = append(row, quoteJSON(dn)...)
		if l := m.Capabilities.Limits.Prompt; l > 0 {
			row = append(row, `,"inputTokenLimit":`...)
			row = strconv.AppendInt(row, l, 10)
		}
		if l := m.Capabilities.Limits.Output; l > 0 {
			row = append(row, `,"outputTokenLimit":`...)
			row = strconv.AppendInt(row, l, 10)
		}
		row = append(row, `,"supportedGenerationMethods":["generateContent","streamGenerateContent","countTokens"]}`...)
		list = row
		spans = append(spans, rowAt{m.ID, start, len(list)})
	}
	list = append(list, "]}"...)
	// one exactly sized copy, shared by the list and its rows
	c := &gemModels{list: append(make([]byte, 0, len(list)), list...), byID: make(map[string][]byte, len(spans))}
	for _, sp := range spans {
		c.byID[sp.id] = c.list[sp.start:sp.end:sp.end]
	}
	if !d.gem.CompareAndSwap(nil, c) {
		return d.gem.Load() // another request converted it first
	}
	return c
}

func (s *server) serveGeminiModels(w http.ResponseWriter, ca *clientAcct, single string) {
	cat := &ca.cat
	c := geminiModels(cat)
	body := c.list
	if single != "" {
		row, ok := c.byID[single]
		if !ok {
			if up := s.models.resolve(single, cat.has()); up != single {
				row, ok = c.byID[up]
			}
		}
		if !ok {
			s.writeError(w, epGemini, 404, "", "model "+single+" not found")
			return
		}
		body = row
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

func (s *server) handleGeminiCount(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	le := logEntry{ep: epGeminiCount.String(), id: newUUID()}
	defer func() {
		le.dur = time.Since(start)
		s.stats.observe(epGeminiCount, &le)
		s.logAccess(&le)
	}()
	bb, err := s.readRequest(r.Context(), w, r)
	if err != nil {
		le.status = s.writeReadError(w, epGeminiCount, err) // typ is ignored for Gemini
		return
	}
	defer bb.release()
	le.in = int64(len(bb.b))
	n := estimateGeminiTokens(bb.b)
	le.status, le.inTok = 200, int64(n)
	body := []byte(`{"totalTokens":` + strconv.Itoa(n) + `}`)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}
