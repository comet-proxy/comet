package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// promSeries is a parsed exposition: value by series key (promKey).
type promSeries map[string]float64

// promKey is a series' key: the name, then its labels sorted by name, the
// values quoted the Go way, so keys compare whatever the escaping was.
func promKey(name string, kv ...string) string {
	if len(kv) == 0 {
		return name
	}
	pairs := make([]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		pairs = append(pairs, kv[i]+"="+strconv.Quote(kv[i+1]))
	}
	slices.Sort(pairs)
	return name + "{" + strings.Join(pairs, ",") + "}"
}

func validMetricName(s string) bool {
	for i, c := range s {
		if !(c == '_' || c == ':' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return s != ""
}

func validLabelName(s string) bool {
	return validMetricName(s) && !strings.Contains(s, ":") && !strings.HasPrefix(s, "__")
}

// parseProm reads the text format (0.0.4) strictly, as comet writes it: each
// family a HELP line, then a TYPE line (counter, gauge or summary), then its
// samples, and never again; no other comments, blank lines or timestamps;
// label values escaped (\\, \", \n only) and valid UTF-8; no series twice;
// counters named _total and gauges not; a summary's samples its quantiles
// (0 to 1), _sum and _count.
func parseProm(text string) (promSeries, error) {
	if !strings.HasSuffix(text, "\n") {
		return nil, fmt.Errorf("does not end in a newline")
	}
	out := promSeries{}
	seen := map[string]bool{}
	var fam, typ string
	for n, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		fail := func(format string, a ...any) (promSeries, error) {
			return nil, fmt.Errorf("line %d %q: %s", n+1, l, fmt.Sprintf(format, a...))
		}
		switch {
		case strings.HasPrefix(l, "# HELP "):
			name, help, ok := strings.Cut(l[len("# HELP "):], " ")
			if !ok || !validMetricName(name) || help == "" {
				return fail("bad HELP")
			}
			if seen[name] {
				return fail("family %s again", name)
			}
			for i := 0; i < len(help); i++ {
				if help[i] == '\\' {
					if i+1 == len(help) || (help[i+1] != '\\' && help[i+1] != 'n') {
						return fail("bad escape in HELP")
					}
					i++
				}
			}
			seen[name], fam, typ = true, name, ""
			continue
		case strings.HasPrefix(l, "# TYPE "):
			name, t, ok := strings.Cut(l[len("# TYPE "):], " ")
			if !ok || name != fam || typ != "" {
				return fail("TYPE not right after the family's HELP")
			}
			if t != "counter" && t != "gauge" && t != "summary" {
				return fail("type %q", t)
			}
			if (t == "counter") != strings.HasSuffix(name, "_total") {
				return fail("a counter is named _total, nothing else is")
			}
			typ = t
			continue
		case l == "" || l[0] == '#':
			return fail("blank line or other comment")
		case typ == "":
			return fail("sample before its family's TYPE")
		}
		// name{l="v",...} value
		i := strings.IndexAny(l, "{ ")
		if i < 0 {
			return fail("no value")
		}
		name, rest := l[:i], l[i:]
		var kv []string
		labels := map[string]string{}
		if rest[0] == '{' {
			rest = rest[1:]
			for {
				eq := strings.IndexByte(rest, '=')
				if eq < 0 || len(rest) < eq+2 || rest[eq+1] != '"' {
					return fail("bad label")
				}
				ln := rest[:eq]
				if !validLabelName(ln) {
					return fail("label name %q", ln)
				}
				if _, dup := labels[ln]; dup {
					return fail("label %s twice", ln)
				}
				rest = rest[eq+2:]
				var v strings.Builder
				closed := false
				for len(rest) > 0 && !closed {
					c := rest[0]
					rest = rest[1:]
					switch c {
					case '"':
						closed = true
					case '\\':
						if rest == "" {
							return fail("bad escape")
						}
						switch rest[0] {
						case '\\', '"':
							v.WriteByte(rest[0])
						case 'n':
							v.WriteByte('\n')
						default:
							return fail("bad escape \\%c", rest[0])
						}
						rest = rest[1:]
					default:
						v.WriteByte(c)
					}
				}
				if !closed || !utf8.ValidString(v.String()) {
					return fail("label value not closed or not UTF-8")
				}
				labels[ln] = v.String()
				kv = append(kv, ln, v.String())
				if rest == "" {
					return fail("labels not closed")
				}
				if rest[0] == '}' {
					rest = rest[1:]
					break
				}
				if rest[0] != ',' || strings.HasPrefix(rest, ",}") {
					return fail("bad label separator")
				}
				rest = rest[1:]
			}
		}
		if len(rest) < 2 || rest[0] != ' ' || strings.ContainsAny(rest[1:], " \t") {
			return fail("not one space and a value (timestamp?)")
		}
		v, err := strconv.ParseFloat(rest[1:], 64)
		if err != nil {
			return fail("value: %v", err)
		}
		q, hasQ := labels["quantile"]
		switch {
		case typ == "summary" && name == fam && hasQ:
			if qv, err := strconv.ParseFloat(q, 64); err != nil || qv < 0 || qv > 1 {
				return fail("quantile %q", q)
			}
		case typ == "summary" && (name == fam+"_sum" || name == fam+"_count") && !hasQ:
			if name == fam+"_count" && (v < 0 || v != math.Trunc(v)) {
				return fail("count %v", v)
			}
		case typ != "summary" && name == fam && !hasQ:
		default:
			return fail("sample %s not of family %s (%s)", name, fam, typ)
		}
		if typ == "counter" && !(v >= 0) {
			return fail("counter %v", v)
		}
		k := promKey(name, kv...)
		if _, dup := out[k]; dup {
			return fail("series twice")
		}
		out[k] = v
	}
	return out, nil
}

// The parser takes what the format allows comet to write and nothing else.
func TestParseProm(t *testing.T) {
	t.Parallel()
	const head = "# HELP a_total A.\n# TYPE a_total counter\n"
	good := map[string]int{
		head + "a_total 1\n":                                    1,
		head + `a_total{x="a\\b\"c\nd",y=""} 2.5` + "\n":        1,
		head + "# HELP g G \\\\ \\n.\n# TYPE g gauge\ng +Inf\n": 1,
		head + "# HELP s S.\n# TYPE s summary\ns{quantile=\"0.5\"} 1\ns{quantile=\"1\"} 2\ns_sum 3\ns_count 2\n": 4,
		head: 0, // a family with no samples
	}
	for text, n := range good {
		if got, err := parseProm(text); err != nil || len(got) != n {
			t.Errorf("%q: %v, %d series, want %d", text, err, len(got), n)
		}
	}
	if got, _ := parseProm(head + `a_total{x="a\\b\"c\nd"} 2` + "\n"); got[promKey("a_total", "x", "a\\b\"c\nd")] != 2 {
		t.Errorf("escapes: %v", got)
	}
	for _, text := range []string{
		head + "a_total 1",                                     // no final newline
		head + "a_total 1\n\n",                                 // blank line
		head + "# comment\na_total 1\n",                        // other comment
		"# TYPE a_total counter\na_total 1\n",                  // no HELP
		"# HELP a_total A.\na_total 1\n",                       // no TYPE
		head + "# TYPE a_total counter\n",                      // TYPE twice
		head + "a_total 1\n" + head,                            // family again
		head + "a_total 1\na_total 2\n",                        // series twice
		head + `a_total{x="1",x="2"} 1` + "\n",                 // label twice
		head + `a_total{x="1",} 1` + "\n",                      // trailing comma
		head + `a_total{x="a\tb\qc"} 1` + "\n",                 // bad escape
		head + "a_total{x=\"\xff\"} 1\n",                       // not UTF-8
		head + `a_total{x="1} 1` + "\n",                        // not closed
		head + `a_total{1x="1"} 1` + "\n",                      // label name
		head + `a_total{__x="1"} 1` + "\n",                     // reserved label name
		head + "a_total 1 1700000000\n",                        // timestamp
		head + "a_total -1\n",                                  // negative counter
		head + "a_total one\n",                                 // value
		head + "b_total 1\n",                                   // other family's sample
		"# HELP a A.\n# TYPE a counter\na 1\n",                 // counter not _total
		"# HELP a_total A.\n# TYPE a_total gauge\na_total 1\n", // gauge _total
		"# HELP h H.\n# TYPE h histogram\nh_count 1\n",         // type comet does not write
		"# HELP s S.\n# TYPE s summary\ns{quantile=\"2\"} 1\n",
		"# HELP s S.\n# TYPE s summary\ns_count 1.5\n",
		"# HELP s S.\n# TYPE s summary\ns 1\n", // no quantile
	} {
		if _, err := parseProm(text); err == nil {
			t.Errorf("%q: no error", text)
		}
	}
}

// pinSample takes a sample and keeps it for the rest of the test, so /stats
// and /metrics both serve it however long the test takes.
func pinSample(t *testing.T) {
	resample()
	runtimeSnapshot(time.Now())
	rtSampler.mu.Lock()
	rtSampler.at = rtSampler.at.Add(time.Hour)
	rtSampler.mu.Unlock()
	t.Cleanup(resample)
}

func scrape(t *testing.T, h *harness) (string, promSeries) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.s.serveMetrics(rec)
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("/metrics: %d %q", rec.Code, ct)
	}
	text := rec.Body.String()
	got, err := parseProm(text)
	if err != nil {
		t.Fatalf("/metrics: %v\n%s", err, text)
	}
	return text, got
}

// counters with series in every labelled family, one label value that
// needs escaping
func bumpCounters(st *stats) {
	st.requests.add("chat 200")
	st.requests.add("chat 200")
	st.requests.add("messages 429")
	st.streamCuts.add("chat eof")
	st.attempts.add("ok")
	st.attempts.add("error")
	st.tokenRefresh.add("ok")
	st.tokenRefresh.add("odd \"one\"\\\n")
	st.retries.Add(3)
	st.streamBytes.Add(12345)
	st.docxConverted.Add(2)
}

// /metrics is valid exposition, the same bytes for the same figures.
func TestMetricsFormat(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	bumpCounters(h.s.stats)
	pinSample(t)
	text, got := scrape(t, h)
	if text2, _ := scrape(t, h); text2 != text {
		t.Fatalf("not stable:\n%s\n---\n%s", text, text2)
	}
	for k, want := range map[string]float64{
		promKey("comet_requests_total", "endpoint", "chat", "status", "200"):    2,
		promKey("comet_token_refresh_total", "result", "odd \"one\"\\\n"):       1,
		promKey("comet_stream_cuts_total", "endpoint", "chat", "reason", "eof"): 1,
		promKey("comet_build_info", "version", version):                         1,
		promKey("go_info", "version", runtime.Version()):                        1,
	} {
		if v, ok := got[k]; !ok || v != want {
			t.Errorf("%s = %v (%v), want %v", k, v, ok, want)
		}
	}
	// what existing scrapers match on, byte for byte
	for _, line := range []string{
		"\ncomet_requests_total{endpoint=\"chat\",status=\"200\"} 2\n",
		"\ncomet_stream_cuts_total{endpoint=\"chat\",reason=\"eof\"} 1\n",
		"\ncomet_upstream_attempts_total{result=\"error\"} 1\ncomet_upstream_attempts_total{result=\"ok\"} 1\n",
		"\n# TYPE comet_inflight gauge\ncomet_inflight 0\n",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("no %q in\n%s", line, text)
		}
	}
	i := strings.Index(text, "# HELP comet_retries_total")
	t.Logf("/metrics from comet_retries_total on:\n%s", text[max(i, 0):])
}

// Every number /stats shows is in /metrics with the same value (the same
// kept sample), but for the few left out on purpose; every series of
// /metrics but a few is one of them.
func TestMetricsMatchStats(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	bumpCounters(h.s.stats)
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(math.MaxInt64))
	for _, limit := range []int64{math.MaxInt64, 1 << 40} {
		debug.SetMemoryLimit(limit)
		pinSample(t)
		rec := httptest.NewRecorder()
		h.s.serveStats(rec)
		dec := json.NewDecoder(rec.Body)
		dec.UseNumber()
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			t.Fatal(err)
		}
		_, got := scrape(t, h)
		checkMetricsMatchStats(t, h, doc, got)
		if v := got["go_gc_gomemlimit_bytes"]; (limit == math.MaxInt64) != math.IsInf(v, 1) {
			t.Errorf("GOMEMLIMIT %d: go_gc_gomemlimit_bytes %v", limit, v)
		}
	}
}

func checkMetricsMatchStats(t *testing.T, h *harness, doc map[string]any, got promSeries) {
	t.Helper()
	leaves := map[string]any{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if m, ok := v.(map[string]any); ok {
			for k, x := range m {
				walk(strings.TrimPrefix(path+"."+k, "."), x)
			}
			return
		}
		leaves[path] = v
	}
	walk("", doc)

	same := map[string]string{
		"heap_alloc":      "go_memstats_heap_alloc_bytes",
		"sys":             "go_memstats_sys_bytes",
		"inflight":        "comet_inflight",
		"body_budget_use": "comet_body_budget_bytes",
		"retries":         "comet_retries_total",
		"stream_bytes":    "comet_stream_bytes_total",
		"accounts":        "comet_accounts",

		"runtime.goroutines":           "go_goroutines",
		"runtime.gomaxprocs":           "go_sched_gomaxprocs_threads",
		"runtime.gomemlimit_bytes":     "go_gc_gomemlimit_bytes", // -1: +Inf
		"runtime.gogc_percent":         "go_gc_gogc_percent",     // -1: +Inf
		"runtime.heap_objects_bytes":   "go_memstats_heap_alloc_bytes",
		"runtime.heap_inuse_bytes":     "go_memstats_heap_inuse_bytes",
		"runtime.heap_objects":         "go_memstats_heap_objects",
		"runtime.heap_live_bytes":      "go_gc_heap_live_bytes",
		"runtime.heap_goal_bytes":      "go_memstats_next_gc_bytes",
		"runtime.memory_total_bytes":   "go_memstats_sys_bytes",
		"runtime.alloc_bytes_total":    "go_memstats_alloc_bytes_total",
		"runtime.alloc_objects_total":  "go_memstats_mallocs_total",
		"runtime.gc_cycles":            "go_gc_duration_seconds_count",
		"runtime.gc_pause_seconds.p50": promKey("go_gc_duration_seconds", "quantile", "0.5"),
		"runtime.gc_pause_seconds.p90": promKey("go_gc_duration_seconds", "quantile", "0.9"),
		"runtime.gc_pause_seconds.p99": promKey("go_gc_duration_seconds", "quantile", "0.99"),
		"runtime.gc_pause_seconds.max": promKey("go_gc_duration_seconds", "quantile", "1"),
		"runtime.gc_cpu_fraction":      "go_memstats_gc_cpu_fraction",
		"runtime.gc_cpu_fraction_busy": "comet_gc_cpu_busy_ratio",
		"runtime.open_fds":             "process_open_fds", // -1: left out
		"runtime.fd_limit":             "process_max_fds",  // -1: +Inf

		"tool_schema_cache.hits":      "comet_tool_schema_cache_hits_total",
		"tool_schema_cache.misses":    "comet_tool_schema_cache_misses_total",
		"tool_schema_cache.evictions": "comet_tool_schema_cache_evictions_total",
		"tool_schema_cache.entries":   "comet_tool_schema_cache_entries",
		"tool_schema_cache.bytes":     "comet_tool_schema_cache_bytes",
	}
	labelled := map[string][]string{ // section: family, label names (the key split at its space)
		"requests":      {"comet_requests_total", "endpoint", "status"},
		"stream_cuts":   {"comet_stream_cuts_total", "endpoint", "reason"},
		"attempts":      {"comet_upstream_attempts_total", "result"},
		"token_refresh": {"comet_token_refresh_total", "result"},
		"features":      {"comet_feature_total", "event"},
	}
	left := map[string]string{ // left out of /metrics on purpose, and why
		"uptime_seconds":                 "since the server was made; process_start_time_seconds (checked below)",
		"goroutines":                     "read live; go_goroutines is runtime.goroutines, of the sample",
		"runtime.uptime_seconds":         "process_start_time_seconds (checked below)",
		"runtime.alloc_bytes_per_second": "a rate between samples: rate(go_memstats_alloc_bytes_total)",
		"runtime.alloc_rate_seconds":     "the interval of that rate",
		"runtime.sample_age_seconds":     "of the poll, not of the process",
	}
	used := map[string]bool{}
	for path, v := range leaves {
		section, key, _ := strings.Cut(path, ".")
		var series string
		switch fam := labelled[section]; {
		case path == "version":
			series = promKey("comet_build_info", "version", v.(string))
			v = json.Number("1")
		case path == "runtime.go_version":
			series = promKey("go_info", "version", v.(string))
			v = json.Number("1")
		case section == "client":
			continue // below
		case same[path] != "":
			series = same[path]
		case fam != nil && len(fam) == 3:
			a, b, _ := strings.Cut(key, " ")
			series = promKey(fam[0], fam[1], a, fam[2], b)
		case fam != nil:
			series = promKey(fam[0], fam[1], key)
		case left[path] != "":
			continue
		default:
			t.Errorf("/stats %s (%v): not in /metrics, nor left out on purpose", path, v)
			continue
		}
		num, ok := v.(json.Number)
		if !ok {
			t.Errorf("/stats %s = %v: not a number", path, v)
			continue
		}
		want, err := num.Float64()
		if err != nil {
			t.Fatal(err)
		}
		if want == -1 {
			switch path {
			case "runtime.open_fds":
				if _, ok := got[series]; ok {
					t.Errorf("open_fds not counted, %s in /metrics", series)
				}
				continue
			case "runtime.gomemlimit_bytes", "runtime.gogc_percent", "runtime.fd_limit":
				want = math.Inf(1)
			}
		}
		used[series] = true
		if g, ok := got[series]; !ok || g != want {
			t.Errorf("/stats %s = %v, /metrics %s = %v (%v)", path, want, series, g, ok)
		}
	}

	// the identity, as labels
	if h.s.client == nil {
		if _, ok := leaves["client"]; ok {
			t.Error("client in /stats, no client")
		}
	} else {
		kv := []string{}
		for k, v := range h.s.client.stats() {
			if leaves["client."+k] == nil {
				t.Errorf("/stats client.%s missing", k)
			}
			kv = append(kv, k, fmt.Sprint(v))
		}
		k := promKey("comet_client_info", kv...)
		if got[k] != 1 {
			t.Errorf("no %s", k)
		}
		used[k] = true
	}

	start := got["process_start_time_seconds"]
	up, _ := leaves["runtime.uptime_seconds"].(json.Number).Int64()
	if d := float64(time.Now().UnixMicro())/1e6 - start - float64(up); d < 0 || d > 2 {
		t.Errorf("process_start_time_seconds %v, uptime_seconds %d: %v s apart", start, up, d)
	}
	if sum, n := got["go_gc_duration_seconds_sum"], got["go_gc_duration_seconds_count"]; n > 0 && !(sum > 0) {
		t.Errorf("go_gc_duration_seconds_sum %v over %v cycles", sum, n)
	}
	for k := range got {
		switch k {
		case "process_start_time_seconds", "go_gc_duration_seconds_sum":
		default:
			if !used[k] {
				t.Errorf("/metrics %s: not from /stats", k)
			}
		}
	}
}

// pauseSum: each bucket at its midpoint, an unbounded one at its bound; and
// the runtime's pauses come to about what MemStats' total has them at.
func TestPauseSum(t *testing.T) {
	inf := math.Inf(1)
	for _, c := range []struct {
		buckets []float64
		counts  []uint64
		want    float64
	}{
		{[]float64{0, 1, 2, inf}, []uint64{2, 1, 3}, 2*0.5 + 1.5 + 3*2},
		{[]float64{-inf, 1, 3}, []uint64{1, 2}, 1 + 2*2},
		{[]float64{0, 1}, []uint64{0}, 0},
	} {
		if got := pauseSum(&metrics.Float64Histogram{Counts: c.counts, Buckets: c.buckets}); got != c.want {
			t.Errorf("%v %v: %v, want %v", c.buckets, c.counts, got, c.want)
		}
	}
	for range 5 {
		runtime.GC()
	}
	s := []metrics.Sample{{Name: runtimeMetricNames[rmGCPauses]}}
	metrics.Read(s)
	var gs debug.GCStats
	debug.ReadGCStats(&gs)
	if est, total := pauseSum(s[0].Value.Float64Histogram()), gs.PauseTotal.Seconds(); est < total/2 || est > total*2 {
		t.Errorf("pauses estimated at %v s, GCStats.PauseTotal %v s", est, total)
	}
}

// Serving /metrics, a new sample each time, does not stop the world.
func TestMetricsDoNotStopTheWorld(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	before := otherPauses()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if otherPauses() == before {
		t.Fatal("ReadMemStats was not counted: no test")
	}
	const polls = 20
	before = otherPauses()
	for range polls {
		resample()
		rec := httptest.NewRecorder()
		h.s.serveMetrics(rec)
		if rec.Code != 200 {
			t.Fatalf("/metrics: %d", rec.Code)
		}
	}
	if got := otherPauses() - before; got >= polls/2 {
		t.Fatalf("%d polls of /metrics stopped the world %d times", polls, got)
	}
}

// /metrics takes the sample /stats keeps: polls of both within
// runtimeSampleEvery take one.
func TestMetricsShareTheSample(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	resample()
	t.Cleanup(resample)
	start := time.Now()
	for range 5 {
		h.s.serveStats(httptest.NewRecorder())
		h.s.serveMetrics(httptest.NewRecorder())
	}
	rtSampler.mu.Lock()
	reads := rtSampler.reads
	rtSampler.mu.Unlock()
	if most := 1 + int(time.Since(start)/runtimeSampleEvery); reads > most {
		t.Fatalf("10 polls in %v: %d samples taken, at most %d", time.Since(start), reads, most)
	}
}

// BenchmarkServeMetrics: a poll of /metrics, from the sample kept for
// runtimeSampleEvery, with a few dozen series in the labelled families.
func BenchmarkServeMetrics(b *testing.B) {
	h := newHarnessB(b)
	for _, ep := range []string{"chat", "messages", "responses", "gemini"} {
		for _, st := range []string{"200", "400", "429", "502"} {
			h.s.stats.requests.add(ep + " " + st)
		}
		h.s.stats.streamCuts.add(ep + " eof")
	}
	h.s.stats.attempts.add("ok")
	h.s.stats.attempts.add("error")
	h.s.stats.tokenRefresh.add("ok")
	b.ReportAllocs()
	stw := otherPauses()
	for i := 0; i < b.N; i++ {
		h.s.serveMetrics(httptest.NewRecorder())
	}
	b.ReportMetric(float64(otherPauses()-stw)/float64(b.N), "stw/op")
}
