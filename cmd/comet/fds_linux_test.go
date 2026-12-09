//go:build linux

package main

import (
	"os"
	"syscall"
	"testing"
)

// fdsListed is the number of entries os.ReadDir finds in /proc/self/fd,
// less the one it reads them with.
func fdsListed(t *testing.T) int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(ents) - 1
}

// The count of open descriptors, from the size of /proc/self/fd or from
// its entries, is what os.ReadDir lists there (read before and after:
// other goroutines may open or close one meanwhile).
func TestOpenFDs(t *testing.T) {
	var files []*os.File
	for range 50 {
		f, err := os.Open(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	before := fdsListed(t)
	n, limit := openFDs()
	listed := listFDs()
	after := fdsListed(t)
	for _, f := range files {
		f.Close()
	}
	closed, _ := openFDs()
	lo, hi := min(before, after), max(before, after)
	if n < lo || n > hi || listed < lo || listed > hi || closed > n-48 || limit == 0 {
		t.Fatalf("openFDs %d, listFDs %d (%d after closing 50), /proc/self/fd lists %d, then %d; limit %d",
			n, listed, closed, before, after, limit)
	}
}

// With every descriptor in use the count still comes (from Linux 6.2 on,
// from the size of /proc/self/fd), where listing the entries cannot open
// the directory: the soft limit is lowered to the lowest free descriptor.
func TestOpenFDsWhenExhausted(t *testing.T) {
	var st syscall.Stat_t
	if err := syscall.Stat("/proc/self/fd", &st); err != nil || st.Size == 0 {
		t.Skip("the size of /proc/self/fd is not the count here (Linux before 6.2)")
	}
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		t.Fatal(err)
	}
	exhausted := func() (n, listed int) {
		low, err := syscall.Open("/dev/null", syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		syscall.Close(low) // the next open would get it
		lim := rl
		lim.Cur = uint64(low)
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
				t.Errorf("restoring the fd limit: %v", err)
			}
		}()
		n, _ = openFDs()
		return n, listFDs()
	}
	for try := 0; ; try++ {
		before := fdsListed(t)
		n, listed := exhausted()
		after := fdsListed(t)
		if listed != -1 { // a descriptor below the limit was closed meanwhile
			if try < 5 {
				continue
			}
			t.Fatalf("listFDs %d with the descriptors used up: no test", listed)
		}
		if n < min(before, after) || n > max(before, after) {
			t.Fatalf("openFDs %d with the descriptors used up, /proc/self/fd lists %d, then %d", n, before, after)
		}
		return
	}
}
