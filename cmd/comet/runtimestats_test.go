package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// resample makes the next runtimeSnapshot take a sample (rtSampler is
// global: tests that call it are not parallel).
func resample() {
	rtSampler.mu.Lock()
	rtSampler.reads = 0
	rtSampler.mu.Unlock()
}

// Every metric the runtime section reads is one this Go has, of the kind
// it is read as: a renamed one would read as zero.
func TestRuntimeMetricNames(t *testing.T) {
	t.Parallel()
	kinds := map[string]metrics.ValueKind{}
	for _, d := range metrics.All() {
		kinds[d.Name] = d.Kind
	}
	for i, name := range runtimeMetricNames {
		want := metrics.KindUint64
		switch i {
		case rmGCPauses:
			want = metrics.KindFloat64Histogram
		case rmCPUGC, rmCPUIdle, rmCPUTotal:
			want = metrics.KindFloat64
		}
		if k, ok := kinds[name]; !ok || k != want {
			t.Errorf("%s: kind %v (known %v), want %v", name, k, ok, want)
		}
	}
}

// The figures are the ones runtime.ReadMemStats gives (taken right after
// it, with the collector off: they move only by what sampling allocates),
// and the settings are the ones in effect.
func TestRuntimeSnapshotMatchesMemStats(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	// tiny objects (Mallocs counts them, /gc/heap/allocs:objects does not):
	// 8 to a 16-byte block, so about 3500 counted only as tiny
	tinySink = make([]*uint16, 4096)
	for i := range tinySink {
		tinySink[i] = new(uint16)
	}
	defer func() { tinySink = nil }()
	runtime.GC()
	runtime.GC() // a cycle that ended after the first: pauses and CPU classes are up to date
	resample()
	runtimeSnapshot(time.Now()) // the samples slice
	resample()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s := runtimeSnapshot(time.Now())
	near := func(name string, got, want, slack uint64) {
		t.Helper()
		if got+slack < want || got > want+slack {
			t.Errorf("%s = %d, MemStats %d", name, got, want)
		}
	}
	near("heap_objects_bytes", s.HeapObjectsBytes, ms.HeapAlloc, 64<<10)
	near("heap_inuse_bytes", s.HeapInuseBytes, ms.HeapInuse, 256<<10)
	near("heap_objects", s.HeapObjects, ms.HeapObjects, 1000)
	near("memory_total_bytes", s.MemoryTotalBytes, ms.Sys, 1<<20)
	near("alloc_bytes_total", s.AllocBytesTotal, ms.TotalAlloc, 64<<10)
	near("alloc_objects_total", s.AllocObjectsTotal, ms.Mallocs, 1000)
	near("gc_cycles", s.GCCycles, uint64(ms.NumGC), 0)
	if s.GCCPUFraction <= 0 || s.GCCPUFraction > s.GCCPUOfBusyTime || s.GCCPUOfBusyTime > 1 {
		t.Errorf("gc_cpu_fraction %v, of busy time %v", s.GCCPUFraction, s.GCCPUOfBusyTime)
	}
	if p := s.GCPauseSeconds; p.P50 <= 0 || p.P50 > p.P90 || p.P90 > p.P99 || p.P99 > p.Max {
		t.Errorf("gc_pause_seconds %+v", p)
	}
	if s.Goroutines == 0 || s.HeapLiveBytes == 0 || s.HeapGoalBytes < s.HeapLiveBytes || s.UptimeSeconds < 0 {
		t.Errorf("goroutines %d, heap live %d, goal %d, uptime %d", s.Goroutines, s.HeapLiveBytes, s.HeapGoalBytes, s.UptimeSeconds)
	}
	gogc := debug.SetGCPercent(-1) // off here (-1): as the runtime has it
	memLimit := debug.SetMemoryLimit(-1)
	if memLimit == math.MaxInt64 {
		memLimit = -1 // none
	}
	if s.GoVersion != runtime.Version() || s.GOMAXPROCS != uint64(runtime.GOMAXPROCS(0)) ||
		s.GOMEMLIMIT != memLimit || s.GOGC != int64(gogc) {
		t.Errorf("settings: %s %d %d %d, want %s %d %d %d", s.GoVersion, s.GOMAXPROCS, s.GOMEMLIMIT, s.GOGC,
			runtime.Version(), runtime.GOMAXPROCS(0), memLimit, gogc)
	}
	// a limit, and none
	for _, limit := range []int64{1 << 40, math.MaxInt64} {
		prev := debug.SetMemoryLimit(limit)
		resample()
		got := runtimeSnapshot(time.Now()).GOMEMLIMIT
		debug.SetMemoryLimit(prev)
		if want := exactJSON(uint64(limit)); got != want || (limit == math.MaxInt64) != (want == -1) {
			t.Errorf("GOMEMLIMIT %d: gomemlimit_bytes %d, want %d", limit, got, want)
		}
	}
}

func TestExactJSON(t *testing.T) {
	t.Parallel()
	for n, want := range map[uint64]int64{0: 0, 524288: 524288, 1<<53 - 1: 1<<53 - 1, 1 << 53: -1,
		math.MaxInt64: -1, math.MaxUint64: -1} {
		if got := exactJSON(n); got != want {
			t.Errorf("exactJSON(%d) = %d, want %d", n, got, want)
		}
	}
}

// No number in /stats is past what a JSON number keeps exactly (2^53):
// GOMEMLIMIT unset is math.MaxInt64, an unlimited fd limit 2^64-1.
func TestStatsNumbersExact(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(math.MaxInt64))
	resample()
	rec := httptest.NewRecorder()
	h.s.serveStats(rec)
	dec := json.NewDecoder(rec.Body)
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				walk(path+"."+k, x)
			}
		case []any:
			for i, x := range v {
				walk(path+"["+strconv.Itoa(i)+"]", x)
			}
		case json.Number:
			if f, err := v.Float64(); err != nil || math.Abs(f) >= 1<<53 {
				t.Errorf("%s = %s", path, v)
			}
		}
	}
	walk("", doc)
}

// A /stats that cannot be encoded is a 500, logged, not a 200 cut short;
// one that can is what the encoder wrote before.
func TestStatsEncodeError(t *testing.T) {
	logs := captureLogs(t)
	rec := httptest.NewRecorder()
	writeStatsJSON(rec, map[string]any{"a": 1, "b": math.NaN()})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(logs(), `event="stats not encoded"`) {
		t.Fatalf("NaN in /stats: %d %q", rec.Code, rec.Body.String())
	}
	doc := map[string]any{"a": 1, "b": map[string]uint64{"c": 2}, "d": "<x>"}
	rec = httptest.NewRecorder()
	writeStatsJSON(rec, doc)
	var want strings.Builder
	enc := json.NewEncoder(&want)
	enc.SetIndent("", "  ")
	_ = enc.Encode(doc)
	if rec.Code != 200 || rec.Body.String() != want.String() || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("/stats: %d %q, want %q", rec.Code, rec.Body.String(), want.String())
	}
}

var tinySink []*uint16

// otherPauses counts the stops of the world for anything but the collector
// (runtime.ReadMemStats is one) since the start.
func otherPauses() uint64 {
	s := []metrics.Sample{{Name: "/sched/pauses/total/other:seconds"}}
	metrics.Read(s)
	var n uint64
	for _, c := range s[0].Value.Float64Histogram().Counts {
		n += c
	}
	return n
}

// Serving /stats, a new sample each time, does not stop the world (it
// called runtime.ReadMemStats, which does, on every poll).
func TestStatsDoNotStopTheWorld(t *testing.T) {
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
		h.s.serveStats(rec)
		if rec.Code != 200 {
			t.Fatalf("/stats: %d", rec.Code)
		}
	}
	if got := otherPauses() - before; got >= polls/2 {
		t.Fatalf("%d polls of /stats stopped the world %d times", polls, got)
	}
}

// A sample serves the polls within runtimeSampleEvery; the next one after
// that is new, and its alloc rate is over the time since the one before.
func TestRuntimeSnapshotCached(t *testing.T) {
	resample()
	t0 := time.Now()
	s1 := runtimeSnapshot(t0)
	_ = make([]byte, 1<<20)
	s2 := runtimeSnapshot(t0.Add(runtimeSampleEvery / 2))
	if rtSampler.reads != 1 || s2.AllocBytesTotal != s1.AllocBytesTotal || s2.SampleAgeSeconds != runtimeSampleEvery.Seconds()/2 {
		t.Fatalf("within %v: %d samples taken, alloc %d then %d, age %v", runtimeSampleEvery, rtSampler.reads,
			s1.AllocBytesTotal, s2.AllocBytesTotal, s2.SampleAgeSeconds)
	}
	// a poller that read the clock before the sample was taken, and got
	// the lock after: the sample, as new
	if s := runtimeSnapshot(t0.Add(-time.Millisecond)); rtSampler.reads != 1 || s.AllocBytesTotal != s1.AllocBytesTotal ||
		s.SampleAgeSeconds != 0 {
		t.Fatalf("clock behind the sample: %d samples taken, age %v", rtSampler.reads, s.SampleAgeSeconds)
	}
	s3 := runtimeSnapshot(t0.Add(3 * runtimeSampleEvery / 2))
	if rtSampler.reads != 2 || s3.AllocBytesTotal < s1.AllocBytesTotal+1<<20 || s3.SampleAgeSeconds != 0 ||
		s3.AllocRateSeconds != 1.5*runtimeSampleEvery.Seconds() ||
		math.Abs(s3.AllocBytesPerSecond-float64(s3.AllocBytesTotal-s1.AllocBytesTotal)/s3.AllocRateSeconds) > 1 {
		t.Fatalf("after %v: %d samples taken, alloc %d then %d, rate %v over %v s", runtimeSampleEvery, rtSampler.reads,
			s1.AllocBytesTotal, s3.AllocBytesTotal, s3.AllocBytesPerSecond, s3.AllocRateSeconds)
	}

	// pollers at once (run with -race), through /stats: from a sample
	// taken now, they get it again until it is a second old
	h := newHarness(t, []string{"gho_aaa"}, nil)
	resample()
	start := time.Now()
	var wg sync.WaitGroup
	var cached, polls atomic.Int64
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds(50) {
				resp, err := http.Get(h.srv.URL + "/stats")
				if err != nil {
					t.Error(err)
					return
				}
				var st struct {
					HeapAlloc uint64       `json:"heap_alloc"`
					Sys       uint64       `json:"sys"`
					Runtime   runtimeStats `json:"runtime"`
				}
				err = json.NewDecoder(resp.Body).Decode(&st)
				resp.Body.Close()
				if err != nil || st.Runtime.GoVersion == "" || st.HeapAlloc != st.Runtime.HeapObjectsBytes || st.Sys != st.Runtime.MemoryTotalBytes {
					t.Errorf("/stats: %v %+v", err, st)
					return
				}
				polls.Add(1)
				if st.Runtime.SampleAgeSeconds > 0 {
					cached.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	rtSampler.mu.Lock()
	reads := rtSampler.reads
	rtSampler.mu.Unlock()
	if most := 1 + int(time.Since(start)/runtimeSampleEvery); reads > most || cached.Load() == 0 {
		t.Fatalf("%d polls in %v: %d samples taken (at most %d), %d from a kept one", polls.Load(), time.Since(start), reads, most, cached.Load())
	}
}

func TestPauseQuantiles(t *testing.T) {
	t.Parallel()
	inf := math.Inf(1)
	for _, c := range []struct {
		buckets []float64
		counts  []uint64
		want    gcPauseQts
	}{
		{[]float64{0, 1, 2, 3, inf}, []uint64{50, 40, 9, 1}, gcPauseQts{1, 2, 3, 3}},
		{[]float64{0, 1, 2, 3, inf}, []uint64{0, 10, 0, 0}, gcPauseQts{2, 2, 2, 2}},
		{[]float64{0, 1, 2, 3}, []uint64{5, 0, 5}, gcPauseQts{1, 3, 3, 3}},
		{[]float64{0, 1, 2}, []uint64{0, 0}, gcPauseQts{}},
	} {
		if got := pauseQuantiles(&metrics.Float64Histogram{Counts: c.counts, Buckets: c.buckets}); got != c.want {
			t.Errorf("%v %v: %+v, want %+v", c.buckets, c.counts, got, c.want)
		}
	}
}

// BenchmarkServeStats: a poll of /stats, from the sample kept for
// runtimeSampleEvery (cached) and taking a new one each time (sample).
func BenchmarkServeStats(b *testing.B) {
	h := newHarnessB(b)
	for _, fresh := range []bool{false, true} {
		name := "cached"
		if fresh {
			name = "sample"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			stw := otherPauses()
			for i := 0; i < b.N; i++ {
				if fresh {
					resample()
				}
				h.s.serveStats(httptest.NewRecorder())
			}
			b.ReportMetric(float64(otherPauses()-stw)/float64(b.N), "stw/op")
		})
	}
}
