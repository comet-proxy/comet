package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Both instances sweep the shared image directory, often at once. The other
// instance removes entries between this one's listing and its removals: what
// it removed counts as removed here, so together they remove the oldest
// entries over the cap and no more.
func TestImgSharedSweepTogether(t *testing.T) {
	t.Parallel()
	const n, size, want = 15, 100, 10
	for _, tc := range []struct {
		name     string
		maxBytes int64
		maxFiles int
	}{{"bytes", want * size, 1 << 20}, {"files", 1 << 40, want}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			a, b := newImgShared(base), newImgShared(base)
			now := time.Now()
			for i := range n {
				p := filepath.Join(a.dir, fmt.Sprintf("%02d.img", i))
				if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
					t.Fatal(err)
				}
				mt := now.Add(time.Duration(i-n) * time.Minute) // 00 is the oldest
				if err := os.Chtimes(p, mt, mt); err != nil {
					t.Fatal(err)
				}
			}
			keep, total := a.scan(now)
			if len(keep) != n || total != n*size {
				t.Fatalf("listed %d files, %d bytes", len(keep), total)
			}
			kb, tb := b.scan(now)
			trimImgShared(kb, tb, tc.maxBytes, tc.maxFiles)
			trimImgShared(keep, total, tc.maxBytes, tc.maxFiles)
			left, _ := filepath.Glob(filepath.Join(a.dir, "*.img"))
			if len(left) != want {
				t.Fatalf("%d files left, want %d", len(left), want)
			}
			for i, p := range left {
				if got, w := filepath.Base(p), fmt.Sprintf("%02d.img", n-want+i); got != w {
					t.Fatalf("kept %s, want %s", got, w)
				}
			}
		})
	}
}
