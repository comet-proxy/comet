package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// counterVec is a tiny labelled counter.
type counterVec struct {
	mu sync.Mutex
	m  map[string]uint64
}

func (c *counterVec) add(label string) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]uint64{}
	}
	c.m[label]++
	c.mu.Unlock()
}

func (c *counterVec) snapshot() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint64, len(c.m))
	for k, v := range c.m {
		out[k] = v
	}
	return out
}

type stats struct {
	inflight     atomic.Int64
	noAccount    atomic.Uint64
	streamBytes  atomic.Uint64
	requests     counterVec // "endpoint status"
	attempts     counterVec // result
	tokenRefresh counterVec
	retries      atomic.Uint64

	contextErrors   atomic.Uint64 // upstream over-limit errors rewritten
	contextRejected atomic.Uint64 // COMET_CONTEXT_CHECK rejections
	docxConverted   atomic.Uint64
	docxFailed      atomic.Uint64
	earlyCommits    atomic.Uint64 // streams whose headers comet sent before upstream\'s
	imagesShrunk    atomic.Uint64
	imagesTrimmed   atomic.Uint64
	imagesCleaned   atomic.Uint64 // corrupt images dropped or ICC profiles stripped
	imageRetries    atomic.Uint64 // requests resent after cleaning
	videoConverted  atomic.Uint64
	videoFailed     atomic.Uint64
	urlsFetched     atomic.Uint64
	urlsFailed      atomic.Uint64
	searchCalls     atomic.Uint64
	searchErrors    atomic.Uint64
	alphaSearches   atomic.Uint64
	truncated       atomic.Uint64 // answers that stopped at the output limit
	capturesSaved   atomic.Uint64
	capturesDropped atomic.Uint64 // over the hourly sample or the write queue
}

func newStats() *stats { return &stats{} }

func (st *stats) observe(ep endpoint, le *logEntry) {
	st.requests.add(ep.String() + " " + strconv.Itoa(le.status))
	if le.tries > 1 {
		st.retries.Add(uint64(le.tries - 1))
	}
	if truncatedFinish(le.finish) {
		st.truncated.Add(1)
	}
}

type acctStat struct {
	ID          string         `json:"id"`
	Label       string         `json:"label,omitempty"`
	Kind        string         `json:"kind"`
	Available   bool           `json:"available"`
	CoolSeconds int            `json:"cool_seconds,omitempty"`
	CoolReason  string         `json:"cool_reason,omitempty"`
	ModelCool   map[string]int `json:"model_cool_seconds,omitempty"`
	OK          uint64         `json:"ok"`
	Failed      uint64         `json:"failed"`
	Inflight    int32          `json:"inflight"`
	Models      int            `json:"models"`
	Quota       quotaSnapshot  `json:"quota"`
	CredExpires string         `json:"credential_refresh_at,omitempty"`
	APIHost     string         `json:"api,omitempty"`
}

func (s *server) accountStats() []acctStat {
	now := s.pool.now()
	var out []acctStat
	for _, a := range s.pool.list() {
		as := acctStat{ID: a.id, Label: *a.label.Load(), Kind: a.kind.String(), Available: a.available(now, ""),
			OK: a.ok.Load(), Failed: a.failed.Load(), Inflight: a.inflight.Load()}
		if d := time.Duration(a.coolUntil.Load() - now.UnixNano()); d > 0 {
			as.CoolSeconds = int(d.Seconds())
		}
		a.mu.Lock()
		if as.CoolSeconds > 0 {
			as.CoolReason = a.coolReason
		}
		for m, u := range a.modelCool {
			if d := time.Duration(u - now.UnixNano()); d > 0 {
				if as.ModelCool == nil {
					as.ModelCool = map[string]int{}
				}
				as.ModelCool[m] = int(d.Seconds())
			}
		}
		as.Quota = a.quota
		a.mu.Unlock()
		if m := a.models.Load(); m != nil {
			as.Models = len(*m)
		}
		if cr := a.cred.Load(); cr != nil {
			as.CredExpires = cr.refreshAt.UTC().Format(time.RFC3339)
			as.APIHost = cr.apiBase
		}
		out = append(out, as)
	}
	return out
}

func (s *server) serveStats(w http.ResponseWriter) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	doc := map[string]any{
		"version":         version,
		"uptime_seconds":  int(time.Since(s.started).Seconds()),
		"goroutines":      runtime.NumGoroutine(),
		"heap_alloc":      ms.HeapAlloc,
		"sys":             ms.Sys,
		"inflight":        s.stats.inflight.Load(),
		"body_budget_use": s.bud.inUse(),
		"no_account":      s.stats.noAccount.Load(),
		"retries":         s.stats.retries.Load(),
		"stream_bytes":    s.stats.streamBytes.Load(),
		"requests":        s.stats.requests.snapshot(),
		"attempts":        s.stats.attempts.snapshot(),
		"token_refresh":   s.stats.tokenRefresh.snapshot(),
		"accounts":        s.accountStats(),
		"features":        s.featureStats(),
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(doc)
}

func (s *server) featureStats() map[string]uint64 {
	st := s.stats
	return map[string]uint64{
		"context_errors_rewritten": st.contextErrors.Load(),
		"context_rejected":         st.contextRejected.Load(),
		"docx_converted":           st.docxConverted.Load(),
		"docx_failed":              st.docxFailed.Load(),
		"early_commits":            st.earlyCommits.Load(),
		"images_shrunk":            st.imagesShrunk.Load(),
		"images_trimmed":           st.imagesTrimmed.Load(),
		"images_cleaned":           st.imagesCleaned.Load(),
		"image_retries":            st.imageRetries.Load(),
		"video_converted":          st.videoConverted.Load(),
		"video_failed":             st.videoFailed.Load(),
		"urls_fetched":             st.urlsFetched.Load(),
		"urls_failed":              st.urlsFailed.Load(),
		"search_calls":             st.searchCalls.Load(),
		"search_errors":            st.searchErrors.Load(),
		"alpha_searches":           st.alphaSearches.Load(),
		"truncated_outputs":        st.truncated.Load(),
		"captures_saved":           st.capturesSaved.Load(),
		"captures_dropped":         st.capturesDropped.Load(),
	}
}

// serveMetrics writes a handful of Prometheus text-format metrics by hand.
func (s *server) serveMetrics(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	b := make([]byte, 0, 4096)
	line := func(format string, a ...any) { b = fmt.Appendf(b, format+"\n", a...) }
	fs := s.featureStats()
	fk := make([]string, 0, len(fs))
	for k := range fs {
		fk = append(fk, k)
	}
	sort.Strings(fk)
	line("# TYPE comet_feature_total counter")
	for _, k := range fk {
		line(`comet_feature_total{event=%q} %d`, k, fs[k])
	}
	line("# TYPE comet_requests_total counter")
	req := s.stats.requests.snapshot()
	keys := make([]string, 0, len(req))
	for k := range req {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var ep, st string
		fmt.Sscanf(k, "%s %s", &ep, &st)
		line(`comet_requests_total{endpoint=%q,status=%q} %d`, ep, st, req[k])
	}
	line("# TYPE comet_upstream_attempts_total counter")
	for k, v := range s.stats.attempts.snapshot() {
		line(`comet_upstream_attempts_total{result=%q} %d`, k, v)
	}
	line("# TYPE comet_token_refresh_total counter")
	for k, v := range s.stats.tokenRefresh.snapshot() {
		line(`comet_token_refresh_total{result=%q} %d`, k, v)
	}
	line("# TYPE comet_inflight gauge")
	line("comet_inflight %d", s.stats.inflight.Load())
	avail, cooling := 0, 0
	now := s.pool.now()
	for _, a := range s.pool.list() {
		if a.available(now, "") {
			avail++
		} else {
			cooling++
		}
	}
	line("# TYPE comet_accounts gauge")
	line(`comet_accounts{state="available"} %d`, avail)
	line(`comet_accounts{state="cooling"} %d`, cooling)
	line("# TYPE comet_body_budget_bytes gauge")
	line("comet_body_budget_bytes %d", s.bud.inUse())
	line("# TYPE comet_stream_bytes_total counter")
	line("comet_stream_bytes_total %d", s.stats.streamBytes.Load())
	line("# TYPE comet_no_account_total counter")
	line("comet_no_account_total %d", s.stats.noAccount.Load())
	_, _ = w.Write(b)
}

// --- logging: hand-written logfmt, one Write per line ---

var (
	logMode   atomic.Value // "access" | "error" | "off"
	logOut    io.Writer    = os.Stderr
	logMu     sync.Mutex
	logBufs   = sync.Pool{New: func() any { b := make([]byte, 0, 512); return &b }}
	logHookMu sync.Mutex
	logHook   func([]byte) // tests capture output here
)

func init() { logMode.Store("access") }

func appendKV(b []byte, k, v string) []byte {
	b = append(b, ' ')
	b = append(b, k...)
	b = append(b, '=')
	needQuote := v == ""
	for i := 0; i < len(v); i++ {
		if c := v[i]; c <= ' ' || c == '"' || c == '=' || c == '\\' || c >= 0x7f {
			needQuote = true
			break
		}
	}
	if needQuote {
		return strconv.AppendQuote(b, v)
	}
	return append(b, v...)
}

func emit(b []byte) {
	logHookMu.Lock()
	h := logHook
	logHookMu.Unlock()
	if h != nil {
		h(b)
	}
	logMu.Lock()
	_, _ = logOut.Write(b)
	logMu.Unlock()
}

// logEvent writes an account / lifecycle event line (suppressed only by COMET_LOG=off).
func logEvent(msg string, kv ...string) {
	if logMode.Load() == "off" {
		return
	}
	bp := logBufs.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, "ts="...)
	b = time.Now().UTC().AppendFormat(b, time.RFC3339)
	b = appendKV(b, "event", msg)
	for i := 0; i+1 < len(kv); i += 2 {
		b = appendKV(b, kv[i], kv[i+1])
	}
	b = append(b, '\n')
	emit(b)
	*bp = b
	logBufs.Put(bp)
}

func (s *server) logAccess(le *logEntry) {
	mode := logMode.Load()
	if mode == "off" || (mode == "error" && le.status < 400 && le.err == "") {
		return
	}
	bp := logBufs.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, "ts="...)
	b = time.Now().UTC().AppendFormat(b, time.RFC3339)
	b = appendKV(b, "id", le.id)
	b = appendKV(b, "ep", le.ep)
	if le.model != "" {
		b = appendKV(b, "model", le.model)
	}
	if le.upModel != "" && le.upModel != le.model {
		b = appendKV(b, "up_model", le.upModel)
	}
	if le.acct != "" {
		b = appendKV(b, "acct", le.acct)
	}
	b = append(b, " status="...)
	b = strconv.AppendInt(b, int64(le.status), 10)
	b = append(b, " tries="...)
	b = strconv.AppendInt(b, int64(le.tries), 10)
	if le.stream {
		b = append(b, " stream=1"...)
	}
	if le.init != "" {
		b = appendKV(b, "init", le.init)
	}
	if le.ttfb > 0 {
		b = append(b, " ttfb_ms="...)
		b = strconv.AppendInt(b, le.ttfb.Milliseconds(), 10)
	}
	b = append(b, " dur_ms="...)
	b = strconv.AppendInt(b, le.dur.Milliseconds(), 10)
	b = append(b, " in="...)
	b = strconv.AppendInt(b, le.in, 10)
	if le.upIn > 0 {
		b = append(b, " up_in="...)
		b = strconv.AppendInt(b, le.upIn, 10)
	}
	if le.searches > 0 {
		b = append(b, " searches="...)
		b = strconv.AppendInt(b, int64(le.searches), 10)
	}
	b = append(b, " out="...)
	b = strconv.AppendInt(b, le.out, 10)
	if le.inTok > 0 {
		b = append(b, " in_tok="...)
		b = strconv.AppendInt(b, le.inTok, 10)
	}
	if le.outTok > 0 {
		b = append(b, " out_tok="...)
		b = strconv.AppendInt(b, le.outTok, 10)
	}
	if le.cacheTok > 0 {
		b = append(b, " cached_tok="...)
		b = strconv.AppendInt(b, le.cacheTok, 10)
	}
	if le.reasonTok > 0 {
		b = append(b, " reason_tok="...)
		b = strconv.AppendInt(b, le.reasonTok, 10)
	}
	if le.maxOut > 0 {
		b = append(b, " max_out="...)
		b = strconv.AppendInt(b, le.maxOut, 10)
	}
	if le.finish != "" {
		b = appendKV(b, "finish", le.finish)
	}
	if le.err != "" {
		b = appendKV(b, "err", le.err)
	}
	b = append(b, '\n')
	emit(b)
	*bp = b
	logBufs.Put(bp)
}
