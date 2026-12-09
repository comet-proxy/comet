package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Tiered buffer pools. Buffers larger than the largest tier are allocated
// directly and dropped after use so the pool never pins big chunks.
var tiers = [...]int{16 << 10, 64 << 10, 256 << 10, 1 << 20}
var tierPools [len(tiers)]sync.Pool

func getBuf(n int) []byte {
	for i, sz := range tiers {
		if n <= sz {
			if p, _ := tierPools[i].Get().(*[]byte); p != nil {
				return (*p)[:0]
			}
			return make([]byte, 0, sz)
		}
	}
	return make([]byte, 0, n)
}

func putBuf(b []byte) {
	c := cap(b)
	for i, sz := range tiers {
		if c == sz {
			b = b[:0]
			tierPools[i].Put(&b)
			return
		}
	}
}

// copyBufs are the 32 KiB buffers used by the response relay.
var copyBufs = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// budget caps the bytes of request bodies held in memory at once.
type budget struct {
	mu   sync.Mutex
	used int64
	max  int64
	wake chan struct{} // closed and replaced on every release
}

func newBudget(max int64) *budget { return &budget{max: max, wake: make(chan struct{})} }

var errBudget = errors.New("request body budget exhausted")

func (b *budget) acquire(ctx context.Context, n int64, wait time.Duration) error {
	if n > b.max {
		return errBudget
	}
	var timer *time.Timer
	for {
		b.mu.Lock()
		if b.used+n <= b.max {
			b.used += n
			b.mu.Unlock()
			if timer != nil {
				timer.Stop()
			}
			return nil
		}
		ch := b.wake
		b.mu.Unlock()
		if timer == nil {
			timer = time.NewTimer(wait)
		}
		select {
		case <-ch:
		case <-timer.C:
			return errBudget
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (b *budget) release(n int64) {
	if n == 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	close(b.wake)
	b.wake = make(chan struct{})
	b.mu.Unlock()
}

// resize adjusts a reservation from old to new bytes without waiting.
func (b *budget) resize(old, new int64) {
	if old == new {
		return
	}
	b.mu.Lock()
	b.used += new - old
	if new < old {
		close(b.wake)
		b.wake = make(chan struct{})
	}
	b.mu.Unlock()
}

func (b *budget) inUse() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// bodyBuf is a reference-counted request body. The handler holds one
// reference until it can no longer send the body again (a 2xx answer's
// headers, or the handler is done); every reader handed to the transport
// holds one until it has given out the last byte or is closed, whichever
// comes first. HTTP/2 closes a request body only when the response stream
// ends, so a body that waited for Close stayed in memory and in the budget
// for as long as its answer streamed.
type bodyBuf struct {
	b     []byte // current bytes sent upstream (may be an edited copy)
	bufs  [][]byte
	refs  atomic.Int32
	cost  int64
	bud   *budget
	freed atomic.Bool
	// A body read by readBody lies bodyHeadroom bytes into its buffer, so an
	// edit can grow it at the front without a copy (editInPlace). Then
	// b == whole[room:room+len(b)]; otherwise whole is nil and room 0. bufs,
	// not b, is what goes back to the pool: putBuf finds the tier by the
	// capacity of the whole buffer.
	whole []byte
	room  int
}

// retain adds a reference. The caller must hold one already.
func (bb *bodyBuf) retain() { bb.refs.Add(1) }

// tryRetain adds a reference unless the last one is gone (the bytes may be
// back in the pool), for a caller that holds none itself.
func (bb *bodyBuf) tryRetain() bool {
	for {
		n := bb.refs.Load()
		if n <= 0 {
			return false
		}
		if bb.refs.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// release drops a reference. The last one gives the buffers back to the
// pool and the reservation back to the budget, and clears the slices: a
// deferred closure or a request's GetBody may keep bb itself reachable for
// as long as the answer streams, and must not keep the bytes with it.
func (bb *bodyBuf) release() {
	if bb.refs.Add(-1) == 0 && bb.freed.CompareAndSwap(false, true) {
		for _, b := range bb.bufs {
			putBuf(b)
		}
		bb.bufs, bb.b, bb.whole, bb.room = nil, nil, nil, 0
		if bb.bud != nil {
			bb.bud.release(bb.cost)
		}
	}
}

// replace swaps the body for out (a translated copy): the old pooled buffers
// go back to the pool at once and the budget reservation follows len(out).
// Only valid while the caller holds the sole reference.
func (bb *bodyBuf) replace(out []byte) {
	for _, b := range bb.bufs {
		putBuf(b)
	}
	bb.bufs = append(bb.bufs[:0], out)
	if bb.bud != nil {
		bb.bud.resize(bb.cost, int64(len(out)))
	}
	bb.cost = int64(len(out))
	bb.b, bb.whole, bb.room = out, nil, 0
}

// front returns the body together with the free bytes in front of it: buf
// ends where the body ends and the body starts at buf[off]. Without headroom
// buf is the body and off 0.
func (bb *bodyBuf) front() (buf []byte, off int) {
	if bb.whole == nil {
		return bb.b, 0
	}
	return bb.whole[:bb.room+len(bb.b)], bb.room
}

// extendFront makes the body start at start, an offset into front()'s buf
// at or before the current one (the bytes in between are written by the
// caller), and charges the extra bytes to the budget without waiting: they
// are at most bodyHeadroom. Only valid while the caller holds the sole
// reference.
func (bb *bodyBuf) extendFront(start int) {
	if bb.whole == nil || start == bb.room {
		return
	}
	n := bb.room - start
	bb.b = bb.whole[start : bb.room+len(bb.b)]
	bb.room = start
	if bb.bud != nil {
		bb.bud.resize(bb.cost, bb.cost+int64(n))
	}
	bb.cost += int64(n)
}

// swap is replace for the retry paths, where an earlier attempt's reader may
// still be read by the transport (HTTP/2 can answer before the request body
// is sent): it returns a new body holding nb (not pooled), charged to the same
// budget without waiting, and drops the caller's reference on bb. bb, its
// buffers and its reservation live on until the last earlier reader is done
// (read to the end or closed). The caller must hold a reference on bb and use
// only the result afterwards.
func (bb *bodyBuf) swap(nb []byte) *bodyBuf {
	n := &bodyBuf{b: nb, bud: bb.bud, cost: int64(len(nb))}
	n.refs.Store(1)
	if n.bud != nil {
		n.bud.resize(0, n.cost)
	}
	bb.release()
	return n
}

// own registers an extra pooled buffer to free together with the body.
func (bb *bodyBuf) own(b []byte) { bb.bufs = append(bb.bufs, b) }

// bodyReader is one copy of the body handed to the transport. It drops its
// reference as soon as it has given out the last byte, or when it is closed
// before that; the transport may close it from another goroutine while it
// reads (HTTP/2 does), hence the mutex. A read after Close fails rather than
// touch bytes that may be back in the pool.
type bodyReader struct {
	mu     sync.Mutex
	bb     *bodyBuf // nil once the reference is dropped
	data   []byte
	off    int
	closed bool
}

var (
	errBodyClosed   = errors.New("request body reader closed")
	errBodyReleased = errors.New("request body already released")
)

func (r *bodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errBodyClosed
	}
	if r.off >= len(r.data) {
		r.drop()
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	if r.off == len(r.data) {
		r.drop() // all of it is with the transport now
	}
	return n, nil
}

func (r *bodyReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.drop()
	r.mu.Unlock()
	return nil
}

// drop gives back the reader's reference, once. r.mu is held.
func (r *bodyReader) drop() {
	if r.bb != nil {
		r.bb.release()
		r.bb, r.data = nil, nil
	}
}

// reader returns a fresh reader over the current bytes, holding a reference
// of its own until it is read to the end or closed. It fails once the last
// reference is gone; a caller that holds one never sees that.
func (bb *bodyBuf) reader() (*bodyReader, error) {
	if !bb.tryRetain() {
		return nil, errBodyReleased
	}
	return &bodyReader{bb: bb, data: bb.b}, nil
}

// sends hands out the readers of one upstream attempt: the request's own
// body and every replay the transport asks for through GetBody (HTTP/2 after
// GOAWAY or REFUSED_STREAM, a reused connection that died, a 307 or 308).
// The transport closes every body it sends, but not always one it took from
// GetBody and then had nowhere to send: HTTP/2 drops such a replay when no
// connection is left to retry on (net/http then asks for another) and when
// the request's context ends during its backoff. That reader would hold its
// reference, and the body's reservation, for good; done closes it.
type sends struct {
	bb   *bodyBuf
	mu   sync.Mutex
	rs   []*bodyReader
	over bool
}

// next is the attempt's GetBody. The attempt's caller holds a reference on
// the body until done, so it does not fail before.
func (s *sends) next() (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return nil, errBodyReleased
	}
	r, err := s.bb.reader()
	if err != nil {
		return nil, err
	}
	s.rs = append(s.rs, r)
	return r, nil
}

// done ends the attempt once the transport has returned: it asks for no
// replay after that. With live set (it returned a response) the last reader
// handed out is the body of the request that was answered, which the
// transport may still be sending; it is left to the transport. Every other
// reader belongs to a request that is over and is closed (a no-op for the
// ones the transport closed or read to the end).
func (s *sends) done(live bool) {
	s.mu.Lock()
	rs := s.rs
	s.rs, s.over = nil, true
	s.mu.Unlock()
	if live && len(rs) > 0 {
		rs = rs[:len(rs)-1]
	}
	for _, r := range rs {
		r.Close()
	}
}

var errTooLarge = errors.New("request body too large")

// bodyHeadroom is the room readBody leaves in front of a body for edits that
// grow it near the start: the prompt_cache_key member (about 45 bytes), the
// brackets around a string stop or embeddings input.
const bodyHeadroom = 64

// readBody reads at most max bytes into a pooled buffer, bodyHeadroom bytes
// in, reserving budget for the body bytes.
func readBody(ctx context.Context, r io.Reader, contentLength, max int64, bud *budget, wait time.Duration) (*bodyBuf, error) {
	if contentLength > max {
		return nil, errTooLarge
	}
	// Without a length, reserve as the buffer grows: reserving max up front
	// let a few stalled chunked uploads hold the whole budget.
	reserve := contentLength
	if reserve < 0 {
		reserve = min(16<<10, max+1)
	}
	if bud != nil {
		if err := bud.acquire(ctx, reserve, wait); err != nil {
			return nil, err
		}
	}
	bb := &bodyBuf{cost: reserve, bud: bud}
	bb.refs.Store(1)
	const h = bodyHeadroom
	var buf []byte // the whole buffer: h bytes of headroom, then the body
	if contentLength >= 0 {
		buf = getBuf(int(contentLength) + h)[:int(contentLength)+h]
		if _, err := io.ReadFull(r, buf[h:]); err != nil {
			bb.own(buf)
			bb.release()
			return nil, err
		}
	} else {
		buf = getBuf(16 << 10)[:h]
		for {
			if len(buf) == cap(buf) {
				nb := getBuf(int(min(int64(cap(buf))*2, max+1+h)))
				if grow := int64(cap(nb)) - bb.cost; grow > 0 && bud != nil {
					if err := bud.acquire(ctx, grow, wait); err != nil {
						putBuf(nb)
						bb.own(buf)
						bb.release()
						return nil, err
					}
					bb.cost += grow
				}
				nb = append(nb, buf...)
				putBuf(buf)
				buf = nb
			}
			n, err := r.Read(buf[len(buf):cap(buf)])
			buf = buf[:len(buf)+n]
			if int64(len(buf)-h) > max {
				bb.own(buf)
				bb.release()
				return nil, errTooLarge
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				bb.own(buf)
				bb.release()
				return nil, err
			}
		}
		// give back the unused part of the reservation
		if bud != nil {
			bud.release(bb.cost - int64(len(buf)-h))
			bb.cost = int64(len(buf) - h)
		}
	}
	bb.own(buf)
	bb.b, bb.whole, bb.room = buf[h:], buf, h
	return bb, nil
}

// bodyStall bounds how long a request body may go without progress. The
// header timeout does not cover the body, and a body holds budget while it
// is read.
const bodyStall = 30 * time.Second

// stallReader extends the connection's read deadline on every read, so a
// slow but moving upload is fine and a stalled one fails.
type stallReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (s *stallReader) Read(p []byte) (int, error) {
	_ = s.rc.SetReadDeadline(time.Now().Add(bodyStall))
	return s.r.Read(p)
}

// readRequest reads r's body through readBody with the stall deadline set,
// and clears the deadline afterwards (the connection may be reused).
func (s *server) readRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) (*bodyBuf, error) {
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	return readBody(ctx, &stallReader{r: r.Body, rc: rc}, r.ContentLength, s.cfg.MaxBody, s.bud, 5*time.Second)
}
