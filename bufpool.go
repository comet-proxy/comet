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
// reference until it no longer needs to retry; every upstream attempt's body
// reader holds one until the transport closes it.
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

func (bb *bodyBuf) retain() { bb.refs.Add(1) }

func (bb *bodyBuf) release() {
	if bb.refs.Add(-1) == 0 && bb.freed.CompareAndSwap(false, true) {
		for _, b := range bb.bufs {
			putBuf(b)
		}
		bb.bufs = nil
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
// buffers and its reservation live on until the last earlier reader closes.
// The caller must hold a reference on bb and use only the result afterwards.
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

type bodyReader struct {
	bb   *bodyBuf
	data []byte
	off  int
	once sync.Once
}

func (r *bodyReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func (r *bodyReader) Close() error {
	r.once.Do(r.bb.release)
	return nil
}

// reader returns a fresh reader over the current bytes; Close releases it.
func (bb *bodyBuf) reader() io.ReadCloser {
	bb.retain()
	return &bodyReader{bb: bb, data: bb.b}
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
