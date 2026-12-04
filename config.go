package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Version strings Copilot checks. They age, so each can be overridden.
const (
	defUserAgent     = "copilot/1.0.75 (client/github/cli linux v24.16.0) term/unknown"
	defIntegrationID = "copilot-developer-cli"
	defAPIVersion    = "2026-07-01"

	// identity used for the token exchange and copilot_internal/user
	ghEditorVersion = "vscode/1.104.1"
	ghPluginVersion = "copilot-chat/0.31.2"
	ghUserAgent     = "GitHubCopilotChat/0.31.2"
	ghAPIVersion    = "2025-05-01"

	defCopilotAPI = "https://api.githubcopilot.com"
)

type Config struct {
	Listen        string
	TokensFile    string
	Tokens        []string
	APIKeys       []string
	APIKeysFile   string
	NoAuth        bool
	ModelMap      string
	Log           string
	MaxTries      int
	MaxBody       int64
	BodyBudget    int64
	MaxConc       int
	HeaderTimeout time.Duration
	ReqTimeout    time.Duration
	IdleTimeout   time.Duration
	Keepalive     time.Duration
	EarlyCommit   time.Duration // streaming: send headers ourselves after this long without upstream headers
	Drain         time.Duration
	Reload        time.Duration
	Cool402       time.Duration
	StripParts    bool
	StripStale    bool
	PinItemIDs    bool

	CaptureDir      string // failed-request samples (capture.go); "" = off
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

	ToolResultImages bool  // Gemini: data URL images in tool results become image parts
	ImageShrink      bool  // downscale images that do not fit (images.go)
	ImageTrim        bool  // replace the oldest images when the body still does not fit
	ImageClean       bool  // on an upstream 400, drop corrupt images / ICC profiles and retry once
	ImageMaxSide     int   // long side of a downscaled image
	ChatUpstreamMax  int64 // Copilot's /chat/completions body limit (413 above it)

	WebSearch     bool
	SearchModel   string
	SearchRounds  int
	SearchTimeout time.Duration
	SearchContext string
	SearchEffort  string

	UserAgent     string
	IntegrationID string
	APIVersion    string
	APIBase       string
	GitHubAPI     string
	GitHubWeb     string
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envBool(k string, def bool) bool {
	v := strings.ToLower(env(k, ""))
	switch v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(env(k, "")); err == nil {
		return n
	}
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
	fmt.Fprintf(os.Stderr, "comet: bad duration %s=%q, using %v\n", k, v, def)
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
		fmt.Fprintf(os.Stderr, "comet: bad size %s=%q, using %d\n", k, v, def)
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func defaultTokensFile() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(h, ".config")
		}
	}
	if dir == "" {
		return "tokens"
	}
	return filepath.Join(dir, "comet", "tokens")
}

// loadConfig reads env vars, then flags from args (flags win).
func loadConfig(args []string) (*Config, error) {
	c := &Config{
		Listen:           env("COMET_LISTEN", "127.0.0.1:8787"),
		TokensFile:       env("COMET_TOKENS_FILE", defaultTokensFile()),
		Tokens:           splitList(env("COMET_TOKEN", "")),
		APIKeys:          splitList(env("COMET_API_KEYS", "")),
		APIKeysFile:      env("COMET_API_KEYS_FILE", ""),
		NoAuth:           envBool("COMET_NO_AUTH", false),
		ModelMap:         env("COMET_MODEL_MAP", ""),
		Log:              env("COMET_LOG", "access"),
		MaxTries:         envInt("COMET_MAX_TRIES", 3),
		MaxBody:          envSize("COMET_MAX_BODY", 16<<20),
		BodyBudget:       envSize("COMET_BODY_BUDGET", 128<<20),
		MaxConc:          envInt("COMET_MAX_CONCURRENCY", 512),
		HeaderTimeout:    envDur("COMET_HEADER_TIMEOUT", 5*time.Minute),
		ReqTimeout:       envDur("COMET_REQUEST_TIMEOUT", 15*time.Minute),
		IdleTimeout:      envDur("COMET_STREAM_IDLE_TIMEOUT", 5*time.Minute),
		Keepalive:        envDur("COMET_KEEPALIVE", 25*time.Second),
		EarlyCommit:      envDur("COMET_STREAM_EARLY_COMMIT", 20*time.Second),
		Drain:            envDur("COMET_DRAIN_TIMEOUT", 60*time.Second),
		Reload:           envDur("COMET_RELOAD_INTERVAL", 5*time.Second),
		Cool402:          envDur("COMET_COOLDOWN_402", 6*time.Hour),
		StripParts:       envBool("COMET_STRIP_PARTS", true),
		StripStale:       envBool("COMET_STRIP_STALE_REASONING", true),
		PinItemIDs:       envBool("COMET_PIN_ITEM_IDS", true),
		CaptureDir:       env("COMET_CAPTURE_DIR", ""),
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
		ToolResultImages: envBool("COMET_TOOL_RESULT_IMAGES", true),
		ImageShrink:      envBool("COMET_IMAGE_SHRINK", true),
		ImageTrim:        envBool("COMET_IMAGE_TRIM", true),
		ImageClean:       envBool("COMET_IMAGE_CLEAN", true),
		ImageMaxSide:     envInt("COMET_IMAGE_MAX_SIDE", 2048),
		ChatUpstreamMax:  envSize("COMET_CHAT_UPSTREAM_MAX_BODY", 5<<20),
		WebSearch:        envBool("COMET_WEB_SEARCH", false),
		SearchModel:      env("COMET_SEARCH_MODEL", "gpt-6-luna"),
		SearchRounds:     envInt("COMET_SEARCH_MAX_ROUNDS", 2),
		SearchTimeout:    envDur("COMET_SEARCH_TIMEOUT", 60*time.Second),
		SearchContext:    env("COMET_SEARCH_CONTEXT_SIZE", "low"),
		SearchEffort:     env("COMET_SEARCH_REASONING_EFFORT", "low"),
		UserAgent:        env("COMET_USER_AGENT", defUserAgent),
		IntegrationID:    env("COMET_INTEGRATION_ID", defIntegrationID),
		APIVersion:       env("COMET_API_VERSION", defAPIVersion),
		APIBase:          strings.TrimRight(env("COMET_API_BASE", ""), "/"),
		GitHubAPI:        strings.TrimRight(env("COMET_GITHUB_API", "https://api.github.com"), "/"),
		GitHubWeb:        strings.TrimRight(env("COMET_GITHUB_WEB", "https://github.com"), "/"),
	}
	fs := flag.NewFlagSet("comet", flag.ContinueOnError)
	fs.StringVar(&c.Listen, "listen", c.Listen, "listen address (COMET_LISTEN)")
	fs.StringVar(&c.TokensFile, "tokens", c.TokensFile, "GitHub tokens file (COMET_TOKENS_FILE)")
	keys := fs.String("keys", "", "client API keys, comma separated (COMET_API_KEYS)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if *keys != "" {
		c.APIKeys = splitList(*keys)
	}
	switch c.Log {
	case "access", "error", "off":
	default:
		return nil, fmt.Errorf("COMET_LOG must be access, error or off")
	}
	if c.MaxTries < 1 {
		c.MaxTries = 1
	}
	if c.MaxConc < 1 {
		c.MaxConc = 1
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
		{c.VideoFrames, "video_frames"}, {c.FetchURLs, "fetch_urls"}, {c.WebSearch, "web_search"}, {c.CaptureDir != "", "capture"}} {
		if x.on {
			f = append(f, x.name)
		}
	}
	if len(f) == 0 {
		return "none"
	}
	return strings.Join(f, ",")
}
