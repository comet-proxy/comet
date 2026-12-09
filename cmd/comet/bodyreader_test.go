package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// readTestBody reads src into a bodyBuf charged to bud, as readRequest does.
func readTestBody(t *testing.T, bud *budget, src []byte) *bodyBuf {
	t.Helper()
	bb, err := readBody(context.Background(), bytes.NewReader(src), int64(len(src)), 4<<20, bud, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return bb
}

// A reader gives back its reference with the last byte, not only on Close:
// HTTP/2 closes a request body only when the answer ends. The last
// reference clears the slices, Close afterwards changes nothing, and no
// reader can be had once the body is gone.
func TestBodyReaderDropsAtEnd(t *testing.T) {
	for _, size := range []int{0, 1, 100 << 10, 2 << 20} { // pooled and not
		bud := newBudget(8 << 20)
		src := bytes.Repeat([]byte("a"), size)
		bb := readTestBody(t, bud, src)
		r, err := bb.reader()
		if err != nil {
			t.Fatal(err)
		}
		bb.release() // the handler is done: only the reader holds the body
		if got := bud.inUse(); got != int64(size) {
			t.Fatalf("size %d: %d in use before the read", size, got)
		}
		var got []byte
		buf := make([]byte, 16<<10)
		for {
			n, err := r.Read(buf)
			got = append(got, buf[:n]...)
			if len(got) == size && bud.inUse() != 0 {
				t.Fatalf("size %d: every byte read, %d still in use", size, bud.inUse())
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got, src) {
			t.Fatalf("size %d: read %d bytes that differ", size, len(got))
		}
		if bb.b != nil || bb.whole != nil || bb.bufs != nil {
			t.Fatalf("size %d: released body still points at its bytes (b %d, whole %d, bufs %d)", size, len(bb.b), len(bb.whole), len(bb.bufs))
		}
		if n, err := r.Read(buf); n != 0 || err != io.EOF {
			t.Fatalf("size %d: read after the end: %d, %v", size, n, err)
		}
		r.Close()
		if got := bud.inUse(); got != 0 {
			t.Fatalf("size %d: %d in use after Close (released twice?)", size, got)
		}
		if _, err := bb.reader(); !errors.Is(err, errBodyReleased) {
			t.Fatalf("size %d: reader of a released body: %v", size, err)
		}
	}
}

// Close before the end gives the reference back; a read after it fails and
// touches nothing. Other readers keep the body.
func TestBodyReaderClosedEarly(t *testing.T) {
	bud := newBudget(1 << 20)
	src := bytes.Repeat([]byte("b"), 100<<10)
	bb := readTestBody(t, bud, src)
	r1, _ := bb.reader()
	r2, _ := bb.reader()
	bb.release()
	buf := make([]byte, 1000)
	if _, err := r1.Read(buf); err != nil {
		t.Fatal(err)
	}
	r1.Close()
	r1.Close()
	if n, err := r1.Read(buf); n != 0 || !errors.Is(err, errBodyClosed) {
		t.Fatalf("read after Close: %d, %v", n, err)
	}
	if got := bud.inUse(); got != int64(len(src)) {
		t.Fatalf("one reader left: %d in use, want %d", got, len(src))
	}
	scribble()
	got, err := io.ReadAll(r2)
	if err != nil || !bytes.Equal(got, src) {
		t.Fatalf("other reader: %d bytes, %v", len(got), err)
	}
	if got := bud.inUse(); got != 0 {
		t.Fatalf("%d in use after the last reader", got)
	}
}

// The transport may close a body from another goroutine while it reads it
// (HTTP/2 does, when a stream is reset). Under -race: no read races the
// release, every read either gets the body's bytes or fails, and the budget
// ends at 0.
func TestBodyReaderConcurrentClose(t *testing.T) {
	bud := newBudget(1 << 20)
	src := bytes.Repeat([]byte("c"), 64<<10)
	for i := 0; i < 200; i++ {
		bb := readTestBody(t, bud, src)
		r, _ := bb.reader()
		bb.release()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4<<10)
			for {
				n, err := r.Read(buf)
				if n > 0 && !bytes.Equal(buf[:n], src[:n]) {
					t.Errorf("read %d bytes that are not the body's", n)
				}
				if err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			r.Close()
			// the buffer just given back, taken and overwritten
			b := getBuf(len(src) + bodyHeadroom)
			b = b[:cap(b)]
			for j := range b {
				b[j] = '#'
			}
			putBuf(b)
		}()
		wg.Wait()
		if got := bud.inUse(); got != 0 {
			t.Fatalf("round %d: %d in use", i, got)
		}
	}
}

// sends: after the transport returned, every reader but the one of the
// request that was answered is closed (all of them on an error), and no
// replay can be had.
func TestSendsDone(t *testing.T) {
	for _, live := range []bool{true, false} {
		bud := newBudget(1 << 20)
		src := bytes.Repeat([]byte("d"), 10<<10)
		bb := readTestBody(t, bud, src)
		s := &sends{bb: bb}
		var rs []io.ReadCloser
		for i := 0; i < 3; i++ {
			r, err := s.next()
			if err != nil {
				t.Fatal(err)
			}
			rs = append(rs, r)
		}
		s.done(live)
		if _, err := s.next(); !errors.Is(err, errBodyReleased) {
			t.Fatalf("GetBody after done: %v", err)
		}
		bb.release() // the handler lets go after a 2xx
		for i, r := range rs {
			_, err := r.Read(make([]byte, 1))
			if open := live && i == len(rs)-1; open != (err == nil) {
				t.Fatalf("live %v: reader %d: %v", live, i, err)
			}
		}
		want := int64(0)
		if live {
			want = int64(len(src)) // the answered request's body, until sent
		}
		if got := bud.inUse(); got != want {
			t.Fatalf("live %v: %d in use, want %d", live, got, want)
		}
		_, _ = io.Copy(io.Discard, rs[len(rs)-1])
		if got := bud.inUse(); got != 0 {
			t.Fatalf("live %v: %d in use after the last read", live, got)
		}
	}
}
