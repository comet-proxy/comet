package main

import (
	"crypto/rand"
	"net/http"
)

type endpoint uint8

const (
	epChat endpoint = iota
	epResponses
	epMessages
	epEmbeddings
	epCount
	epGemini
	epGeminiCount
	epImages // /v1/images/generations and /v1/images/edits (imagesapi.go)
)

var epNames = [...]string{"chat", "responses", "messages", "embeddings", "count_tokens", "gemini", "gemini_count", "images"}

func (e endpoint) String() string { return epNames[e] }

// upstream path relative to the account's endpoints.api
func (e endpoint) path() string {
	switch e {
	case epChat, epGemini:
		return "/chat/completions"
	case epResponses:
		return "/responses"
	case epMessages:
		return "/v1/messages"
	case epEmbeddings:
		return "/embeddings"
	case epImages:
		return "/v1/images/generations"
	}
	return ""
}

func (ri *reqInfo) upPath() string {
	if ri.compact {
		return "/responses/compact"
	}
	if ri.imgEdit {
		return "/v1/images/edits"
	}
	return ri.ep.path()
}

// endpoint bits in the catalog's supported_endpoints mask
const (
	bitChat uint8 = 1 << iota
	bitResponses
	bitMessages
	bitImageGen   // /v1/images/generations
	bitImageEdit  // /v1/images/edits
	bitEmbeddings // /embeddings: named in errors, never checked
	bitOther      // an endpoint comet does not know
)

func (e endpoint) bit() uint8 {
	switch e {
	case epChat, epGemini:
		return bitChat
	case epResponses:
		return bitResponses
	case epMessages:
		return bitMessages
	}
	return 0
}

// newUUID returns a random RFC 4122 v4 UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	const hx = "0123456789abcdef"
	var out [36]byte
	j := 0
	for i, c := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out[j] = '-'
			j++
		}
		out[j], out[j+1] = hx[c>>4], hx[c&0x0f]
		j += 2
	}
	return string(out[:])
}

// identity is the Copilot CLI UA and API version in use: one atomic load, so
// the two always belong to the same identity.
func (s *server) identity() (ua, apiVer string) {
	if s.client != nil {
		cur := s.client.cur.Load()
		return cur.ua, cur.apiVer
	}
	return s.cfg.UserAgent, s.cfg.APIVersion
}

func firstNonEmpty(in http.Header, name, def string) string {
	if v := in.Get(name); v != "" {
		return v
	}
	return def
}

// buildHeaders constructs the upstream request headers. Client headers are
// whitelisted: only the Copilot/Anthropic protocol headers below pass, and
// client credentials never do.
func (s *server) buildHeaders(in http.Header, cr *upstreamCred, ri *reqInfo) http.Header {
	h := make(http.Header, 16)
	ua, apiVer := s.identity()
	h["Authorization"] = []string{"Bearer " + cr.bearer}
	h["Copilot-Integration-Id"] = []string{s.cfg.IntegrationID}
	h["User-Agent"] = []string{ua}
	h["X-Github-Api-Version"] = []string{apiVer}
	h["Content-Type"] = []string{"application/json"}
	if ri.ctype != "" {
		h["Content-Type"] = []string{ri.ctype} // images/edits: multipart, boundary and all
	}
	h["Accept-Encoding"] = []string{"identity"}
	if ri.gem != nil {
		if ri.stream {
			h["Accept"] = []string{"text/event-stream"}
		} else {
			h["Accept"] = []string{"application/json"}
		}
	} else if v := in.Get("Accept"); v != "" {
		h["Accept"] = []string{v}
	} else if ri.stream {
		h["Accept"] = []string{"text/event-stream"}
	} else {
		h["Accept"] = []string{"application/json"}
	}
	rid := ri.requestID
	h["X-Request-Id"] = []string{rid}
	h["X-Interaction-Id"] = []string{firstNonEmpty(in, "X-Interaction-Id", rid)}
	h["X-Agent-Task-Id"] = []string{firstNonEmpty(in, "X-Agent-Task-Id", rid)}
	h["Openai-Intent"] = []string{firstNonEmpty(in, "OpenAI-Intent", "conversation-agent")}
	h["X-Interaction-Type"] = []string{firstNonEmpty(in, "X-Interaction-Type", "conversation-agent")}
	if ri.ep != epEmbeddings {
		h["X-Initiator"] = []string{firstNonEmpty(in, "X-Initiator", ri.initiator)}
	}
	if v := in.Get("Copilot-Vision-Request"); v != "" {
		h["Copilot-Vision-Request"] = []string{v}
	} else if ri.vision {
		h["Copilot-Vision-Request"] = []string{"true"}
	}
	if ri.ep == epMessages {
		if v := in.Values("Anthropic-Version"); len(v) > 0 {
			h["Anthropic-Version"] = v
		}
		if v := in.Values("Anthropic-Beta"); len(v) > 0 {
			h["Anthropic-Beta"] = v
		}
	}
	return h
}

// catalogHeaders are sent when listing models.
func (s *server) catalogHeaders(cr *upstreamCred) http.Header {
	rid := newUUID()
	ua, apiVer := s.identity()
	return http.Header{
		"Authorization":          {"Bearer " + cr.bearer},
		"Copilot-Integration-Id": {s.cfg.IntegrationID},
		"User-Agent":             {ua},
		"X-Github-Api-Version":   {apiVer},
		"Accept":                 {"application/json"},
		"Openai-Intent":          {"model-access"},
		"X-Request-Id":           {rid},
		"X-Interaction-Type":     {"model-access"},
	}
}
