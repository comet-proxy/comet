package main

import (
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type server struct {
	cfg      *Config
	capture  *capturer    // nil unless COMET_CAPTURE_DIR is set
	draining atomic.Bool  // SIGTERM received: answers carry Connection: close
	contHeld atomic.Int64 // request body bytes held for stream continuation (gemini_cont.go)
	clients  clientAccounts
	gh       *githubClient
	client   *clientIdent // the Copilot CLI UA and API version; nil: cfg's
	upstream *http.Client
	models   *modelMap
	bud      *budget
	stats    *stats
	sem      chan struct{}
	started  time.Time
	// first-time checks, GitHub calls for tokens not verified (see
	// firstCheck): firstCheckMax slots, waited for up to checkWait. One
	// server per process; gh shares them.
	checks    checkSlots
	checkWait time.Duration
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

func newServer(cfg *Config) *server {
	tr := newUpstream(cfg.UpstreamConns)
	s := &server{
		cfg:      cfg,
		upstream: &http.Client{Transport: tr},
		models:   parseModelMap(cfg.ModelMap),
		bud:      newBudget(cfg.BodyBudget),
		stats:    newStats(),
		sem:      make(chan struct{}, cfg.MaxConc),
		started:  time.Now(),
		client:   newClientIdent(cfg),

		checks:    make(checkSlots, firstCheckMax),
		checkWait: firstCheckWait,
	}
	s.gh = &githubClient{hc: &http.Client{Transport: tr, Timeout: 20 * time.Second}, apiBase: cfg.GitHubAPI, cfg: cfg, now: time.Now, shared: newSharedCache(cfg.SharedDir),
		checks: s.checks, checkWait: s.checkWait}
	s.capture = newCapturer(cfg, s.stats)
	if cfg.ImageShrink {
		initImgTools(cfg.DJPEG, cfg.CJPEG)
		imgSharedCur.Store(newImgShared(cfg.SharedDir))
	}
	return s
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
	w.Header().Set("X-Comet-Version", buildVersion)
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
	case "/copilot_internal/user":
		s.serveCopilotUser(w, r)
		return
	case "/healthz":
		if s.draining.Load() {
			http.Error(w, "draining", 503)
		} else {
			_, _ = w.Write([]byte("ok\n"))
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
	case "/images/generations", "/images/edits":
		ep = epImages
	case "/images/variations":
		s.writeError(w, epImages, 404, "invalid_request_error", "/v1/images/variations is not served by Copilot; use /v1/images/edits")
		return
	case "/models", "/stats", "/metrics":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		if path == "/models" {
			gem := hasGeminiCreds(r)
			mep := epChat
			if gem {
				mep = epGemini
			}
			ca, ok := s.admit(w, r, mep)
			if !ok {
				return
			}
			if gem {
				s.serveGeminiModels(w, ca, "")
			} else {
				s.serveModels(w, ca)
			}
			return
		}
		switch path {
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
			ca, ok := s.admit(w, r, epChat)
			if !ok {
				return
			}
			// under the concurrency limits and counted like the POST
			// endpoints below; the refusals in this endpoint's own shape
			if ca, ok = s.enter(w, r, ca, epChat, true); !ok {
				return
			}
			defer s.leave(ca)
			sw := &statusWriter{ResponseWriter: w}
			s.serveAlphaSearch(sw, r, ca)
			s.stats.requests.add("alpha_search " + strconv.Itoa(sw.status))
			return
		}
		s.writeError(w, epChat, 404, "not_found_error", "unknown path "+r.URL.Path)
		return
	}
	if r.Method != http.MethodPost {
		s.writeError(w, ep, 405, "invalid_request_error", "method not allowed")
		return
	}
	ca, ok := s.admit(w, r, ep)
	if !ok {
		return
	}
	if ca, ok = s.enter(w, r, ca, ep, false); !ok {
		return
	}
	defer s.leave(ca)
	if ep == epCount {
		s.handleCount(w, r) // an estimate: needs no account
		return
	}
	if ep == epImages {
		s.handleImages(w, r, ca)
		return
	}
	s.handleGenerate(w, r, ca, ep)
}

// enter admits a request, whose account admit found, under the concurrency
// limits: first the account's (COMET_ACCOUNT_CONCURRENCY, answered 429, see
// refuseAccount), then the global one (COMET_MAX_CONCURRENCY, a slot of
// s.sem, answered 503), so a request the account's limit refuses never holds
// a global slot. On true the request holds both and counts in inflight until
// the caller's deferred leave, with the account enter returns (hold's: it
// may not be ca); on false the answer has been written. These two are the
// only places s.sem is taken and given back (TestSemOnlyInEnter), so no
// endpoint can take a global slot without its account's count. alpha says
// the request is POST /v1/alpha/search, which has its own error shape; ep is
// the endpoint whose shape the others get. Served, it takes no lock and
// allocates nothing: an atomic add, a load and a compare on the account (see
// hold), the channel send, and inflight's add.
func (s *server) enter(w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint, alpha bool) (*clientAcct, bool) {
	ca, n := s.clients.hold(ca)
	if lim := s.cfg.AcctConc; lim > 0 && int(n) > lim {
		ca.active.Add(-1)
		s.refuseAccount(w, r, ca, ep, alpha, lim)
		return nil, false
	}
	select {
	case s.sem <- struct{}{}:
	default:
		ca.active.Add(-1)
		w.Header().Set("Retry-After", "1")
		if alpha {
			writeJSON(w, 503, []byte(`{"error":{"message":"too many concurrent requests","type":"invalid_request_error"}}`))
		} else {
			s.writeError(w, ep, 503, "overloaded_error", "too many concurrent requests")
		}
		return nil, false
	}
	s.stats.inflight.Add(1)
	return ca, true
}

// leave gives back what enter took; deferred, so it runs when the handler
// returns, a stream's end included, and when it panics.
func (s *server) leave(ca *clientAcct) {
	s.stats.inflight.Add(-1)
	<-s.sem
	ca.active.Add(-1)
}

// refuseAccount answers a request over its account's concurrency limit: 429
// with Retry-After: 1 in the entry protocol's shape, which clients treat as
// rate limiting: Anthropic's rate_limit_error, Gemini's RESOURCE_EXHAUSTED,
// and the body OpenAI sends for its request rate limit (type requests, code
// rate_limit_exceeded; OpenAI's SDKs retry any 429 by its status, and the
// code is not insufficient_quota, which clients take as final). Counted as
// account_conc_refused and per endpoint and status like the requests the
// handlers answer, and logged with an access line, so these are told apart
// from Copilot's own 429s: the line has tries=0 and err="account concurrency
// limit".
func (s *server) refuseAccount(w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint, alpha bool, lim int) {
	s.stats.acctRefused.Add(1)
	msg := "this account already has " + strconv.Itoa(lim) + " requests in progress, the most comet serves at once for one account; retry when one of them ends"
	w.Header().Set("Retry-After", "1")
	le := logEntry{ep: ep.String(), acct: ca.a.id, status: 429, err: "account concurrency limit"}
	if le.id = r.Header.Get("X-Request-Id"); le.id == "" {
		le.id = newUUID()
	}
	switch {
	case alpha:
		le.ep = "alpha_search"
		writeJSON(w, 429, []byte(`{"error":{"message":`+string(quoteJSON(msg))+`,"type":"invalid_request_error"}}`))
	case ep == epGemini || ep == epGeminiCount || ep == epMessages || ep == epCount:
		s.writeError(w, ep, 429, "rate_limit_error", msg) // the type is not used for Gemini
	default:
		b := []byte(`{"error":{"message":`)
		b = append(b, quoteJSON(msg)...)
		b = append(b, `,"type":"requests","param":null,"code":"rate_limit_exceeded"}}`...)
		writeJSON(w, 429, b)
	}
	s.logAccess(&le)
	if alpha {
		s.stats.requests.add("alpha_search 429")
	} else {
		s.stats.observe(ep, &le)
	}
}

// statusWriter records the status a handler answers with, for a handler that
// keeps its log entry to itself (serveAlphaSearch). Unwrap lets
// http.ResponseController reach the connection through it.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// serveModels answers OpenAI's GET /v1/models from the account's catalog.
func (s *server) serveModels(w http.ResponseWriter, ca *clientAcct) {
	body := []byte(`{"object":"list","data":[]}`)
	if p := ca.cat.rendered.Load(); p != nil {
		body = *p
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// serveModel answers OpenAI's GET /v1/models/{id} from the account's catalog.
func (s *server) serveModel(w http.ResponseWriter, ca *clientAcct, id string) {
	if p := ca.cat.rendered.Load(); p != nil {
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

// writeModelNotFound answers a model the account's catalog does not list, in the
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
