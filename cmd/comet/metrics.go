package main

// /metrics (DESIGN.md 7.3): what /stats shows, in the Prometheus text format
// (0.0.4), written by hand (no client library). The runtime figures come
// from the sample /stats serves (runtimeSnapshot): a scrape neither stops
// the world nor samples more often than /stats polls do. Where a figure
// means exactly what a metric of the standard Go and process collectors
// means, it has that metric's name, so their dashboards work; the others
// are comet_ in base units. Families come in a fixed order, the series of a
// labelled one sorted by label.

import (
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var metricsBufs = sync.Pool{New: func() any { b := make([]byte, 0, 16<<10); return &b }}

// serveMetrics answers /metrics.
func (s *server) serveMetrics(w http.ResponseWriter) {
	rt := runtimeSnapshot(time.Now())
	bp := metricsBufs.Get().(*[]byte)
	p := promWriter{b: (*bp)[:0]}
	s.writeMetrics(&p, &rt)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write(p.b)
	if cap(p.b) <= 1<<20 {
		*bp = p.b
		metricsBufs.Put(bp)
	}
}

func (s *server) writeMetrics(p *promWriter, rt *runtimeStats) {
	st := s.stats
	fs := s.featureStats()
	fk := make([]string, 0, len(fs))
	for k := range fs {
		fk = append(fk, k)
	}
	sort.Strings(fk)
	p.family("comet_feature_total", "counter", "Events of the optional features, by event (features in /stats).")
	for _, k := range fk {
		p.start("comet_feature_total")
		p.label("event", k)
		p.uint(fs[k])
	}
	p.vec("comet_requests_total", "Requests answered, by endpoint and HTTP status.", &st.requests, "endpoint", "status")
	p.vec("comet_stream_cuts_total", "Passthrough streams that ended before their last event, by endpoint and reason.",
		&st.streamCuts, "endpoint", "reason")
	p.vec("comet_stream_continue_total", "Stream continuation after Copilot cut a stream, by endpoint and event.",
		&st.streamConts, "endpoint", "event")
	p.vec("comet_upstream_attempts_total", "Requests sent upstream, by result.", &st.attempts, "result", "")
	p.vec("comet_token_refresh_total", "Copilot token exchanges, by result.", &st.tokenRefresh, "result", "")
	p.gaugeInt("comet_inflight", "Requests being served.", st.inflight.Load())
	p.gaugeInt("comet_accounts", "Client accounts cached.", int64(s.clients.count()))
	p.gaugeInt("comet_body_budget_bytes", "Request body bytes held against the body budget.", s.bud.inUse())
	p.counter("comet_stream_bytes_total", "Bytes of streamed responses relayed to clients.", st.streamBytes.Load())
	p.counter("comet_retries_total", "Requests sent again upstream on the same account (tries past the first).",
		st.retries.Load())

	tc := toolCacheStats()
	p.counter("comet_tool_schema_cache_hits_total", "Gemini tools arrays found in the tool schema cache.", tc["hits"])
	p.counter("comet_tool_schema_cache_misses_total", "Gemini tools arrays not found in the tool schema cache.", tc["misses"])
	p.counter("comet_tool_schema_cache_evictions_total", "Entries dropped from the tool schema cache to stay in its bounds.",
		tc["evictions"])
	p.gaugeUint("comet_tool_schema_cache_entries", "Entries in the tool schema cache.", tc["entries"])
	p.gaugeUint("comet_tool_schema_cache_bytes", "Bytes the tool schema cache accounts for.", tc["bytes"])

	p.family("comet_build_info", "gauge", "The comet version running; always 1.")
	p.start("comet_build_info")
	p.label("version", version)
	p.uint(1)
	if s.client != nil {
		c := s.client.cur.Load()
		p.family("comet_client_info", "gauge", "The Copilot CLI identity in use and where each part came from; always 1.")
		p.start("comet_client_info")
		p.label("api_source", c.apiSource)
		p.label("api_version", c.apiVer)
		p.label("auto_update", strconv.FormatBool(s.client.auto))
		p.label("source", c.source)
		p.label("user_agent", c.ua)
		p.label("version", c.version)
		p.uint(1)
	}

	// the standard Go collector's names
	p.family("go_info", "gauge", "Information about the Go environment.")
	p.start("go_info")
	p.label("version", rt.GoVersion)
	p.uint(1)
	p.gaugeInt("go_goroutines", "Number of goroutines that currently exist.", int64(rt.Goroutines))
	p.gaugeUint("go_sched_gomaxprocs_threads", "The current runtime.GOMAXPROCS setting.", rt.GOMAXPROCS)
	p.gaugeFloat("go_gc_gogc_percent", "Heap size target percentage (GOGC); +Inf when the collector is off.",
		noLimit(rt.GOGC))
	p.gaugeFloat("go_gc_gomemlimit_bytes", "Go runtime memory limit (GOMEMLIMIT); +Inf when there is none.",
		noLimit(rt.GOMEMLIMIT))
	p.gaugeUint("go_memstats_heap_alloc_bytes", "Number of heap bytes allocated and still in use.", rt.HeapObjectsBytes)
	p.gaugeUint("go_memstats_heap_inuse_bytes", "Number of heap bytes that are in use.", rt.HeapInuseBytes)
	p.gaugeUint("go_memstats_heap_objects", "Number of allocated objects.", rt.HeapObjects)
	p.gaugeUint("go_memstats_next_gc_bytes", "Number of heap bytes when next garbage collection will take place.",
		rt.HeapGoalBytes)
	p.gaugeUint("go_memstats_sys_bytes", "Number of bytes obtained from system.", rt.MemoryTotalBytes)
	p.counter("go_memstats_alloc_bytes_total", "Total number of bytes allocated, even if freed.", rt.AllocBytesTotal)
	p.counter("go_memstats_mallocs_total", "Total number of mallocs.", rt.AllocObjectsTotal)
	p.gaugeUint("go_gc_heap_live_bytes", "Heap memory occupied by live objects that were marked by the previous GC.",
		rt.HeapLiveBytes)
	p.family("go_gc_duration_seconds", "summary", "Stop-the-world pauses of the collector since the start "+
		"(quantiles of single pauses, as upper bounds of the runtime's buckets; sum estimated from them); count is GC cycles.")
	for _, q := range [...]struct {
		q string
		v float64
	}{{"0.5", rt.GCPauseSeconds.P50}, {"0.9", rt.GCPauseSeconds.P90}, {"0.99", rt.GCPauseSeconds.P99}, {"1", rt.GCPauseSeconds.Max}} {
		p.start("go_gc_duration_seconds")
		p.label("quantile", q.q)
		p.float(q.v)
	}
	p.start("go_gc_duration_seconds_sum")
	p.float(rt.gcPauseSum)
	p.start("go_gc_duration_seconds_count")
	p.uint(rt.GCCycles)
	p.gaugeFloat("go_memstats_gc_cpu_fraction", "The fraction of this program's available CPU time used by the GC since the program started.",
		rt.GCCPUFraction)
	p.gaugeFloat("comet_gc_cpu_busy_ratio", "The fraction of the CPU time this program used that went to the GC since it started.",
		rt.GCCPUOfBusyTime)

	// the standard process collector's names
	p.gaugeFloat("process_start_time_seconds", "Start time of the process since unix epoch in seconds.",
		float64(processStart.UnixMicro())/1e6)
	if rt.OpenFDs > 0 { // -1: not counted; 0: not on Linux
		p.gaugeInt("process_open_fds", "Number of open file descriptors.", int64(rt.OpenFDs))
	}
	if rt.FDLimit != 0 { // 0: not on Linux
		p.gaugeFloat("process_max_fds", "Maximum number of open file descriptors (soft limit); +Inf when there is none.",
			noLimit(rt.FDLimit))
	}
}

// noLimit is n, or +Inf for /stats' -1 (no limit, or off).
func noLimit(n int64) float64 {
	if n < 0 {
		return math.Inf(1)
	}
	return float64(n)
}

// promWriter appends the text format: family, then for each sample start,
// label for each label, and one of uint, int or float for the value.
type promWriter struct {
	b    []byte
	open bool // a label set is open
}

// family writes the HELP and TYPE lines; help has no backslash or newline.
func (p *promWriter) family(name, typ, help string) {
	p.b = append(p.b, "# HELP "...)
	p.b = append(p.b, name...)
	p.b = append(p.b, ' ')
	p.b = append(p.b, help...)
	p.b = append(p.b, "\n# TYPE "...)
	p.b = append(p.b, name...)
	p.b = append(p.b, ' ')
	p.b = append(p.b, typ...)
	p.b = append(p.b, '\n')
}

func (p *promWriter) start(name string) { p.b = append(p.b, name...) }

// label appends name="value", the value escaped as the format has it
// (backslash, double quote, newline) and made valid UTF-8.
func (p *promWriter) label(name, value string) {
	if p.open {
		p.b = append(p.b, ',')
	} else {
		p.b = append(p.b, '{')
		p.open = true
	}
	p.b = append(p.b, name...)
	p.b = append(p.b, `="`...)
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "�")
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; c {
		case '\\':
			p.b = append(p.b, `\\`...)
		case '"':
			p.b = append(p.b, `\"`...)
		case '\n':
			p.b = append(p.b, `\n`...)
		default:
			p.b = append(p.b, c)
		}
	}
	p.b = append(p.b, '"')
}

func (p *promWriter) value() {
	if p.open {
		p.b = append(p.b, '}')
		p.open = false
	}
	p.b = append(p.b, ' ')
}

func (p *promWriter) uint(v uint64) {
	p.value()
	p.b = append(strconv.AppendUint(p.b, v, 10), '\n')
}

func (p *promWriter) int(v int64) {
	p.value()
	p.b = append(strconv.AppendInt(p.b, v, 10), '\n')
}

// float writes v as Go formats it, which the format reads: +Inf, NaN, 1e-05.
func (p *promWriter) float(v float64) {
	p.value()
	p.b = append(strconv.AppendFloat(p.b, v, 'g', -1, 64), '\n')
}

func (p *promWriter) counter(name, help string, v uint64) {
	p.family(name, "counter", help)
	p.start(name)
	p.uint(v)
}

func (p *promWriter) gaugeUint(name, help string, v uint64) {
	p.family(name, "gauge", help)
	p.start(name)
	p.uint(v)
}

func (p *promWriter) gaugeInt(name, help string, v int64) {
	p.family(name, "gauge", help)
	p.start(name)
	p.int(v)
}

func (p *promWriter) gaugeFloat(name, help string, v float64) {
	p.family(name, "gauge", help)
	p.start(name)
	p.float(v)
}

// vec writes a counterVec as a counter family. Its keys are one label
// value, or two separated by a space (l2 names the second).
func (p *promWriter) vec(name, help string, c *counterVec, l1, l2 string) {
	p.family(name, "counter", help)
	for _, e := range c.sorted() {
		p.start(name)
		if l2 == "" {
			p.label(l1, e.label)
		} else {
			v1, v2, _ := strings.Cut(e.label, " ")
			p.label(l1, v1)
			p.label(l2, v2)
		}
		p.uint(e.n)
	}
}

type labelCount struct {
	label string
	n     uint64
}

// sorted is the counts, by label.
func (c *counterVec) sorted() []labelCount {
	c.mu.Lock()
	out := make([]labelCount, 0, len(c.m))
	for k, v := range c.m {
		out = append(out, labelCount{k, v})
	}
	c.mu.Unlock()
	slices.SortFunc(out, func(a, b labelCount) int { return strings.Compare(a.label, b.label) })
	return out
}
