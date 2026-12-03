package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type modelRow struct {
	id        string
	mask      uint8 // 0 = catalog did not say
	maxPrompt int64
	raw       json.RawMessage
}

// catalog holds the merged model list across accounts.
type catalog struct {
	mu       sync.Mutex
	rows     map[string]map[string]modelRow // account id -> model id -> row
	rendered atomic.Pointer[[]byte]         // /v1/models body
	merged   atomic.Pointer[map[string]uint8]
	limits   atomic.Pointer[map[string]int64]
	ready    chan struct{}
	once     sync.Once
}

func newCatalog() *catalog {
	return &catalog{rows: map[string]map[string]modelRow{}, ready: make(chan struct{})}
}

func endpointMask(eps []string) uint8 {
	var m uint8
	for _, e := range eps {
		switch e {
		case "/chat/completions":
			m |= bitChat
		case "/responses", "ws:/responses":
			m |= bitResponses
		case "/v1/messages":
			m |= bitMessages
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

// set stores one account's rows and re-renders the merged list.
func (c *catalog) set(a *account, rows []modelRow) {
	am := make(map[string]uint8, len(rows))
	byID := make(map[string]modelRow, len(rows))
	for _, r := range rows {
		am[r.id] = r.mask
		byID[r.id] = r
	}
	a.models.Store(&am)
	c.mu.Lock()
	c.rows[a.id] = byID
	c.renderLocked()
	c.mu.Unlock()
	c.once.Do(func() { close(c.ready) })
}

func (c *catalog) forget(keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for id := range c.rows {
		if !keep[id] {
			delete(c.rows, id)
			changed = true
		}
	}
	if changed {
		c.renderLocked()
	}
}

func (c *catalog) renderLocked() {
	merged := map[string]modelRow{}
	for _, rows := range c.rows {
		for id, r := range rows {
			if old, ok := merged[id]; ok {
				r.mask |= old.mask
				r.maxPrompt = max(r.maxPrompt, old.maxPrompt)
				if len(old.raw) > 0 {
					r.raw = old.raw
				}
			}
			merged[id] = r
		}
	}
	ids := make([]string, 0, len(merged))
	masks := make(map[string]uint8, len(merged))
	limits := make(map[string]int64, len(merged))
	for id, r := range merged {
		ids = append(ids, id)
		masks[id] = r.mask
		if r.maxPrompt > 0 {
			limits[id] = r.maxPrompt
		}
	}
	sort.Strings(ids)
	var buf bytes.Buffer
	buf.WriteString(`{"object":"list","data":[`)
	for i, id := range ids {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(merged[id].raw)
	}
	buf.WriteString("]}")
	out := buf.Bytes()
	c.rendered.Store(&out)
	c.merged.Store(&masks)
	c.limits.Store(&limits)
}

// promptLimit is the catalog's max_prompt_tokens (largest across accounts), 0 if unknown.
func (c *catalog) promptLimit(model string) int64 {
	if m := c.limits.Load(); m != nil {
		return (*m)[model]
	}
	return 0
}

// lookup returns the merged endpoint mask; known=false if the model is not in any catalog
// or no catalog is loaded yet.
func (c *catalog) lookup(model string) (mask uint8, known bool) {
	m := c.merged.Load()
	if m == nil {
		return 0, false
	}
	mask, known = (*m)[model]
	return
}

func (c *catalog) loaded() bool { return c.merged.Load() != nil }

func (c *catalog) has() func(string) bool {
	m := c.merged.Load()
	if m == nil {
		return nil
	}
	return func(id string) bool { _, ok := (*m)[id]; return ok }
}

func (s *server) fetchModels(ctx context.Context, a *account) error {
	cr, err := a.credential(ctx, s.gh, false)
	if err != nil {
		s.handleCredErr(a, err)
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cr.apiBase+"/models", nil)
	if err != nil {
		return err
	}
	req.Header = s.catalogHeaders(cr)
	resp, err := s.upstream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("models: HTTP %d: %s", resp.StatusCode, clip(bytes.TrimSpace(body), 200))
	}
	rows, err := parseModels(body)
	if err != nil {
		return fmt.Errorf("models: %v", err)
	}
	s.cat.set(a, rows)
	return nil
}

// maintain refreshes model catalogs (every 10 min, 1 min after a failure) and
// proactively renews credentials of recently used accounts that expire soon.
func (s *server) maintain(ctx context.Context) {
	var (
		mu      sync.Mutex
		next    = map[string]time.Time{}
		running sync.Map
	)
	setNext := func(id string, t time.Time) { mu.Lock(); next[id] = t; mu.Unlock() }
	for {
		now := s.pool.now()
		keep := map[string]bool{}
		for _, a := range s.pool.list() {
			a := a
			keep[a.id] = true
			if !a.available(now, "") {
				continue
			}
			mu.Lock()
			due := !now.Before(next[a.id])
			mu.Unlock()
			if due {
				if _, busy := running.LoadOrStore(a.id, true); !busy {
					setNext(a.id, now.Add(time.Minute))
					go func() {
						defer running.Delete(a.id)
						if err := s.fetchModels(ctx, a); err != nil {
							if !errors.Is(err, context.Canceled) {
								logEvent("model catalog fetch failed", "acct", a.id, "err", err.Error())
							}
							return
						}
						setNext(a.id, s.pool.now().Add(10*time.Minute))
					}()
				}
			}
			// proactive refresh: OAuth accounts used in the last 30 minutes, expiring within 2
			if cr := a.cred.Load(); cr != nil && a.kind == credOAuth &&
				now.UnixNano()-a.lastUsed.Load() < int64(30*time.Minute) && cr.refreshAt.Sub(now) < 2*time.Minute {
				if _, busy := running.LoadOrStore("r"+a.id, true); !busy {
					go func() {
						defer running.Delete("r" + a.id)
						if _, err := a.credential(ctx, s.gh, false); err != nil {
							s.handleCredErr(a, err)
						}
					}()
				}
			}
		}
		mu.Lock()
		for id := range next {
			if !keep[id] {
				delete(next, id)
			}
		}
		mu.Unlock()
		s.cat.forget(keep)
		wait := 30 * time.Second
		if !s.cat.loaded() {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-s.kick:
		}
	}
}

// handleCredErr applies cooldowns for credential failures.
func (s *server) handleCredErr(a *account, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	now := s.pool.now()
	if errors.Is(err, errCredRejected) {
		a.cool(now, 30*time.Minute, "credential rejected", "")
		a.dropCred()
		return
	}
	a.cool(now, 15*time.Second, "credential error", "")
}
