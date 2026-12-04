package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// imgShared keeps shrunk images where the instances share them (img/ under
// COMET_SHARED_DIR). Clients spread the turns of a conversation over the
// instances; with only the in-memory cache each one shrinks the same image
// again. Shrinking is the costliest thing comet does.
//
// Files say nothing to a reader without the original image: the name is a
// hash of a hash of it, and the content is sealed (AES-256-GCM) with a key
// derived from it. The cache key also names the encoder (tool or go) and an
// algorithm version, since they give different bytes.
type imgShared struct {
	dir      string
	written  atomic.Int64 // bytes put since the last sweep
	sweeping atomic.Bool
}

// The directory is tmpfs in the systemd units, and tmpfs pages count against
// the memory cgroup of whoever wrote them (MemoryMax=512M there, next to a
// 384 MiB heap): hence the small cap, also checked after each write.
const (
	imgSharedIdle     = time.Hour
	imgSharedMaxBytes = 64 << 20
	imgSharedMaxFiles = 2048
	imgAlgoVersion    = 3 // bump when shrinking gives different bytes
)

var (
	imgSharedCur     atomic.Pointer[imgShared] // nil: off
	imgCacheHits     atomic.Uint64             // this instance's memory
	imgCacheShared   atomic.Uint64             // another instance's result
	imgCacheComputed atomic.Uint64
)

func newImgShared(base string) *imgShared {
	if base == "" {
		return nil
	}
	dir := filepath.Join(base, "img")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logEvent("shared image cache disabled", "dir", dir, "err", err.Error())
		return nil
	}
	return &imgShared{dir: dir}
}

func (c *imgShared) paths(k [32]byte, enc string) (file string, aead cipher.AEAD) {
	id := string(k[:]) + "\x00" + enc + "\x00" + strconv.Itoa(imgAlgoVersion)
	name := sha256.Sum256([]byte("comet/img/name\x00" + id))
	key := sha256.Sum256([]byte("comet/img/key\x00" + id))
	block, _ := aes.NewCipher(key[:])
	aead, _ = cipher.NewGCM(block)
	return filepath.Join(c.dir, hex.EncodeToString(name[:])+".img"), aead
}

// get returns the stored result ("" = cannot be shrunk) and marks it used.
func (c *imgShared) get(k [32]byte, enc string) (string, bool) {
	if c == nil {
		return "", false
	}
	file, aead := c.paths(k, enc)
	fi, err := os.Stat(file)
	if err != nil || time.Since(fi.ModTime()) > imgSharedIdle {
		return "", false
	}
	b, err := os.ReadFile(file)
	ns := aead.NonceSize()
	if err != nil || len(b) < ns {
		return "", false
	}
	plain, err := aead.Open(nil, b[:ns], b[ns:], []byte(filepath.Base(file)))
	if err != nil {
		return "", false
	}
	if time.Since(fi.ModTime()) > time.Minute { // in use: keep it past the idle sweep
		now := time.Now()
		_ = os.Chtimes(file, now, now)
	}
	return string(plain), true
}

func (c *imgShared) put(k [32]byte, enc, v string) {
	if c == nil {
		return
	}
	file, aead := c.paths(k, enc)
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(v)+aead.Overhead())
	_, _ = rand.Read(nonce)
	sealed := aead.Seal(nonce, nonce, []byte(v), []byte(filepath.Base(file)))
	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return
	}
	_, err = tmp.Write(sealed)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), file)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return
	}
	// enforce the cap between the periodic sweeps too
	if c.written.Add(int64(len(sealed))) > imgSharedMaxBytes/4 && c.sweeping.CompareAndSwap(false, true) {
		go func() {
			defer c.sweeping.Store(false)
			c.sweep(time.Now())
		}()
	}
}

// sweep drops entries unused for imgSharedIdle and stray temp files, then the
// oldest entries while there are more than imgSharedMaxBytes or
// imgSharedMaxFiles. Every instance runs it; removing twice is harmless.
func (c *imgShared) sweep(now time.Time) {
	if c == nil {
		return
	}
	c.written.Store(0)
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type fe struct {
		path string
		mod  time.Time
		size int64
	}
	var keep []fe
	var total int64
	for _, d := range ents {
		n := d.Name()
		if !strings.HasSuffix(n, ".img") && !strings.HasPrefix(n, ".tmp-") {
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue
		}
		p := filepath.Join(c.dir, n)
		if now.Sub(info.ModTime()) > imgSharedIdle || (strings.HasPrefix(n, ".tmp-") && now.Sub(info.ModTime()) > 10*time.Minute) {
			os.Remove(p)
			continue
		}
		if strings.HasSuffix(n, ".img") {
			keep = append(keep, fe{p, info.ModTime(), info.Size()})
			total += info.Size()
		}
	}
	if total <= imgSharedMaxBytes && len(keep) <= imgSharedMaxFiles {
		return
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].mod.Before(keep[j].mod) })
	files := len(keep)
	for _, f := range keep {
		if total <= imgSharedMaxBytes && files <= imgSharedMaxFiles {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
			files--
		}
	}
}
