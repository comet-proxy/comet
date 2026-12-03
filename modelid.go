package main

import "strings"

// Copilot names Claude models with a dotted version (claude-haiku-4.5,
// claude-3.5-sonnet); Anthropic clients send dashed versions, often with a
// date suffix, and Claude Code appends a "[1m]" context marker.
//
//	claude-haiku-4-5-20251001 -> claude-haiku-4.5
//	claude-3-5-sonnet         -> claude-3.5-sonnet
//	claude-sonnet-4-20250514  -> claude-sonnet-4
//	claude-opus-4-8-fast      -> claude-opus-4.8-fast
//
// Anything else is returned unchanged.
func normalizeClaudeID(id string) string {
	if n := len(id); n >= 4 && strings.EqualFold(id[n-4:], "[1m]") {
		id = id[:n-4]
	}
	if len(id) < 7 || !strings.EqualFold(id[:7], "claude-") {
		return id
	}
	parts := strings.Split(id[7:], "-")
	if len(parts) < 2 {
		return id
	}
	// Old style: claude-<major>-<minor>-<family>[-<date>]
	if allDigits(parts[0]) && len(parts) >= 3 && allDigits(parts[1]) && len(parts[1]) <= 2 && isFamily(parts[2]) &&
		(len(parts) == 3 || (len(parts) == 4 && isDate(parts[3]))) {
		return "claude-" + parts[0] + "." + parts[1] + "-" + parts[2]
	}
	// New style: claude-<family>-<major>[-<minor>][-<date>][-<variant>...]
	if !allLetters(parts[0]) || !allDigits(parts[1]) {
		return id
	}
	family, major := parts[0], parts[1]
	rest := parts[2:]
	minor, date := "", false
	if len(rest) > 0 && allDigits(rest[0]) && len(rest[0]) <= 2 {
		minor, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 && isDate(rest[0]) {
		date, rest = true, rest[1:]
	}
	for _, v := range rest {
		if v == "" || !isLetter(v[0]) || !alnum(v) {
			return id
		}
	}
	variant := ""
	if len(rest) > 0 {
		variant = "-" + strings.Join(rest, "-")
	}
	switch {
	case minor != "":
		return "claude-" + family + "-" + major + "." + minor + variant
	case date:
		return "claude-" + family + "-" + major + variant
	}
	return id
}

func isFamily(s string) bool {
	s = strings.ToLower(s)
	return s == "haiku" || s == "sonnet" || s == "opus"
}
func isDate(s string) bool { return len(s) == 8 && allDigits(s) }
func isLetter(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }
func allLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isLetter(s[i]) {
			return false
		}
	}
	return s != ""
}
func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}
func alnum(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isLetter(s[i]) && (s[i] < '0' || s[i] > '9') {
			return false
		}
	}
	return true
}

// modelMap resolves client model names to Copilot model names.
type modelMap struct {
	alias map[string]string // lower-cased client name -> Copilot name
}

func parseModelMap(s string) *modelMap {
	m := &modelMap{alias: map[string]string{}}
	for _, kv := range strings.Split(s, ",") {
		from, to, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if ok && strings.TrimSpace(from) != "" && strings.TrimSpace(to) != "" {
			m.alias[strings.ToLower(strings.TrimSpace(from))] = strings.TrimSpace(to)
		}
	}
	return m
}

// resolve: alias table first, then Claude normalisation. has reports whether
// the merged catalog knows a model (nil = catalog unknown). A normalised name
// is used unless the catalog knows the original but not the normalised one.
func (m *modelMap) resolve(client string, has func(string) bool) string {
	if to, ok := m.alias[strings.ToLower(client)]; ok {
		return to
	}
	n := normalizeClaudeID(client)
	if n != client && has != nil && !has(n) && has(client) {
		return client
	}
	return n
}
