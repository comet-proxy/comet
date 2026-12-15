package main

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version strings Copilot checks. They age, so each can be overridden; the
// CLI version in defUserAgent and defAPIVersion also follow the published
// client identity unless pinned (clientver.go), never going below these.
const (
	defUserAgent     = "copilot/1.0.123 (client/github/cli linux v24.16.0) term/unknown"
	defIntegrationID = "copilot-developer-cli"
	defAPIVersion    = "2026-09-21" // what CLI 1.0.123 sends

	// identity used for the token exchange and copilot_internal/user
	ghEditorVersion = "vscode/1.104.1"
	ghPluginVersion = "copilot-chat/0.31.2"
	ghUserAgent     = "GitHubCopilotChat/0.31.2"
	ghAPIVersion    = "2025-05-01"

	defCopilotAPI  = "https://api.githubcopilot.com"
	defNPMRegistry = "https://registry.npmjs.org"
	// written by .github/workflows/client-identity.yml (clientver.go)
	defIdentityURL = "https://raw.githubusercontent.com/comet-proxy/comet/client-identity/client-identity.json"
)

type Config struct {
	Listen        string
	ModelMap      string
	Log           string
	MaxBody       int64
	BodyBudget    int64
	MaxConc       int
	AcctConc      int // requests one account (client token) may have in progress at once; 0: no limit
	UpstreamConns int // HTTP/2 connections to Copilot that requests are spread over (upconns.go)
	HeaderTimeout time.Duration
	ReqTimeout    time.Duration
	IdleTimeout   time.Duration
	Keepalive     time.Duration
	EarlyCommit   time.Duration // streaming: send headers ourselves after this long without upstream headers
	Drain         time.Duration
	StripParts    bool
	StripStale    bool
	PinItemIDs    bool

	CaptureDir      string // failed-request samples (capture.go); "" = off
	SharedDir       string // credentials and model lists shared by instances (sharedcache.go); "" = off
	CapturePerHour  int
	CaptureMaxFiles int
	CaptureMaxSize  int64
	DrainIdle       time.Duration // shutdown: keep answering with Connection: close this long

	LogFile     string
	LogMaxSize  int64
	LogMaxFiles int

	ContextErrors bool
	ContextCheck  bool
	DocxText      bool
	VideoFrames   bool
	FFmpeg        string
	FFprobe       string
	VideoSheets   int
	FetchURLs     bool
	FetchMaxBytes int64
	SVGRender     bool // Gemini: render SVGs that are not sent as text to PNG with ffmpeg (svg.go)

	ToolResultImages bool  // Gemini: data URL images in tool results become image parts
	ImageShrink      bool  // downscale images that do not fit (images.go)
	ImageTrim        bool  // replace the oldest images when the body still does not fit
	ImageClean       bool  // on an upstream 400, drop corrupt images / ICC profiles and retry once
	ImageMaxSide     int   // long side of a downscaled image
	ChatUpstreamMax  int64 // Copilot's /chat/completions body limit (413 above it)

	DJPEG, CJPEG string // libjpeg-turbo tools for shrinking (imgtool.go); "off" = pure Go

	WebSearch     bool
	SearchModel   string
	SearchRounds  int
	SearchTimeout time.Duration
	SearchContext string
	SearchEffort  string

	StreamContinue        bool          // Gemini: continue a stream Copilot cut after text went out (streamcont.go)
	StreamContinueModels  string        // upstream models it is on for, comma separated; "*": all
	StreamContinueMaxAge  time.Duration // not for streams older than this; 0: no limit
	StreamContinueMaxBody int64         // not for request bodies larger than this (held for the whole stream)
	StreamContinueBudget  int64         // request body bytes all streams may hold for continuation; 0: COMET_BODY_BUDGET/4

	UserAgent        string
	UserAgentSet     bool // COMET_USER_AGENT given: pinned, no auto-update
	ClientAutoUpdate bool // follow the CLI's stable releases (clientver.go)
	NPMRegistry      string
	IdentityURL      string // published client identity; "" = not fetched
	IntegrationID    string
	APIVersion       string
	APIVersionSet    bool // COMET_API_VERSION given: pinned, no auto-update
	APIBase          string
	GitHubAPI        string

	// identity for the token exchange and copilot_internal/user
	EditorVersion       string
	EditorPluginVersion string
	GitHubUserAgent     string
	GitHubAPIVersion    string

	warnings []envWarning // what the env helpers reported while loading (reportConfig)
}

// Configuration warnings. A value an env helper cannot parse is reported and
// the default is used; so is a COMET_ variable comet does not know (a typo
// such as COMET_KEEPALIVES). Warnings never stop comet: a typo must not turn
// a restart into an outage. Until runServe has set up its log they are kept,
// then reported where they are seen both under systemd and with
// COMET_LOG_FILE (reportConfig); from then on they go out at once.
//
// The COMET_ names comet knows are those read through the helpers below
// (each read is recorded, so a variable added to loadConfig is known
// without more ado) and envOtherNames. TestEnvNamesKnown fails on a
// "COMET_..." string in the sources that is neither.
var envReg struct {
	sync.Mutex
	seen  map[string]struct{}
	warns []envWarning // not reported yet
	live  bool         // reportConfig ran: report at once
}

type envWarning struct{ name, msg string }

// envOtherNames are the COMET_ names that are not read through the helpers
// while loadConfig runs: read later by comet, or by the installer and the
// scripts, which may share an environment (a shell, an env file) with comet.
var envOtherNames = []string{
	"COMET_UPDATE_CHECK", "COMET_DOWNLOAD_BASE", // update.go, read when used
	"COMET_VERSION", "COMET_INSTALL_DIR", "COMET_NO_SWAP", "COMET_RAW_BASE", // install.sh
	"COMET_QUEUE_DIR", "COMET_QGO_HELD", // scripts/qgo.sh
	"COMET_SOAK_SECONDS", "COMET_SOAK_CONC", "COMET_SOAK_LIMIT_MB", // scripts/soak.sh
	"COMET_UPDATE_GEMINI_GOLDEN", // golden test files
}

// envRetired are names earlier releases read, with the release that stopped.
var envRetired = map[string]string{
	"COMET_API_KEYS": "0.7.0", "COMET_API_KEYS_FILE": "0.7.0", "COMET_NO_AUTH": "0.7.0",
	"COMET_TOKEN": "0.7.0", "COMET_TOKENS_FILE": "0.7.0", "COMET_MAX_TRIES": "0.7.0",
	"COMET_COOLDOWN_402": "0.7.0", "COMET_RELOAD_INTERVAL": "0.7.0", "COMET_GITHUB_WEB": "0.7.0",
}

func noteEnv(k string) {
	envReg.Lock()
	if envReg.seen == nil {
		envReg.seen = map[string]struct{}{}
	}
	envReg.seen[k] = struct{}{}
	envReg.Unlock()
}

// envWarn reports a configuration problem with variable k: kept until
// reportConfig, written at once after it.
func envWarn(k, msg string) {
	envReg.Lock()
	if !envReg.live {
		envReg.warns = append(envReg.warns, envWarning{k, msg})
		envReg.Unlock()
		return
	}
	envReg.Unlock()
	writeConfigWarning(envWarning{k, msg})
}

// takeEnvWarnings returns the warnings kept so far and forgets them.
func takeEnvWarnings() []envWarning {
	envReg.Lock()
	defer envReg.Unlock()
	w := envReg.warns
	envReg.warns = nil
	return w
}

// envKnown reports whether comet knows the COMET_ name k: read through the
// helpers so far, or in envOtherNames. retired names the release that
// stopped reading a name earlier releases read.
func envKnown(k string) (known bool, retired string) {
	envReg.Lock()
	_, known = envReg.seen[k]
	envReg.Unlock()
	if known || slices.Contains(envOtherNames, k) {
		return true, ""
	}
	return false, envRetired[k]
}

// unknownEnvWarnings warns once for each COMET_ name in environ (os.Environ
// form) that comet does not know, naming a known one that is close. Call it
// after loadConfig. Values are never repeated: they may be secrets.
func unknownEnvWarnings(environ []string) []envWarning {
	var out []envWarning
	done := map[string]bool{}
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(k, "COMET_") || done[k] {
			continue
		}
		done[k] = true
		known, retired := envKnown(k)
		switch {
		case known:
		case retired != "":
			out = append(out, envWarning{k, k + " is no longer used (since " + retired + "), ignored"})
		default:
			msg := "unknown variable " + k + ", ignored"
			if near := nearestEnvName(k); near != "" {
				msg += " (did you mean " + near + "?)"
			}
			out = append(out, envWarning{k, msg})
		}
	}
	return out
}

// nearestEnvName is the known name within 2 edits of k, "" if none.
func nearestEnvName(k string) string {
	envReg.Lock()
	names := slices.Collect(maps.Keys(envReg.seen))
	envReg.Unlock()
	names = append(names, envOtherNames...)
	slices.Sort(names)
	best, bestD := "", 3
	for _, n := range names {
		if d := editDistance(k, n, bestD); d < bestD {
			best, bestD = n, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance of a and b, or limit when it is
// limit or more.
func editDistance(a, b string, limit int) int {
	if d := len(a) - len(b); d >= limit || -d >= limit {
		return limit
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return min(prev[len(b)], limit)
}

// reportConfig reports the warnings loadConfig kept and those for unknown
// COMET_ names in environ, then lets later warnings go out at once. runServe
// calls it once its log is set up.
func reportConfig(c *Config, environ []string) {
	ws := append(c.warnings, takeEnvWarnings()...)
	ws = append(ws, unknownEnvWarnings(environ)...)
	envReg.Lock()
	envReg.live = true
	envReg.Unlock()
	for _, w := range ws {
		writeConfigWarning(w)
	}
}

// writeConfigWarning logs a configuration warning whatever COMET_LOG says:
// a "config warning" event in the log (the file with COMET_LOG_FILE, else
// stderr, which systemd sends to the journal), and with a log file a plain
// line on stderr as well, so that the journal shows it too.
func writeConfigWarning(w envWarning) {
	writeEvent("config warning", "var", w.name, "detail", w.msg)
	logMu.Lock()
	toFile := logOut != os.Stderr
	logMu.Unlock()
	if toFile {
		fmt.Fprintln(os.Stderr, "comet: config warning:", w.msg)
	}
}

func env(k, def string) string {
	noteEnv(k)
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

// envURLOff is a URL that can be switched off: set empty or "off" gives "".
func envURLOff(k, def string) string {
	noteEnv(k)
	v, ok := os.LookupEnv(k)
	if !ok {
		return def
	}
	if v = strings.TrimSpace(v); strings.EqualFold(v, "off") {
		return ""
	}
	return v
}

// envBool takes 1/true/yes/on and 0/false/no/off (any case); anything else
// is reported and gives def, so a typo cannot turn a default-on feature off.
func envBool(k string, def bool) bool {
	v := env(k, "")
	switch strings.ToLower(v) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	envWarn(k, fmt.Sprintf("bad boolean %s=%q (want 1/true/yes/on or 0/false/no/off), using %v", k, v, def))
	return def
}

func envInt(k string, def int) int {
	v := env(k, "")
	if v == "" {
		return def
	}
	if n, err := strconv.Atoi(v); err == nil {
		return n
	}
	envWarn(k, fmt.Sprintf("bad integer %s=%q, using %d", k, v, def))
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	v := env(k, "")
	if v == "" {
		return def
	}
	if v == "0" {
		return 0
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	envWarn(k, fmt.Sprintf("bad duration %s=%q, using %v", k, v, def))
	return def
}

// parseSize accepts plain bytes or KiB/MiB/GiB (also K/M/G, KB/MB/GB as binary units).
func parseSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	u := strings.ToUpper(s)
	for _, suf := range []struct {
		s string
		m int64
	}{{"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(u, suf.s) {
			mult, s = suf.m, strings.TrimSpace(s[:len(s)-len(suf.s)])
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n * mult, true
}

func envSize(k string, def int64) int64 {
	if v := env(k, ""); v != "" {
		if n, ok := parseSize(v); ok {
			return n
		}
		envWarn(k, fmt.Sprintf("bad size %s=%q, using %d", k, v, def))
	}
	return def
}

// loadConfig reads env vars, then flags from args (flags win). The
// warnings of the env helpers are kept in the Config for reportConfig; with
// a bad COMET_LOG the Config comes back with the error, for them.
func loadConfig(args []string) (*Config, error) {
	c := &Config{
		Listen:           env("COMET_LISTEN", "127.0.0.1:8787"),
		ModelMap:         env("COMET_MODEL_MAP", ""),
		Log:              env("COMET_LOG", "access"),
		MaxBody:          envSize("COMET_MAX_BODY", 16<<20),
		BodyBudget:       envSize("COMET_BODY_BUDGET", 128<<20),
		MaxConc:          envInt("COMET_MAX_CONCURRENCY", 512),
		AcctConc:         envInt("COMET_ACCOUNT_CONCURRENCY", 0),
		UpstreamConns:    envInt("COMET_UPSTREAM_CONNS", 4),
		HeaderTimeout:    envDur("COMET_HEADER_TIMEOUT", 10*time.Minute),
		ReqTimeout:       envDur("COMET_REQUEST_TIMEOUT", 15*time.Minute),
		IdleTimeout:      envDur("COMET_STREAM_IDLE_TIMEOUT", 5*time.Minute),
		Keepalive:        envDur("COMET_KEEPALIVE", 25*time.Second),
		EarlyCommit:      envDur("COMET_STREAM_EARLY_COMMIT", 20*time.Second),
		Drain:            envDur("COMET_DRAIN_TIMEOUT", 60*time.Second),
		StripParts:       envBool("COMET_STRIP_PARTS", true),
		StripStale:       envBool("COMET_STRIP_STALE_REASONING", true),
		PinItemIDs:       envBool("COMET_PIN_ITEM_IDS", true),
		CaptureDir:       env("COMET_CAPTURE_DIR", ""),
		SharedDir:        env("COMET_SHARED_DIR", ""),
		CapturePerHour:   envInt("COMET_CAPTURE_PER_HOUR", 2),
		CaptureMaxFiles:  envInt("COMET_CAPTURE_MAX_FILES", 200),
		CaptureMaxSize:   envSize("COMET_CAPTURE_MAX_SIZE", 256<<20),
		DrainIdle:        envDur("COMET_DRAIN_IDLE", 5*time.Second),
		LogFile:          env("COMET_LOG_FILE", ""),
		LogMaxSize:       envSize("COMET_LOG_MAX_SIZE", 64<<20),
		LogMaxFiles:      envInt("COMET_LOG_MAX_FILES", 5),
		ContextErrors:    envBool("COMET_CONTEXT_ERRORS", true),
		ContextCheck:     envBool("COMET_CONTEXT_CHECK", false),
		DocxText:         envBool("COMET_DOCX_TEXT", true),
		VideoFrames:      envBool("COMET_VIDEO_FRAMES", false),
		FFmpeg:           env("COMET_FFMPEG", "ffmpeg"),
		FFprobe:          env("COMET_FFPROBE", "ffprobe"),
		VideoSheets:      envInt("COMET_VIDEO_MAX_SHEETS", 4),
		FetchURLs:        envBool("COMET_FETCH_URLS", false),
		FetchMaxBytes:    envSize("COMET_FETCH_MAX_BYTES", 20<<20),
		SVGRender:        envBool("COMET_SVG_RENDER", false),
		ToolResultImages: envBool("COMET_TOOL_RESULT_IMAGES", true),
		ImageShrink:      envBool("COMET_IMAGE_SHRINK", true),
		ImageTrim:        envBool("COMET_IMAGE_TRIM", true),
		ImageClean:       envBool("COMET_IMAGE_CLEAN", true),
		ImageMaxSide:     envInt("COMET_IMAGE_MAX_SIDE", 2048),
		DJPEG:            env("COMET_DJPEG", "djpeg"),
		CJPEG:            env("COMET_CJPEG", "cjpeg"),
		ChatUpstreamMax:  envSize("COMET_CHAT_UPSTREAM_MAX_BODY", 5<<20),
		WebSearch:        envBool("COMET_WEB_SEARCH", false),
		SearchModel:      env("COMET_SEARCH_MODEL", "gpt-6-luna"),
		SearchRounds:     envInt("COMET_SEARCH_MAX_ROUNDS", 2),
		SearchTimeout:    envDur("COMET_SEARCH_TIMEOUT", 60*time.Second),
		SearchContext:    env("COMET_SEARCH_CONTEXT_SIZE", "low"),
		SearchEffort:     env("COMET_SEARCH_REASONING_EFFORT", "low"),

		StreamContinue:        envBool("COMET_STREAM_CONTINUE", false),
		StreamContinueModels:  env("COMET_STREAM_CONTINUE_MODELS", defContModels),
		StreamContinueMaxAge:  envDur("COMET_STREAM_CONTINUE_MAX_AGE", 25*time.Minute),
		StreamContinueMaxBody: envSize("COMET_STREAM_CONTINUE_MAX_BODY", 2<<20),
		StreamContinueBudget:  envSize("COMET_STREAM_CONTINUE_BUDGET", 0),

		UserAgent:        env("COMET_USER_AGENT", defUserAgent),
		UserAgentSet:     env("COMET_USER_AGENT", "") != "",
		ClientAutoUpdate: envBool("COMET_CLIENT_AUTOUPDATE", true),
		NPMRegistry:      strings.TrimRight(env("COMET_NPM_REGISTRY", defNPMRegistry), "/"),
		IdentityURL:      envURLOff("COMET_CLIENT_IDENTITY_URL", defIdentityURL),
		IntegrationID:    env("COMET_INTEGRATION_ID", defIntegrationID),
		APIVersion:       env("COMET_API_VERSION", defAPIVersion),
		APIVersionSet:    env("COMET_API_VERSION", "") != "",
		APIBase:          strings.TrimRight(env("COMET_API_BASE", ""), "/"),
		GitHubAPI:        strings.TrimRight(env("COMET_GITHUB_API", "https://api.github.com"), "/"),

		EditorVersion:       env("COMET_EDITOR_VERSION", ghEditorVersion),
		EditorPluginVersion: env("COMET_EDITOR_PLUGIN_VERSION", ghPluginVersion),
		GitHubUserAgent:     env("COMET_GITHUB_USER_AGENT", ghUserAgent),
		GitHubAPIVersion:    env("COMET_GITHUB_API_VERSION", ghAPIVersion),
	}
	c.warnings = takeEnvWarnings()
	fs := flag.NewFlagSet("comet", flag.ContinueOnError)
	fs.StringVar(&c.Listen, "listen", c.Listen, "listen address (COMET_LISTEN)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	switch c.Log {
	case "access", "error", "off":
	default:
		return c, fmt.Errorf("COMET_LOG must be access, error or off") // c: for its warnings
	}
	if c.MaxConc < 1 {
		c.MaxConc = 1
	}
	if c.AcctConc < 0 {
		c.AcctConc = 0
	}
	if c.LogMaxSize > 0 && c.LogMaxSize < 1<<20 {
		c.LogMaxSize = 1 << 20
	}
	if c.LogMaxFiles < 1 {
		c.LogMaxFiles = 1
	}
	if c.VideoSheets < 1 {
		c.VideoSheets = 1
	}
	if c.SearchRounds < 1 {
		c.SearchRounds = 1
	}
	if c.ImageMaxSide < 256 || c.ImageMaxSide > 8000 {
		c.ImageMaxSide = 2048
	}
	if c.SearchTimeout <= 0 {
		c.SearchTimeout = 60 * time.Second
	}
	if c.BodyBudget < c.MaxBody {
		c.BodyBudget = c.MaxBody
	}
	if c.StreamContinueBudget <= 0 {
		c.StreamContinueBudget = c.BodyBudget / 4
	}
	return c, nil
}

// features lists the optional features that are on, for the startup log.
func (c *Config) features() string {
	var f []string
	for _, x := range []struct {
		on   bool
		name string
	}{{c.ContextErrors, "context_errors"}, {c.ContextCheck, "context_check"}, {c.DocxText, "docx_text"},
		{c.EarlyCommit > 0, "early_commit"}, {c.ToolResultImages, "tool_result_images"}, {c.ImageShrink, "image_shrink"}, {c.ImageTrim, "image_trim"}, {c.ImageClean, "image_clean"},
		{c.VideoFrames, "video_frames"}, {c.FetchURLs, "fetch_urls"}, {c.SVGRender, "svg_render"}, {c.WebSearch, "web_search"}, {c.StreamContinue, "stream_continue"}, {c.CaptureDir != "", "capture"}, {c.SharedDir != "", "shared_cache"}} {
		if x.on {
			f = append(f, x.name)
		}
	}
	if len(f) == 0 {
		return "none"
	}
	return strings.Join(f, ",")
}
