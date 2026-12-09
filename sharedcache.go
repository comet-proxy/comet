package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// sharedCache keeps each account's Copilot credential and model list in a
// directory the instances share (COMET_SHARED_DIR; the systemd units use
// /run/comet, which is tmpfs). An instance that starts, or sees a token for
// the first time, takes them from there instead of exchanging the token and
// fetching the catalog again: after a swap clients find the new instances warm.
//
// A file holds nothing a reader without the GitHub token can use. Its name is
// a hash of the token, and its content is sealed (AES-256-GCM) with a key
// derived from the token, so it opens only for a request that presents the
// token itself, which is worth more than anything inside.
//
// Writes take the directory's lock (.lock) and rename a complete temp file
// into place, so reads take no lock and never see a partial file. The lock is
// waited for at most sharedLockWait (lockFile): an instance stuck while
// holding it (stopped, frozen, about to be killed by its watchdog) must not
// stall the requests that refresh a credential or load a catalog, nor those
// queued behind them on the account. Without the lock nothing is written: the
// instance keeps what it has in memory and the others fetch for themselves.
type sharedCache struct {
	dir  string
	lock lockBound // zero: sharedLockWait, sharedLockSkip
}

// lockBound bounds the wait for a shared directory's lock (lockFile): wait at
// most wait, and after a wait that ran out, for skip, try once without
// waiting. Zero fields take sharedLockWait and sharedLockSkip.
type lockBound struct{ wait, skip time.Duration }

// The lock is held only while a small file is written: a wait of seconds
// means the holder is stuck.
const (
	sharedLockWait = 2 * time.Second
	sharedLockSkip = 10 * time.Second
)

var (
	// waits for a shared directory's lock that ran out, one per caller: an
	// episode that finds several callers waiting counts each of them
	sharedLockTimeouts atomic.Uint64
	// operations within a skip whose one try found the lock held, and that
	// went on without it: an update or store that wrote nothing, a remove
	// that deleted unlocked
	sharedLockSkips atomic.Uint64
)

type sharedEntry struct {
	Bearer    string          `json:"bearer,omitempty"`
	APIBase   string          `json:"api_base,omitempty"`
	RefreshAt int64           `json:"refresh_at,omitempty"` // unix nanos
	Exchanged bool            `json:"exchanged,omitempty"`  // OAuth token used through the exchange
	Models    json.RawMessage `json:"models,omitempty"`     // /models body as Copilot sent it
	ModelsAt  int64           `json:"models_at,omitempty"`
}

// sharedIdle is how long an entry no instance rewrites stays (credential
// refreshes and catalog reloads rewrite the entries in use).
const sharedIdle = 2 * time.Hour

func newSharedCache(dir string) *sharedCache {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logEvent("shared cache disabled", "dir", dir, "err", err.Error())
		return nil
	}
	return &sharedCache{dir: dir}
}

func (c *sharedCache) paths(gh string) (file string, aead cipher.AEAD) {
	name := sha256.Sum256([]byte("comet/shared/name\x00" + gh))
	key := sha256.Sum256([]byte("comet/shared/key\x00" + gh))
	block, _ := aes.NewCipher(key[:])
	aead, _ = cipher.NewGCM(block)
	return filepath.Join(c.dir, hex.EncodeToString(name[:])+".acct"), aead
}

func (c *sharedCache) load(gh string) (sharedEntry, bool) {
	var e sharedEntry
	if c == nil {
		return e, false
	}
	file, aead := c.paths(gh)
	b, err := os.ReadFile(file)
	ns := aead.NonceSize()
	if err != nil || len(b) < ns {
		return e, false
	}
	plain, err := aead.Open(nil, b[:ns], b[ns:], []byte(filepath.Base(file)))
	if err != nil || json.Unmarshal(plain, &e) != nil {
		return sharedEntry{}, false
	}
	return e, true
}

// update applies fn to the stored entry (empty when there is none) and writes
// it back atomically, under a lock all instances take, so a credential and a
// model list written at once both survive. When the wait for the lock runs
// out nothing is written (fn is not called): written unlocked, the entry
// could be overwritten with the holder's older copy once it resumes.
func (c *sharedCache) update(gh string, fn func(*sharedEntry)) {
	if c == nil {
		return
	}
	unlock, ok := lockFile(filepath.Join(c.dir, ".lock"), c.lock)
	if !ok {
		return
	}
	defer unlock()
	e, _ := c.load(gh)
	fn(&e)
	plain, err := json.Marshal(e)
	if err != nil {
		return
	}
	file, aead := c.paths(gh)
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(plain)+aead.Overhead())
	_, _ = rand.Read(nonce)
	sealed := aead.Seal(nonce, nonce, plain, []byte(filepath.Base(file)))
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
	}
}

// remove deletes the entry (a credential GitHub or Copilot refused). When
// the wait for the lock runs out it deletes all the same: a delete leaves no
// partial file, and the most an update running meanwhile can do is write the
// entry back, which is what skipping the delete would leave. The lock only
// orders the delete after such an update.
func (c *sharedCache) remove(gh string) {
	if c == nil {
		return
	}
	if unlock, ok := lockFile(filepath.Join(c.dir, ".lock"), c.lock); ok {
		defer unlock()
	}
	file, _ := c.paths(gh)
	os.Remove(file)
}

// sweep deletes entries no instance has written for sharedIdle, and stray temp files.
func (c *sharedCache) sweep(now time.Time) {
	if c == nil {
		return
	}
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	for _, d := range ents {
		n := d.Name()
		if !strings.HasSuffix(n, ".acct") && !strings.HasPrefix(n, ".tmp-") {
			continue
		}
		if info, err := d.Info(); err == nil && now.Sub(info.ModTime()) > sharedIdle {
			os.Remove(filepath.Join(c.dir, n))
		}
	}
}
