package main

import "testing"

// BenchmarkScanRequestParts splits the work of BenchmarkScanRequestReal: the
// top-level scan alone (scanTopEnds, with the keys and walk scanRequest
// uses), the marker pass alone (scanMarks, with the group scanRequest asks
// for when nothing else did), and the one pass that does both
// (scanTopMarks), which is what scanRequest runs (DESIGN.md 6.8).
func BenchmarkScanRequestParts(b *testing.B) {
	for _, c := range realBodies(5 << 20) {
		if c.ep == epGemini {
			continue
		}
		want := imageMark(c.ep)
		b.Run(benchName(c)+"/top", func(b *testing.B) {
			b.SetBytes(int64(len(c.body)))
			var m [kCount]member
			var ends [kCount]arrEnds
			for i := 0; i < b.N; i++ {
				if !scanTopEnds(c.body, m[:], ends[:], topWalk, topKeys[:]...) {
					b.Fatal("scan")
				}
			}
		})
		b.Run(benchName(c)+"/marks", func(b *testing.B) {
			b.SetBytes(int64(len(c.body)))
			for i := 0; i < b.N; i++ {
				scanMarks(c.body, want)
			}
		})
		b.Run(benchName(c)+"/both", func(b *testing.B) {
			b.SetBytes(int64(len(c.body)))
			var m [kCount]member
			var ends [kCount]arrEnds
			ref := scanMarks(c.body, want)
			for i := 0; i < b.N; i++ {
				if got, ok := scanTopMarks(c.body, m[:], ends[:], topWalk, want, topKeys[:]...); !ok || got != ref {
					b.Fatal(got, ok)
				}
			}
		})
	}
}
