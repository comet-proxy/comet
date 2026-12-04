package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type server struct {
	cfg      *Config
	capture  *capturer   // nil unless COMET_CAPTURE_DIR is set
	draining atomic.Bool // SIGTERM received: answers carry Connection: close
	pool     *pool
	gh       *githubClient
	upstream *http.Client
	cat      *catalog
	models   *modelMap
	bud      *budget
	stats    *stats
	sem      chan struct{}
	keys     atomic.Pointer[[][32]byte] // sha256 of accepted client keys
	noAuth   bool
	kick     chan struct{}
	started  time.Time
}

func newUpstreamTransport() *http.Transport {
	t := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:           30 * time.Second,
			PingTimeout:               15 * time.Second,
			MaxReceiveBufferPerStream: 1 << 20,
		},
	}
	return t
}

func newServer(cfg *Config, p *pool) *server {
	tr := newUpstreamTransport()
	s := &server{
		cfg:      cfg,
		pool:     p,
		upstream: &http.Client{Transport: tr},
		cat:      newCatalog(),
		models:   parseModelMap(cfg.ModelMap),
		bud:      newBudget(cfg.BodyBudget),
		stats:    newStats(),
		sem:      make(chan struct{}, cfg.MaxConc),
		kick:     make(chan struct{}, 1),
		started:  time.Now(),
	}
	s.gh = &githubClient{hc: &http.Client{Transport: tr, Timeout: 20 * time.Second}, apiBase: cfg.GitHubAPI, webBase: cfg.GitHubWeb, cfg: cfg, now: time.Now}
	s.capture = newCapturer(cfg, s.stats)
	s.setKeys(cfg.APIKeys)
	return s
}

func (s *server) setKeys(keys []string) {
	hs := make([][32]byte, 0, len(keys))
	for _, k := range keys {
		hs = append(hs, sha256.Sum256([]byte(k)))
	}
	s.keys.Store(&hs)
}

func (s *server) loadKeysFile() {
	if s.cfg.APIKeysFile == "" {
		return
	}
	data, err := os.ReadFile(s.cfg.APIKeysFile)
	if err != nil {
		logEvent("cannot read API keys file", "path", s.cfg.APIKeysFile, "err", err.Error())
		return
	}
	keys := append([]string{}, s.cfg.APIKeys...)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			keys = append(keys, line)
		}
	}
	s.setKeys(keys)
}

func (s *server) watchKeysFile(ctx context.Context, every time.Duration) {
	if s.cfg.APIKeysFile == "" || every <= 0 {
		return
	}
	var lastMod time.Time
	var lastSize int64 = -1
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if st, err := os.Stat(s.cfg.APIKeysFile); err == nil && (!st.ModTime().Equal(lastMod) || st.Size() != lastSize) {
			lastMod, lastSize = st.ModTime(), st.Size()
			s.loadKeysFile()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *server) hasKeys() bool { return len(*s.keys.Load()) > 0 }

// authorized compares the presented key against every configured key in
// constant time (hashing first makes the comparison length fixed).
func (s *server) authorized(r *http.Request) bool {
	if s.noAuth {
		return true
	}
	key := r.Header.Get("X-Api-Key")
	if key == "" {
		key = r.Header.Get("Api-Key")
	}
	if key == "" {
		if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			key = strings.TrimSpace(a[7:])
		}
	}
	if key == "" {
		return false
	}
	return s.checkKey(key)
}

func (s *server) checkKey(key string) bool {
	h := sha256.Sum256([]byte(key))
	match := 0
	for _, k := range *s.keys.Load() {
		match |= subtle.ConstantTimeCompare(h[:], k[:])
	}
	return match == 1
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			logEvent("panic", "path", r.URL.Path, "err", strings.ReplaceAll(strings.TrimSpace(string(debug.Stack())), "\n", " | "))
			http.Error(w, "internal error", 500)
		}
	}()
	if s.draining.Load() {
		// shutting down: the client should open its next request on a new
		// connection (another instance, or this one's successor)
		w.Header().Set("Connection", "close")
	}
	path := r.URL.Path
	if strings.HasPrefix(path, "/v1/") && path != "/v1/messages" && path != "/v1/messages/count_tokens" {
		path = path[3:]
	}
	var ep endpoint
	switch path {
	case "/healthz":
		if s.draining.Load() {
			http.Error(w, "draining", 503)
		} else if s.pool.anyAvailable() {
			_, _ = w.Write([]byte("ok\n"))
		} else {
			http.Error(w, "no available account", 503)
		}
		return
	case "/chat/completions":
		ep = epChat
	case "/responses", "/responses/compact":
		ep = epResponses
	case "/v1/messages", "/messages":
		ep = epMessages
	case "/v1/messages/count_tokens", "/messages/count_tokens":
		ep = epCount
	case "/embeddings":
		ep = epEmbeddings
	case "/models", "/stats", "/metrics":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		if path == "/models" && hasGeminiCreds(r) {
			if !s.authorizedGemini(r) {
				s.writeError(w, epGemini, 401, "", "invalid API key")
				return
			}
			s.serveGeminiModels(w, r, "")
			return
		}
		if !s.authorized(r) {
			s.writeError(w, epChat, 401, "authentication_error", "invalid API key")
			return
		}
		switch path {
		case "/models":
			s.serveModels(w, r)
		case "/stats":
			s.serveStats(w)
		default:
			s.serveMetrics(w)
		}
		return
	default:
		if s.routeGemini(w, r, path) {
			return
		}
		if s.cfg.WebSearch && isAlphaSearchPath(path) {
			if !s.authorized(r) {
				s.writeError(w, epChat, 401, "authentication_error", "invalid API key")
				return
			}
			s.serveAlphaSearch(w, r)
			return
		}
		s.writeError(w, epChat, 404, "not_found_error", "unknown path "+r.URL.Path)
		return
	}
	if r.Method != http.MethodPost {
		s.writeError(w, ep, 405, "invalid_request_error", "method not allowed")
		return
	}
	if !s.authorized(r) {
		s.writeError(w, ep, 401, "authentication_error", "invalid API key")
		return
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		w.Header().Set("Retry-After", "1")
		s.writeError(w, ep, 503, "overloaded_error", "too many concurrent requests")
		return
	}
	s.stats.inflight.Add(1)
	defer s.stats.inflight.Add(-1)
	if ep == epCount {
		s.handleCount(w, r)
		return
	}
	s.handleGenerate(w, r, ep)
}

func (s *server) serveModels(w http.ResponseWriter, r *http.Request) {
	s.waitCatalog(r)
	body := []byte(`{"object":"list","data":[]}`)
	if p := s.cat.rendered.Load(); p != nil {
		body = *p
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// serveModel answers OpenAI's GET /v1/models/{id} from the merged catalog.
func (s *server) serveModel(w http.ResponseWriter, r *http.Request, id string) {
	s.waitCatalog(r)
	if p := s.cat.rendered.Load(); p != nil {
		b := *p
		var m [1]member
		var found span
		if scanTop(b, m[:], "data") {
			forEachElem(b, m[0].value, func(e span) bool {
				if strValue(b, field(b, e, "id")) == id {
					found = e
					return false
				}
				return true
			})
		}
		if found.end > found.start {
			out := b[found.start:found.end]
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(out)))
			_, _ = w.Write(out)
			return
		}
	}
	s.writeError(w, epChat, 404, "invalid_request_error", "The model '"+id+"' does not exist")
}

// waitCatalog waits up to 10s for the first model catalog.
func (s *server) waitCatalog(r *http.Request) {
	if s.cat.loaded() || len(s.pool.list()) == 0 {
		return
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case <-s.cat.ready:
	case <-t.C:
	case <-r.Context().Done():
	}
}

// writeError emits comet's own errors in the entry protocol's shape.
func (s *server) writeError(w http.ResponseWriter, ep endpoint, status int, typ, msg string) {
	var b []byte
	if ep == epGemini || ep == epGeminiCount {
		code, _ := geminiStatus(status)
		b = appendGeminiError(nil, status, msg)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.WriteHeader(code)
		_, _ = w.Write(b)
		return
	}
	if ep == epMessages || ep == epCount {
		b = append(b, `{"type":"error","error":{"type":`...)
		b = append(b, quoteJSON(typ)...)
		b = append(b, `,"message":`...)
		b = append(b, quoteJSON(msg)...)
		b = append(b, "}}"...)
	} else {
		b = append(b, `{"error":{"message":`...)
		b = append(b, quoteJSON(msg)...)
		b = append(b, `,"type":`...)
		b = append(b, quoteJSON(typ)...)
		b = append(b, `,"code":`...)
		b = append(b, quoteJSON(strconv.Itoa(status))...)
		b = append(b, "}}"...)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// writeFailure forwards an upstream error response unchanged.
func (s *server) writeFailure(w http.ResponseWriter, f *failure) {
	copyResponseHeaders(w.Header(), f.header, false)
	w.Header().Set("Content-Length", strconv.Itoa(len(f.body)))
	w.WriteHeader(f.status)
	_, _ = w.Write(f.body)
}

func (s *server) writeNoAccount(w http.ResponseWriter, ep endpoint, model string) {
	if _, known := s.cat.lookup(model); model != "" && s.cat.loaded() && !known && len(s.pool.list()) > 0 {
		s.writeModelNotFound(w, ep, model)
		return
	}
	d := s.pool.soonest(model)
	secs := int(d.Seconds() + 0.999)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	msg := "no Copilot account available"
	if len(s.pool.list()) == 0 {
		msg = "no Copilot accounts configured"
	} else if model != "" {
		msg += " for model \"" + model + "\""
	}
	s.writeError(w, ep, 503, "overloaded_error", msg)
}

// writeModelNotFound answers a model no account's catalog lists, in the
// shape each SDK recognises.
func (s *server) writeModelNotFound(w http.ResponseWriter, ep endpoint, model string) {
	switch ep {
	case epGemini, epGeminiCount:
		s.writeError(w, ep, 404, "", "models/"+model+" is not found for API version v1beta, or is not supported for generateContent. Call ListModels to see the list of available models and their supported methods.")
	case epMessages, epCount:
		s.writeError(w, ep, 404, "not_found_error", "model: "+model)
	default:
		b := []byte(`{"error":{"message":`)
		b = append(b, quoteJSON("The model `"+model+"` does not exist or you do not have access to it.")...)
		b = append(b, `,"type":"invalid_request_error","param":null,"code":"model_not_found"}}`...)
		writeJSON(w, 404, b)
	}
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
