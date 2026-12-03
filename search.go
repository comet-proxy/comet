package main

// Web search (COMET_WEB_SEARCH, default off).
//
// Gemini endpoint: Copilot has no googleSearch tool, so a request that asks
// for googleSearch gets an ordinary function web_search(query) instead. When
// the model calls it, comet runs the search through Copilot's own Responses
// API (model COMET_SEARCH_MODEL with the web_search tool), adds the call and
// the result to the conversation and asks the model again, up to
// COMET_SEARCH_MAX_ROUNDS times. The client sees one answer: text from every
// round, never the hidden call, plus groundingMetadata listing the queries and
// sources. Usage is the sum of all rounds; the search model's tokens are added
// to the prompt count.
//
// Codex: POST /v1/alpha/search (newer Codex clients search through it) is
// answered with the same search.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const searchFuncDescription = "Search the web for up-to-date information. Call it when the answer depends on current events, recent data, prices, schedules, or facts you are not certain about. Returns a summary with source URLs. One well-phrased query is usually enough; search again only if the first result is clearly insufficient."

const searchSchema = `{"type":"object","properties":{"query":{"type":"string","description":"The search query."}},"required":["query"]}`

const searchMaxCallsPerRound = 4

type searchSource struct {
	Title string `json:"title,omitempty"`
	URL   string `json:"url"`
}

type searchResult struct {
	Summary string
	Sources []searchSource
	Tokens  int64
}

// searchRound is a model turn that ended in web_search calls only.
type searchRound struct {
	text  []byte // assistant content, escaped interior
	sig   []byte // reasoning_opaque literal (quoted) or nil
	calls []gemCallAcc
}

func newBodyBuf(b []byte) *bodyBuf {
	bb := &bodyBuf{b: b}
	bb.refs.Store(1)
	return bb
}

// webSearch runs one search through Copilot's Responses API.
func (s *server) webSearch(ctx context.Context, prompt, contextSize string, sess uint64) (*searchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
	defer cancel()
	tool := map[string]any{"type": "web_search"}
	if contextSize != "" {
		tool["search_context_size"] = contextSize
	}
	req := map[string]any{"model": s.cfg.SearchModel, "input": prompt, "tools": []any{tool}, "store": false}
	if s.cfg.SearchEffort != "" {
		req["reasoning"] = map[string]any{"effort": s.cfg.SearchEffort}
	}
	body, _ := json.Marshal(req)
	ri := &reqInfo{ep: epResponses, model: s.cfg.SearchModel, upModel: s.cfg.SearchModel, initiator: "agent", sess: sess, requestID: newUUID()}
	cands := s.pool.pick(sess, ri.upModel, s.cfg.MaxTries)
	if len(cands) == 0 {
		return nil, errors.New("no Copilot account available for " + ri.upModel)
	}
	var lastErr error
	for _, a := range cands {
		bb := newBodyBuf(body)
		resp, rcancel, err := s.attempt(ctx, a, ri, bb, nil, false)
		bb.release()
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		rcancel()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		if resp.StatusCode == 200 {
			return parseSearchResponse(b)
		}
		lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(bytes.TrimSpace(b), 200))
		s.coolAfter(a, resp, ri.upModel)
		if resp.StatusCode < 500 && resp.StatusCode != 429 && resp.StatusCode != 401 && resp.StatusCode != 402 && resp.StatusCode != 403 {
			break // the request itself is wrong
		}
	}
	return nil, lastErr
}

// coolAfter applies the account loop's cooldowns for a failed side request.
func (s *server) coolAfter(a *account, resp *http.Response, model string) {
	now := s.pool.now()
	switch st := resp.StatusCode; {
	case st == 401:
		a.dropCred()
		if a.kind == credOAuth {
			return // the next use re-exchanges; a failed exchange cools it there
		}
		a.cool(now, 30*time.Minute, "upstream 401", "")
	case st == 402:
		a.cool(now, s.cfg.Cool402, "quota exhausted (402)", model)
	case st == 403:
		a.cool(now, 30*time.Minute, "upstream 403", model)
	case st == 429:
		a.cool(now, retryAfter(resp.Header, now), "rate limited (429)", "")
	case st >= 500:
		a.cool(now, 15*time.Second, "upstream "+strconv.Itoa(st), "")
	}
}

func parseSearchResponse(b []byte) (*searchResult, error) {
	var out struct {
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Text        string `json:"text"`
				Annotations []struct {
					Type  string `json:"type"`
					URL   string `json:"url"`
					Title string `json:"title"`
				} `json:"annotations"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
			TotalTokens  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	res := &searchResult{Tokens: out.Usage.TotalTokens}
	if res.Tokens == 0 {
		res.Tokens = out.Usage.InputTokens + out.Usage.OutputTokens
	}
	seen := map[string]bool{}
	var text strings.Builder
	for _, o := range out.Output {
		if o.Type != "message" {
			continue
		}
		for _, c := range o.Content {
			text.WriteString(c.Text)
			for _, a := range c.Annotations {
				if a.Type == "url_citation" && a.URL != "" && !seen[a.URL] && len(res.Sources) < 10 {
					seen[a.URL] = true
					res.Sources = append(res.Sources, searchSource{Title: a.Title, URL: a.URL})
				}
			}
		}
	}
	res.Summary = strings.TrimSpace(text.String())
	if res.Summary == "" {
		return nil, errors.New("empty search result")
	}
	return res, nil
}

func searchPrompt(query string) string {
	return "Search the web and report the most relevant, up-to-date findings for the query below. " +
		"Be concise and factual: include key numbers, dates and names, and cite sources. Do not speculate beyond the sources. " +
		"Keep the answer under 200 words.\n\nQuery: " + query
}

// --- Gemini search session ---

type searchSession struct {
	s       *server
	sess    uint64
	mu      sync.Mutex
	queries []string
	sources []searchSource
	tokens  int64
	calls   int
}

type searchOutcome struct {
	id      string
	content string // JSON text for the tool message
}

// run executes one round's calls concurrently.
func (ss *searchSession) run(ctx context.Context, calls []gemCallAcc, last bool) []searchOutcome {
	out := make([]searchOutcome, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		id := c.id
		if id == "" {
			id = randCallID()
		}
		out[i].id = id
		var args struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(validArgs(c.args), &args)
		q := strings.TrimSpace(args.Query)
		wg.Add(1)
		go func(i int, q string) {
			defer wg.Done()
			r := map[string]any{"query": q}
			switch {
			case q == "":
				r["error"] = "empty query"
			case i >= searchMaxCallsPerRound:
				r["error"] = "too many searches at once; use the results you have"
			default:
				ss.s.stats.searchCalls.Add(1)
				start := time.Now()
				res, err := ss.s.webSearch(ctx, searchPrompt(q), ss.s.cfg.SearchContext, ss.sess)
				if err != nil {
					ss.s.stats.searchErrors.Add(1)
					logEvent("web search failed", "err", err.Error())
					r["error"] = "search temporarily unavailable; answer from your own knowledge and say the information may be outdated"
				} else {
					logEvent("web search", "ms", strconv.FormatInt(time.Since(start).Milliseconds(), 10), "sources", strconv.Itoa(len(res.Sources)), "tokens", strconv.FormatInt(res.Tokens, 10))
					r["summary"], r["sources"] = res.Summary, res.Sources
					ss.mu.Lock()
					ss.queries = append(ss.queries, q)
					ss.sources = append(ss.sources, res.Sources...)
					ss.tokens += res.Tokens
					ss.mu.Unlock()
				}
			}
			if last {
				r["note"] = "Search limit reached. Do not call the search function again; answer now with the information you have."
			}
			b, _ := json.Marshal(r)
			out[i].content = string(b)
		}(i, q)
	}
	wg.Wait()
	ss.calls += len(calls)
	return out
}

// grounding renders `"groundingMetadata":{...}` for the final candidate, nil if no search succeeded.
func (ss *searchSession) grounding() []byte {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if len(ss.queries) == 0 {
		return nil
	}
	type web struct {
		URI   string `json:"uri"`
		Title string `json:"title,omitempty"`
	}
	chunks := []map[string]web{}
	seen := map[string]bool{}
	for _, src := range ss.sources {
		if !seen[src.URL] {
			seen[src.URL] = true
			chunks = append(chunks, map[string]web{"web": {URI: src.URL, Title: src.Title}})
		}
	}
	g, _ := json.Marshal(map[string]any{"webSearchQueries": ss.queries, "groundingChunks": chunks})
	return append([]byte(`"groundingMetadata":`), g...)
}

// appendSearchTurn inserts the assistant call turn and the tool results
// into the translated body at msgsEnd; returns the new body and msgsEnd.
func appendSearchTurn(body []byte, msgsEnd int, name string, rd *searchRound, res []searchOutcome) ([]byte, int) {
	var m []byte
	m = append(m, `,{"role":"assistant","content":`...)
	if len(rd.text) > 0 {
		m = append(m, '"')
		m = append(m, rd.text...)
		m = append(m, '"')
	} else {
		m = append(m, "null"...)
	}
	m = append(m, `,"tool_calls":[`...)
	for i, c := range rd.calls {
		if i > 0 {
			m = append(m, ',')
		}
		m = append(m, `{"id":`...)
		m = append(m, quoteJSON(res[i].id)...)
		m = append(m, `,"type":"function","function":{"name":`...)
		m = append(m, quoteJSON(name)...)
		m = append(m, `,"arguments":`...)
		m = append(m, quoteJSON(string(validArgs(c.args)))...)
		m = append(m, "}}"...)
	}
	m = append(m, ']')
	if len(rd.sig) > 0 {
		m = append(m, `,"reasoning_opaque":`...)
		m = append(m, rd.sig...)
	}
	m = append(m, '}')
	for _, r := range res {
		m = append(m, `,{"role":"tool","tool_call_id":`...)
		m = append(m, quoteJSON(r.id)...)
		m = append(m, `,"content":`...)
		m = append(m, quoteJSON(r.content)...)
		m = append(m, '}')
	}
	out := make([]byte, 0, len(body)+len(m))
	out = append(out, body[:msgsEnd]...)
	out = append(out, m...)
	out = append(out, body[msgsEnd:]...)
	return out, msgsEnd + len(m)
}

// --- Codex /v1/alpha/search ---

func isAlphaSearchPath(p string) bool {
	return p == "/alpha/search" || strings.HasSuffix(p, "/codex/alpha/search")
}

func (s *server) serveAlphaSearch(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	le := logEntry{ep: "alpha_search", id: newUUID(), model: s.cfg.SearchModel}
	defer func() {
		le.dur = time.Since(start)
		s.logAccess(&le)
	}()
	fail := func(st int, msg string) {
		le.status, le.err = st, msg
		writeJSON(w, st, []byte(`{"error":{"message":`+string(quoteJSON(msg))+`,"type":"invalid_request_error"}}`))
	}
	if r.Method != http.MethodPost {
		fail(405, "method not allowed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil || len(body) > 1<<20 {
		fail(400, "cannot read request body")
		return
	}
	le.in = int64(len(body))
	var req struct {
		ID       string `json:"id"`
		Settings struct {
			SearchContextSize string `json:"search_context_size"`
		} `json:"settings"`
	}
	if json.Unmarshal(body, &req) != nil {
		fail(400, "request body is not JSON")
		return
	}
	size := strings.TrimSpace(req.Settings.SearchContextSize)
	if size == "" {
		size = s.cfg.SearchContext
	}
	sess := hashStr("alpha:" + req.ID)
	if req.ID == "" {
		sess = hashStr(le.id)
	}
	s.stats.alphaSearches.Add(1)
	res, err := s.webSearch(r.Context(), alphaSearchPrompt(body), size, sess)
	if err != nil {
		s.stats.searchErrors.Add(1)
		fail(502, "web search failed: "+err.Error())
		return
	}
	out := map[string]any{"output": res.Summary}
	if len(res.Sources) > 0 {
		results := make([]map[string]any, 0, len(res.Sources))
		for i, src := range res.Sources {
			item := map[string]any{"type": "text_result", "ref_id": "turn0search" + strconv.Itoa(i), "url": src.URL}
			if src.Title != "" {
				item["title"] = src.Title
			}
			results = append(results, item)
		}
		out["results"] = results
	}
	b, _ := json.Marshal(out)
	le.status, le.out, le.outTok = 200, int64(len(b)), res.Tokens
	writeJSON(w, 200, b)
}

// alphaSearchPrompt hands the commands, settings and input to the search model (each truncated).
func alphaSearchPrompt(body []byte) string {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(body, &m)
	var b strings.Builder
	b.WriteString("Execute the web search commands below and report the most relevant, up-to-date findings. ")
	b.WriteString("Be concise and factual: include titles, URLs, key numbers, dates and direct answers, and cite sources. ")
	b.WriteString("Do not speculate beyond the sources.\n")
	for _, k := range []string{"commands", "settings", "input"} {
		v := string(bytes.TrimSpace(m[k]))
		if v == "" || v == "null" || v == "{}" || v == "[]" {
			continue
		}
		if len(v) > 8000 {
			v = v[:8000] + "…"
		}
		fmt.Fprintf(&b, "\n%s:\n%s\n", k, v)
	}
	return b.String()
}

// serveGeminiSearch serves a Gemini request whose tools include the emulated
// search: it relays each round through one gemStream and, while the model
// only calls web_search, searches and asks again. It owns bb.
func (s *server) serveGeminiSearch(w http.ResponseWriter, r *http.Request, resp *http.Response, cancel context.CancelFunc, ri *reqInfo, le *logEntry, start time.Time, a *account, bb *bodyBuf) {
	ctx := r.Context()
	defer func() { bb.release() }()
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	g := ri.gem
	clientStream := g.action == gemStreamGenerate
	array := clientStream && !g.sse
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
	f := newGemStream(g, array, ri.upModel, ri.requestID)
	f.collect = !clientStream
	var st *streamState
	if clientStream {
		w.WriteHeader(200)
		st = &streamState{w: w, rc: http.NewResponseController(w), boundary: true, ping: geminiPingSSE}
		if array {
			st.ping = []byte("\n\n")
		}
		_ = st.rc.Flush()
	}
	ss := &searchSession{s: s, sess: ri.sess}
	var collected []byte
	for round := 1; ; round++ {
		f.searchOK = round <= s.cfg.SearchRounds
		var err error
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			// not a stream although one was asked for: convert as one JSON response
			body, _ := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBody))
			conv, _, ok := gemConvertJSON(nil, body, g, ri.upModel, ri.requestID)
			if !ok {
				f.fail(502, "cannot parse upstream response")
				conv = f.out
			}
			resp.Body.Close()
			cancel()
			if clientStream {
				var out []byte
				switch {
				case !ok: // fail framed the error event; close ends an array
					f.close()
					out = f.out
				case !array:
					out = append(append([]byte("data: "), conv...), "\n\n"...)
				case f.events == 0:
					out = append(append([]byte("["), conv...), ']')
				default: // later round: the array is already open
					out = append(append([]byte(","), conv...), ']')
				}
				_ = st.write(out, true)
			} else {
				collected = conv
			}
			break
		}
		if clientStream {
			err = s.relay(st, resp.Body, true, cancel, f)
		} else {
			var out []byte
			out, err = s.drainFilter(resp.Body, cancel, f)
			collected = append(collected, out...)
		}
		resp.Body.Close()
		cancel()
		if err != nil {
			le.err = err.Error()
			if errors.Is(err, context.Canceled) {
				le.err = "client canceled mid-stream"
			}
		}
		rd := f.takeRound()
		if rd == nil || ctx.Err() != nil {
			break
		}
		// search, then ask again
		var results []searchOutcome
		work := func() {
			results = ss.run(ctx, rd.calls, round == s.cfg.SearchRounds)
		}
		if clientStream {
			s.withPings(st, work)
		} else {
			work()
		}
		le.searches += len(rd.calls)
		f.grounding = ss.grounding()
		nb, end := appendSearchTurn(bb.b, g.msgsEnd, g.searchName, rd, results)
		nbb := newBodyBuf(nb)
		bb.release()
		bb = nbb
		g.msgsEnd = end
		ri.initiator = "agent"
		ss.mu.Lock()
		extra := ss.tokens
		ss.tokens = 0
		ss.mu.Unlock()
		f.nextRound(extra)
		var next *http.Response
		var ferr error
		fetch := func() { next, cancel, ferr = s.followUp(ctx, a, ri, bb, r.Header, le) }
		if clientStream {
			s.withPings(st, fetch)
		} else {
			fetch()
		}
		if ferr != nil {
			le.err = ferr.Error()
			f.fail(502, "follow-up request after web search failed: "+ferr.Error())
			if clientStream {
				_ = st.write(f.out, true)
			} else {
				collected = append(collected[:0], f.out...)
			}
			break
		}
		resp = next
	}
	u := f.total()
	if u.ok {
		le.inTok, le.outTok = u.prompt, u.completion
	}
	if clientStream {
		le.out = st.written
		s.stats.streamBytes.Add(uint64(st.written))
		return
	}
	status := 200
	if f.failStatus != 0 {
		status, _ = geminiStatus(f.failStatus)
		le.status = status
	}
	h.Set("Content-Length", strconv.Itoa(len(collected)))
	w.WriteHeader(status)
	n, _ := w.Write(collected)
	le.out = int64(n)
}

// drainFilter reads a whole upstream stream through f (no client writes),
// cancelling after the idle timeout.
func (s *server) drainFilter(body io.Reader, cancel context.CancelFunc, f *gemStream) ([]byte, error) {
	var idle atomic.Bool
	var timer *time.Timer
	if s.cfg.IdleTimeout > 0 {
		timer = time.AfterFunc(s.cfg.IdleTimeout, func() { idle.Store(true); cancel() })
		defer timer.Stop()
	}
	bp := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)
	var out []byte
	for {
		n, rerr := body.Read(*bp)
		if timer != nil {
			timer.Reset(s.cfg.IdleTimeout)
		}
		if n > 0 {
			out = append(out, f.feed((*bp)[:n])...)
		}
		if rerr != nil {
			var err error
			switch {
			case errors.Is(rerr, io.EOF):
			case idle.Load():
				err = errIdle
			default:
				err = rerr
			}
			out = append(out, f.flush(err)...)
			return out, err
		}
	}
}

// withPings runs fn while keeping the client stream alive.
func (s *server) withPings(st *streamState, fn func()) {
	period := s.cfg.Keepalive
	if period <= 0 {
		fn()
		return
	}
	period = min(period, 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			st.mu.Lock()
			ok := st.boundary
			st.mu.Unlock()
			if ok {
				_ = st.write(st.ping, true)
			}
		}
	}
}

// followUp sends the next round, preferring the account that served the
// conversation so far (its reasoning signatures stay valid).
func (s *server) followUp(ctx context.Context, first *account, ri *reqInfo, bb *bodyBuf, in http.Header, le *logEntry) (*http.Response, context.CancelFunc, error) {
	cands := []*account{first}
	for _, a := range s.pool.pick(ri.sess, ri.upModel, s.cfg.MaxTries) {
		if a != first {
			cands = append(cands, a)
		}
	}
	if len(cands) > s.cfg.MaxTries {
		cands = cands[:s.cfg.MaxTries]
	}
	var lastErr error
	for _, a := range cands {
		if a != first && !a.available(s.pool.now(), ri.upModel) {
			continue
		}
		le.tries++
		resp, cancel, err := s.attempt(ctx, a, ri, bb, in, false)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, nil, err
			}
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, cancel, nil
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(bytes.TrimSpace(b), 200))
		s.coolAfter(a, resp, ri.upModel)
		if resp.StatusCode < 500 && resp.StatusCode != 429 && resp.StatusCode != 401 && resp.StatusCode != 402 && resp.StatusCode != 403 {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no Copilot account available")
	}
	return nil, nil, lastErr
}
