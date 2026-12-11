package main

// The runtime section of /stats (DESIGN.md 7.2), also in /metrics (7.3):
// goroutines, heap, GC and the settings in effect, from runtime/metrics,
// which reads them without stopping the world (runtime.ReadMemStats stops
// it, for every poll). A sample is kept for runtimeSampleEvery: pollers of
// either that come sooner get it again, so frequent polling costs a lock
// and a copy, and counting the open file descriptors (a directory read,
// linear in their number) runs at most once a runtimeSampleEvery.

import (
	"math"
	"runtime"
	"runtime/metrics"
	"sync"
	"time"
)

var processStart = time.Now()

const runtimeSampleEvery = time.Second

// the runtime/metrics read for a sample, in this order
const (
	rmHeapObjectsBytes = iota
	rmHeapUnusedBytes
	rmHeapObjects
	rmHeapLive
	rmHeapGoal
	rmMemoryTotal
	rmAllocBytes
	rmAllocObjects
	rmAllocTiny
	rmGCCycles
	rmGCPauses
	rmCPUGC
	rmCPUIdle
	rmCPUTotal
	rmGOMAXPROCS
	rmGOMEMLIMIT
	rmGOGC
	rmN
)

var runtimeMetricNames = [rmN]string{
	rmHeapObjectsBytes: "/memory/classes/heap/objects:bytes",
	rmHeapUnusedBytes:  "/memory/classes/heap/unused:bytes",
	rmHeapObjects:      "/gc/heap/objects:objects",
	rmHeapLive:         "/gc/heap/live:bytes",
	rmHeapGoal:         "/gc/heap/goal:bytes",
	rmMemoryTotal:      "/memory/classes/total:bytes",
	rmAllocBytes:       "/gc/heap/allocs:bytes",
	rmAllocObjects:     "/gc/heap/allocs:objects", // tiny blocks, not the tiny objects in them
	rmAllocTiny:        "/gc/heap/tiny/allocs:objects",
	rmGCCycles:         "/gc/cycles/total:gc-cycles",
	rmGCPauses:         "/sched/pauses/total/gc:seconds",
	rmCPUGC:            "/cpu/classes/gc/total:cpu-seconds",
	rmCPUIdle:          "/cpu/classes/idle:cpu-seconds",
	rmCPUTotal:         "/cpu/classes/total:cpu-seconds",
	rmGOMAXPROCS:       "/sched/gomaxprocs:threads",
	rmGOMEMLIMIT:       "/gc/gomemlimit:bytes",
	rmGOGC:             "/gc/gogc:percent",
}

// runtimeStats is the runtime section of /stats.
type runtimeStats struct {
	GoVersion     string `json:"go_version"`
	UptimeSeconds int64  `json:"uptime_seconds"` // of the process
	GOMAXPROCS    uint64 `json:"gomaxprocs"`
	GOMEMLIMIT    int64  `json:"gomemlimit_bytes"` // -1: no limit (exactJSON)
	GOGC          int64  `json:"gogc_percent"`     // -1: off

	Goroutines       int    `json:"goroutines"`         // runtime.NumGoroutine: the runtime's own not counted
	HeapObjectsBytes uint64 `json:"heap_objects_bytes"` // live objects and dead ones not yet swept (MemStats.HeapAlloc)
	HeapInuseBytes   uint64 `json:"heap_inuse_bytes"`   // spans in use (MemStats.HeapInuse)
	HeapObjects      uint64 `json:"heap_objects"`
	HeapLiveBytes    uint64 `json:"heap_live_bytes"`    // marked live by the last GC
	HeapGoalBytes    uint64 `json:"heap_goal_bytes"`    // where the next GC starts
	MemoryTotalBytes uint64 `json:"memory_total_bytes"` // all the runtime has mapped (MemStats.Sys)

	AllocBytesTotal     uint64  `json:"alloc_bytes_total"`
	AllocObjectsTotal   uint64  `json:"alloc_objects_total"`    // tiny ones included (MemStats.Mallocs)
	AllocBytesPerSecond float64 `json:"alloc_bytes_per_second"` // since the sample before
	AllocRateSeconds    float64 `json:"alloc_rate_seconds"`     // what alloc_bytes_per_second is over

	GCCycles        uint64     `json:"gc_cycles"`
	GCPauseSeconds  gcPauseQts `json:"gc_pause_seconds"`
	GCCPUFraction   float64    `json:"gc_cpu_fraction"`      // of the CPU time available (MemStats.GCCPUFraction)
	GCCPUOfBusyTime float64    `json:"gc_cpu_fraction_busy"` // of the CPU time used

	OpenFDs int   `json:"open_fds,omitempty"` // Linux; -1: not counted
	FDLimit int64 `json:"fd_limit,omitempty"` // Linux: RLIMIT_NOFILE, soft; -1: none (exactJSON)

	SampleAgeSeconds float64 `json:"sample_age_seconds"`

	gcPauseSum float64 // the pauses' total, estimated (/metrics: go_gc_duration_seconds_sum)
}

// exactJSON is n, or -1 when it is 2^53 or more: a JSON number past 2^53
// may not keep its value (a float64 holds integers exactly up to 2^53), and
// a limit that large means none (GOMEMLIMIT unset is math.MaxInt64,
// RLIM_INFINITY 2^64-1).
func exactJSON(n uint64) int64 {
	if n >= 1<<53 {
		return -1
	}
	return int64(n)
}

// gcPauseQts are quantiles of the collector's stop-the-world pauses since
// the start (two a cycle), bucket upper bounds of the runtime's histogram.
type gcPauseQts struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

var rtSampler struct {
	mu      sync.Mutex
	samples []metrics.Sample
	at      time.Time
	snap    runtimeStats
	reads   int // samples taken (tests)
}

// runtimeSnapshot is the runtime section at now: the sample taken within
// runtimeSampleEvery before, or a new one. A sample taken after now (the
// caller read the clock, then another poller took the lock and sampled) is
// as new as it gets: it is taken as of age 0, so r.at never goes back.
func runtimeSnapshot(now time.Time) runtimeStats {
	r := &rtSampler
	r.mu.Lock()
	defer r.mu.Unlock()
	if age := now.Sub(r.at); r.reads > 0 && age < runtimeSampleEvery {
		s := r.snap
		s.SampleAgeSeconds = max(age, 0).Seconds()
		return s
	}
	if r.samples == nil {
		r.samples = make([]metrics.Sample, rmN)
		for i := range r.samples {
			r.samples[i].Name = runtimeMetricNames[i]
		}
	}
	metrics.Read(r.samples)
	u := func(i int) uint64 {
		if v := r.samples[i].Value; v.Kind() == metrics.KindUint64 {
			return v.Uint64()
		}
		return 0
	}
	f := func(i int) float64 {
		if v := r.samples[i].Value; v.Kind() == metrics.KindFloat64 {
			return v.Float64()
		}
		return 0
	}
	s := runtimeStats{
		GoVersion:         runtime.Version(),
		UptimeSeconds:     int64(now.Sub(processStart).Seconds()),
		GOMAXPROCS:        u(rmGOMAXPROCS),
		GOMEMLIMIT:        exactJSON(u(rmGOMEMLIMIT)),
		GOGC:              int64(u(rmGOGC)),       // off is -1, read as a uint64
		Goroutines:        runtime.NumGoroutine(), // /sched/goroutines:goroutines counts the runtime's own too (go1.27)
		HeapObjectsBytes:  u(rmHeapObjectsBytes),
		HeapInuseBytes:    u(rmHeapObjectsBytes) + u(rmHeapUnusedBytes),
		HeapObjects:       u(rmHeapObjects),
		HeapLiveBytes:     u(rmHeapLive),
		HeapGoalBytes:     u(rmHeapGoal),
		MemoryTotalBytes:  u(rmMemoryTotal),
		AllocBytesTotal:   u(rmAllocBytes),
		AllocObjectsTotal: u(rmAllocObjects) + u(rmAllocTiny),
		GCCycles:          u(rmGCCycles),
	}
	// the alloc rate since the sample before (since the start for the first)
	prevAt, prevAlloc := processStart, uint64(0)
	if r.reads > 0 {
		prevAt, prevAlloc = r.at, r.snap.AllocBytesTotal
	}
	if d := now.Sub(prevAt).Seconds(); d > 0 && s.AllocBytesTotal >= prevAlloc {
		s.AllocBytesPerSecond, s.AllocRateSeconds = float64(s.AllocBytesTotal-prevAlloc)/d, d
	}
	if v := r.samples[rmGCPauses].Value; v.Kind() == metrics.KindFloat64Histogram {
		s.GCPauseSeconds = pauseQuantiles(v.Float64Histogram())
		s.gcPauseSum = pauseSum(v.Float64Histogram())
	}
	// the CPU classes are brought up to date at the end of each cycle
	if total := f(rmCPUTotal); total > 0 {
		s.GCCPUFraction = f(rmCPUGC) / total
		if busy := total - f(rmCPUIdle); busy > 0 {
			s.GCCPUOfBusyTime = f(rmCPUGC) / busy
		}
	}
	s.OpenFDs, s.FDLimit = openFDs()
	r.at, r.snap = now, s
	r.reads++
	return s
}

// pauseQuantiles reads quantiles off h: the upper bound of the bucket each
// falls in (the lower one for the last, unbounded bucket).
func pauseQuantiles(h *metrics.Float64Histogram) gcPauseQts {
	var total uint64
	for _, c := range h.Counts {
		total += c
	}
	if total == 0 {
		return gcPauseQts{}
	}
	bound := func(i int) float64 {
		if b := h.Buckets[i+1]; !math.IsInf(b, 1) {
			return b
		}
		return h.Buckets[i]
	}
	at := func(q float64) float64 {
		want := uint64(math.Ceil(q * float64(total)))
		var seen uint64
		for i, c := range h.Counts {
			if seen += c; seen >= want && c > 0 {
				return bound(i)
			}
		}
		return 0
	}
	var qs gcPauseQts
	qs.P50, qs.P90, qs.P99 = at(0.50), at(0.90), at(0.99)
	for i := len(h.Counts) - 1; i >= 0; i-- {
		if h.Counts[i] > 0 {
			qs.Max = bound(i)
			break
		}
	}
	return qs
}

// pauseSum estimates the total of the pauses in h: each bucket's count at
// its midpoint (the lower bound for an unbounded one). The runtime's
// buckets are 4 to a power of two, so each pause counts within an eighth of
// what it took, and the errors of many partly cancel.
func pauseSum(h *metrics.Float64Histogram) float64 {
	var sum float64
	for i, c := range h.Counts {
		if c == 0 {
			continue
		}
		lo, hi := h.Buckets[i], h.Buckets[i+1]
		switch {
		case math.IsInf(hi, 1):
			sum += float64(c) * lo
		case math.IsInf(lo, -1):
			sum += float64(c) * hi
		default:
			sum += float64(c) * (lo + hi) / 2
		}
	}
	return sum
}
