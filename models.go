package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"
)

type modelRow struct {
	id        string
	mask      uint8 // 0 = catalog did not say (no supported_endpoints)
	maxPrompt int64
	raw       json.RawMessage
}

// catalog is one client account's model list. What it points at is shared:
// accounts whose list renders to the same bytes (accounts on the same Copilot
// plan, usually) point at the same catData, see internCatalog.
type catalog struct {
	rendered atomic.Pointer[[]byte] // /v1/models body: &data.body, read lock-free by serveModels
	data     atomic.Pointer[catData]
}

// catData is one rendered model list and its indexes. Immutable once
// published (gem is filled once, lazily), so any number of catalogs share it.
type catData struct {
	body   []byte
	masks  map[string]uint8
	limits map[string]int64
	gem    atomic.Pointer[gemModels] // the list in Gemini's shape, see geminiModels
}

// catTable finds the catData already in use for a list. It holds weak
// pointers only: a list no catalog points at any more is collected and its
// entry removed by a cleanup, so evicted, swept or re-listed accounts leave
// nothing behind.
var catTable struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]weak.Pointer[catData]
}

type catTableKey struct {
	sum [sha256.Size]byte
	wp  weak.Pointer[catData]
}

func catTableDrop(k catTableKey) {
	catTable.mu.Lock()
	if catTable.m[k.sum] == k.wp { // not replaced by a newer copy meanwhile
		delete(catTable.m, k.sum)
	}
	catTable.mu.Unlock()
}

// internCatalog returns the catData for body: the one in use if an account
// already has the same list, otherwise a new one indexed from rows (sorted
// by id, in body's order). On a hit nothing allocated here outlives the call.
func internCatalog(body []byte, rows []modelRow) *catData {
	sum := sha256.Sum256(body)
	catTable.mu.Lock()
	defer catTable.mu.Unlock()
	if d := catTable.m[sum].Value(); d != nil && bytes.Equal(d.body, body) {
		return d
	}
	d := &catData{body: body, masks: make(map[string]uint8, len(rows)), limits: make(map[string]int64, len(rows))}
	for i, r := range rows {
		if i > 0 && rows[i-1].id == r.id {
			continue // a duplicate: the first one is listed
		}
		d.masks[r.id] = r.mask
		if r.maxPrompt > 0 {
			d.limits[r.id] = r.maxPrompt
		}
	}
	if catTable.m == nil {
		catTable.m = map[[sha256.Size]byte]weak.Pointer[catData]{}
	}
	wp := weak.Make(d)
	catTable.m[sum] = wp
	runtime.AddCleanup(d, catTableDrop, catTableKey{sum, wp})
	return d
}

// catTableLen is the number of distinct lists in the table.
func catTableLen() int {
	catTable.mu.Lock()
	defer catTable.mu.Unlock()
	return len(catTable.m)
}

// endpointMask maps a row's supported_endpoints to bits. A row that lists
// any endpoint never yields 0 ("the catalog did not say"): one comet does
// not know sets bitOther, so a model served only there (an image model,
// say) is refused on chat, responses, messages and Gemini with a clear 400.
func endpointMask(eps []string) uint8 {
	var m uint8
	for _, e := range eps {
		// one spelling per endpoint: no "ws:" (Responses over WebSocket), no "/v1"
		e = strings.TrimPrefix(e, "ws:")
		if strings.HasPrefix(e, "/v1/") {
			e = e[3:]
		}
		switch e {
		case "/chat/completions":
			m |= bitChat
		case "/responses":
			m |= bitResponses
		case "/messages":
			m |= bitMessages
		case "/images/generations":
			m |= bitImageGen
		case "/images/edits":
			m |= bitImageEdit
		case "/embeddings":
			m |= bitEmbeddings
		default:
			m |= bitOther
		}
	}
	return m
}

func parseModels(body []byte) ([]modelRow, error) {
	var doc struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	out := make([]modelRow, 0, len(doc.Data))
	for _, raw := range doc.Data {
		var r struct {
			ID                 string   `json:"id"`
			SupportedEndpoints []string `json:"supported_endpoints"`
			Capabilities       struct {
				Limits struct {
					MaxPrompt int64 `json:"max_prompt_tokens"`
				} `json:"limits"`
			} `json:"capabilities"`
		}
		if json.Unmarshal(raw, &r) != nil || r.ID == "" {
			continue
		}
		out = append(out, modelRow{id: r.ID, mask: endpointMask(r.SupportedEndpoints), maxPrompt: r.Capabilities.Limits.MaxPrompt, raw: raw})
	}
	return out, nil
}

// set replaces the list. rows are sorted in place.
func (c *catalog) set(rows []modelRow) {
	// stable: of two rows with the same id, the first one Copilot sent is listed
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].id < rows[j].id })
	const head = `{"object":"list","data":[`
	size := len(head) + 2
	for _, r := range rows {
		size += len(r.raw) + 1
	}
	body := make([]byte, 0, size)
	body = append(body, head...)
	for i, r := range rows {
		if i > 0 && rows[i-1].id == r.id {
			continue
		}
		if len(body) > len(head) {
			body = append(body, ',')
		}
		body = append(body, r.raw...)
	}
	body = append(body, "]}"...)
	d := internCatalog(body, rows)
	c.data.Store(d)
	c.rendered.Store(&d.body)
}

// promptLimit is the catalog's max_prompt_tokens, 0 if unknown.
func (c *catalog) promptLimit(model string) int64 {
	if c == nil {
		return 0
	}
	if d := c.data.Load(); d != nil {
		return d.limits[model]
	}
	return 0
}

// lookup returns the endpoint mask; known=false if the model is not listed or
// the catalog is not loaded yet.
func (c *catalog) lookup(model string) (mask uint8, known bool) {
	if c == nil {
		return 0, false
	}
	d := c.data.Load()
	if d == nil {
		return 0, false
	}
	mask, known = d.masks[model]
	return
}

func (c *catalog) loaded() bool { return c != nil && c.data.Load() != nil }

func (c *catalog) has() func(string) bool {
	if c == nil {
		return nil
	}
	d := c.data.Load()
	if d == nil {
		return nil
	}
	m := d.masks
	return func(id string) bool { _, ok := m[id]; return ok }
}

// fetchModelRows returns the account's model list: another instance's copy
// in the shared cache while younger than catalogTTL, otherwise Copilot's.
func (s *server) fetchModelRows(ctx context.Context, a *account) ([]modelRow, error) {
	if e, ok := s.gh.shared.load(a.gh); ok && len(e.Models) > 0 && time.Since(time.Unix(0, e.ModelsAt)) < catalogTTL {
		if rows, err := parseModels(e.Models); err == nil {
			// a credential stays needed for the request itself; take it from here too
			if _, err := a.credential(ctx, s.gh, false); err != nil {
				return nil, err
			}
			return rows, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body []byte
	for force := false; ; force = true {
		cr, err := a.credential(ctx, s.gh, force)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cr.apiBase+"/models", nil)
		if err != nil {
			return nil, err
		}
		req.Header = s.catalogHeaders(cr)
		resp, err := s.upstream.Do(req)
		if err != nil {
			return nil, err
		}
		body, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && !force && a.reauth(s.gh) {
			continue // e.g. an OAuth token Copilot takes only through the exchange
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("models: HTTP %d: %s", resp.StatusCode, clip(bytes.TrimSpace(body), 200))
		}
		break
	}
	rows, err := parseModels(body)
	if err != nil {
		return nil, fmt.Errorf("models: %v", err)
	}
	s.gh.shared.update(a.gh, func(e *sharedEntry) { e.Models, e.ModelsAt = body, time.Now().UnixNano() })
	return rows, nil
}
