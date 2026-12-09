package main

// What the tools of Gemini requests translate to, kept by their bytes
// (DESIGN.md 13.19). An agent sends the same tools array on every turn, and
// counting its values (readGemini) and parsing, cleaning and writing its
// schemas is most of what translating such a request costs: 50 realistic
// declarations (81 KB) took 5 ms and allocated 1.4 MB, 200 (315 KB) 23 ms
// and 5.8 MB, against microseconds for the rest of a short conversation.
//
// Both depend on the bytes of tools and nothing else, the declarations
// also on whether the Gemini rules apply (an entry has one slot for each):
// toolConfig, the emulated search tool and the upstream names are applied
// per request after it (tools), the names by giving t.names the declared
// names in the same order, so the calls in the history are named as before.
// The key is the SHA-256 of the bytes of tools, taken once per request by
// readGemini, as imgCache and convCache key theirs.
//
// Limits (13.18) are kept per request. The count of values in tools is the
// count readGemini would make (it stops past gemMaxSchemaValues either way);
// toolConfig and generationConfig are counted after it as before. A hit on
// the declarations is charged what the walk took of schemaWork when it ran,
// so whether a request passes, and what its responseSchema has left, do not
// depend on the cache; when the request's budget does not cover it, the
// tools are translated again and run out where they would have. Only walks
// that did not run out are kept.
//
// Entries change only under the lock and what they point to is read-only.
// The lock is held for the lookup and the insert, not while counting or
// translating: two requests that miss on the same tools both translate
// them, and the first one kept stays. The least recently used entries go
// first past toolCacheMaxBytes or toolCacheMaxEntries.

import (
	"container/list"
	"crypto/sha256"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

const (
	toolCacheMinTools   = 1 << 10  // bytes of tools; smaller ones take tens of µs
	toolCacheMaxTools   = 4 << 20  // bytes of tools, and of an entry; larger ones are done each time
	toolCacheMaxBytes   = 32 << 20 // all entries
	toolCacheMaxEntries = 1024
	// an entry without its declarations: itself, its list element (48 bytes
	// as allocated) and its share of the map (a 40-byte slot and a control
	// byte, at a load between 7/16 and 7/8: up to about 96)
	toolCacheEntryCost = int(unsafe.Sizeof(toolCacheEntry{})) + 48 + 96
)

type toolCacheEntry struct {
	key    [32]byte
	decls  [2]*toolDecls // translated without (0) and with (1) the Gemini rules; nil: not yet
	values int           // valueCount of tools (at most gemMaxSchemaValues+1); -1: not counted
	cost   int
}

var toolCache = struct {
	mu        sync.Mutex
	m         map[[32]byte]*list.Element // of *toolCacheEntry
	lru       list.List                  // most recently used first
	bytes     int
	hits      atomic.Uint64
	misses    atomic.Uint64
	evictions atomic.Uint64
}{m: map[[32]byte]*list.Element{}}

// toolCacheable reports whether tools of n bytes go through toolCache.
func toolCacheable(n int) bool { return n >= toolCacheMinTools && n <= toolCacheMaxTools }

func toolCacheKey(tools []byte) [32]byte { return sha256.Sum256(tools) }

func rulesSlot(gemini bool) int {
	if gemini {
		return 1
	}
	return 0
}

// toolValues is what valueCount counts in the tools at sp, from toolCache
// when the body has a key (g.keyed) and the cache counted them.
func (g *gemBody) toolValues(sp span) int {
	if g.keyed {
		c := &toolCache
		c.mu.Lock()
		e := c.m[g.toolsKey]
		if e != nil && e.Value.(*toolCacheEntry).values >= 0 {
			c.lru.MoveToFront(e)
			n := e.Value.(*toolCacheEntry).values
			c.mu.Unlock()
			return n
		}
		c.mu.Unlock()
	}
	vc := valueCount{b: g.in, max: gemMaxSchemaValues}
	vc.schemaValues(sp, span{}, span{})
	if g.keyed {
		c := &toolCache
		c.mu.Lock()
		if e := c.m[g.toolsKey]; e != nil && e.Value.(*toolCacheEntry).values < 0 {
			e.Value.(*toolCacheEntry).values = vc.n
		}
		c.mu.Unlock()
	}
	return vc.n
}

// toolDecls is readToolDecls for the request's tools at sp, from toolCache
// when it holds them and t.work covers what they took.
func (t *gtr) toolDecls(sp span, gemini bool) *toolDecls {
	if !t.keyed || t.o.noToolCache {
		return readToolDecls(t.b, sp, gemini, &t.work)
	}
	if d := toolCacheGet(t.toolsKey, gemini); d != nil && d.units <= t.work.left && d.out <= t.work.out {
		t.work.left -= d.units
		t.work.out -= d.out
		for _, name := range d.unconverged {
			logEvent("schema cleaning did not converge", "function", name)
		}
		toolCache.hits.Add(1)
		return d
	}
	toolCache.misses.Add(1)
	d := readToolDecls(t.b, sp, gemini, &t.work)
	if d != nil {
		toolCachePut(t.toolsKey, gemini, d, t.toolValues)
	}
	return d
}

func toolCacheGet(key [32]byte, gemini bool) *toolDecls {
	c := &toolCache
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[key]
	if e == nil {
		return nil
	}
	c.lru.MoveToFront(e)
	return e.Value.(*toolCacheEntry).decls[rulesSlot(gemini)]
}

// declsCost is about what d holds, itself included.
func declsCost(d *toolDecls) int {
	n := int(unsafe.Sizeof(*d)) + cap(d.schemas) + cap(d.decls)*int(unsafe.Sizeof(toolDecl{})) + len(d.builtin) + cap(d.unconverged)*16
	for _, dc := range d.decls {
		n += len(dc.name)
	}
	for _, s := range d.unconverged {
		n += len(s)
	}
	return n
}

// toolCachePut keeps a copy of d, sized to fit, in the slot for gemini of
// the entry for key, and values (when counted, >= 0). An entry larger than
// toolCacheMaxTools is not kept.
func toolCachePut(key [32]byte, gemini bool, d *toolDecls, values int) {
	k := *d
	k.decls = slices.Clone(d.decls)
	k.schemas = slices.Clone(d.schemas)
	k.unconverged = slices.Clone(d.unconverged)
	cost := declsCost(&k)
	slot := rulesSlot(gemini)
	c := &toolCache
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.m[key]
	if el == nil {
		if toolCacheEntryCost+cost > toolCacheMaxTools {
			return
		}
		el = c.lru.PushFront(&toolCacheEntry{key: key, values: -1, cost: toolCacheEntryCost})
		c.m[key] = el
		c.bytes += toolCacheEntryCost
	} else {
		c.lru.MoveToFront(el)
	}
	e := el.Value.(*toolCacheEntry)
	if e.values < 0 {
		e.values = values
	}
	if e.decls[slot] == nil && e.cost+cost <= toolCacheMaxTools { // else translated meanwhile by another request: the same
		e.decls[slot] = &k
		e.cost += cost
		c.bytes += cost
	}
	for c.lru.Len() > 1 && (c.lru.Len() > toolCacheMaxEntries || c.bytes > toolCacheMaxBytes) {
		old := c.lru.Remove(c.lru.Back()).(*toolCacheEntry)
		delete(c.m, old.key)
		c.bytes -= old.cost
		c.evictions.Add(1)
	}
}

// toolCacheStats is the tool_schema_cache section of /stats.
func toolCacheStats() map[string]uint64 {
	c := &toolCache
	c.mu.Lock()
	entries, size := c.lru.Len(), c.bytes
	c.mu.Unlock()
	return map[string]uint64{
		"hits":      c.hits.Load(),
		"misses":    c.misses.Load(),
		"evictions": c.evictions.Load(),
		"entries":   uint64(entries),
		"bytes":     uint64(size),
	}
}
