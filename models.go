package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync/atomic"
	"time"
)

type modelRow struct {
	id        string
	mask      uint8 // 0 = catalog did not say
	maxPrompt int64
	raw       json.RawMessage
}

// catalog is one client account's model list.
type catalog struct {
	rendered atomic.Pointer[[]byte] // /v1/models body
	masks    atomic.Pointer[map[string]uint8]
	limits   atomic.Pointer[map[string]int64]
	gem      atomic.Pointer[gemModels] // the list in Gemini's shape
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

// set replaces the list.
func (c *catalog) set(rows []modelRow) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })
	masks := make(map[string]uint8, len(rows))
	limits := make(map[string]int64, len(rows))
	var buf bytes.Buffer
	buf.WriteString(`{"object":"list","data":[`)
	n := 0
	for _, r := range rows {
		if _, dup := masks[r.id]; dup {
			continue
		}
		masks[r.id] = r.mask
		if r.maxPrompt > 0 {
			limits[r.id] = r.maxPrompt
		}
		if n > 0 {
			buf.WriteByte(',')
		}
		n++
		buf.Write(r.raw)
	}
	buf.WriteString("]}")
	out := buf.Bytes()
	c.rendered.Store(&out)
	c.masks.Store(&masks)
	c.limits.Store(&limits)
}

// promptLimit is the catalog's max_prompt_tokens, 0 if unknown.
func (c *catalog) promptLimit(model string) int64 {
	if c == nil {
		return 0
	}
	if m := c.limits.Load(); m != nil {
		return (*m)[model]
	}
	return 0
}

// lookup returns the endpoint mask; known=false if the model is not listed or
// the catalog is not loaded yet.
func (c *catalog) lookup(model string) (mask uint8, known bool) {
	if c == nil {
		return 0, false
	}
	m := c.masks.Load()
	if m == nil {
		return 0, false
	}
	mask, known = (*m)[model]
	return
}

func (c *catalog) loaded() bool { return c != nil && c.masks.Load() != nil }

func (c *catalog) has() func(string) bool {
	if c == nil {
		return nil
	}
	m := c.masks.Load()
	if m == nil {
		return nil
	}
	return func(id string) bool { _, ok := (*m)[id]; return ok }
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
