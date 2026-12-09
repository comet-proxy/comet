package main

// Failed-request capture (COMET_CAPTURE_DIR, default off).
//
// When Copilot rejects a request with a 4xx that is about the request itself
// (not 401/402/403/429, which are about the account), comet saves the body it
// sent upstream, so the failure can be replayed. Samples are bucketed by
// (upstream model, status, error message with digits masked): at most
// COMET_CAPTURE_PER_HOUR files per bucket per hour, so one broken client
// retrying in a loop leaves a few files, not thousands. The directory is
// capped by COMET_CAPTURE_MAX_FILES and COMET_CAPTURE_MAX_SIZE; the oldest
// files go first (names start with the time, so name order is time order).
//
// Off by default: the files hold whole prompts. Headers (keys, tokens) and
// query strings are never saved. Work happens only on the failure path; the
// write is done by one background goroutine and a full queue drops the sample.
//
// A file is one JSON object:
//
//	{"ts":..., "id":..., "path":"/v1/chat/completions", "upstream":"/chat/completions",
//	 "model":..., "up_model":..., "status":400, "error":"<upstream body>", "body":{...}}
//
// For Gemini requests "body" is the translated chat request Copilot saw.

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type capturer struct {
	dir      string
	perHour  int
	maxFiles int
	maxBytes int64
	st       *stats

	mu      sync.Mutex
	hour    int64
	buckets map[string]int

	q chan captureJob
}

type captureJob struct {
	name string
	head []byte   // the JSON object up to `"body":`
	bb   *bodyBuf // retained; released after the write
	b    []byte
}

// captureDir resolves a relative COMET_CAPTURE_DIR against systemd's
// $STATE_DIRECTORY (StateDirectory=), so the units can keep each instance's
// samples in its own writable directory.
func captureDir(dir string) string {
	if dir == "" || filepath.IsAbs(dir) {
		return dir
	}
	if sd := os.Getenv("STATE_DIRECTORY"); sd != "" {
		if i := strings.IndexByte(sd, ':'); i >= 0 {
			sd = sd[:i]
		}
		return filepath.Join(sd, dir)
	}
	return dir
}

func newCapturer(cfg *Config, st *stats) *capturer {
	dir := captureDir(cfg.CaptureDir)
	if dir == "" {
		return nil
	}
	c := &capturer{dir: dir, perHour: max(cfg.CapturePerHour, 1), maxFiles: max(cfg.CaptureMaxFiles, 1),
		maxBytes: cfg.CaptureMaxSize, st: st, buckets: map[string]int{}, q: make(chan captureJob, 4)}
	go c.run()
	return c
}

// captureKey masks digits (ids, counts, sizes) so one kind of error is one bucket.
func captureKey(model string, status int, msg string) string {
	var sb strings.Builder
	sb.WriteString(model)
	sb.WriteByte('|')
	sb.WriteString(strconv.Itoa(status))
	sb.WriteByte('|')
	digit := false
	for i := 0; i < len(msg) && sb.Len() < 200; i++ {
		c := msg[i]
		if c >= '0' && c <= '9' {
			if !digit {
				sb.WriteByte('#')
			}
			digit = true
			continue
		}
		digit = false
		sb.WriteByte(c)
	}
	return sb.String()
}

func (c *capturer) allow(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h := now.Unix() / 3600; h != c.hour {
		c.hour, c.buckets = h, map[string]int{}
	}
	if c.buckets[key] >= c.perHour {
		return false
	}
	c.buckets[key]++
	return true
}

// add samples one failed request. bb is retained until the file is written.
func (c *capturer) add(ri *reqInfo, path string, status int, errBody []byte, bb *bodyBuf) {
	if c == nil || ri.ctype != "" { // a multipart body would not make a JSON capture
		return
	}
	msg, _, _ := errorFields(errBody)
	if msg == "" {
		msg = string(errBody[:min(len(errBody), 200)])
	}
	now := time.Now().UTC()
	if !c.allow(captureKey(ri.upModel, status, msg), now) {
		c.st.capturesDropped.Add(1)
		return
	}
	id := ri.requestID
	h := make([]byte, 0, 512+len(errBody))
	h = append(h, `{"ts":`...)
	h = append(h, quoteJSON(now.Format(time.RFC3339Nano))...)
	h = append(h, `,"id":`...)
	h = append(h, quoteJSON(id)...)
	h = append(h, `,"path":`...)
	h = append(h, quoteJSON(path)...)
	h = append(h, `,"upstream":`...)
	h = append(h, quoteJSON(ri.upPath())...)
	h = append(h, `,"model":`...)
	h = append(h, quoteJSON(ri.model)...)
	h = append(h, `,"up_model":`...)
	h = append(h, quoteJSON(ri.upModel)...)
	h = append(h, `,"status":`...)
	h = strconv.AppendInt(h, int64(status), 10)
	h = append(h, `,"error":`...)
	h = append(h, quoteJSON(string(errBody))...)
	h = append(h, `,"body":`...)

	if len(id) > 8 {
		id = id[:8]
	}
	name := now.Format("20060102T150405.000Z") + "_" + slug(ri.upModel) + "_" + strconv.Itoa(status) + "_" + slug(id) + ".json"
	bb.retain()
	select {
	case c.q <- captureJob{name: name, head: h, bb: bb, b: bb.b}:
	default:
		bb.release()
		c.st.capturesDropped.Add(1)
	}
}

// slug keeps [A-Za-z0-9.-] and turns anything else into '-'.
func slug(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			b[i] = '-'
		}
	}
	if len(b) > 64 {
		b = b[:64]
	}
	return string(b)
}

func (c *capturer) run() {
	for j := range c.q {
		err := c.write(j)
		j.bb.release()
		if err != nil {
			logEvent("capture failed", "dir", c.dir, "err", err.Error())
			continue
		}
		c.st.capturesSaved.Add(1)
		c.prune()
	}
}

func (c *capturer) write(j captureJob) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(c.dir, "."+j.name+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	body := j.b
	var quoted []byte
	if end, ok := skipValue(body, skipWS(body, 0)); !ok || skipWS(body, end) != len(body) {
		quoted = quoteJSON(string(body)) // not one JSON value: keep it as a string
	}
	_, err = f.Write(j.head)
	if err == nil {
		if quoted != nil {
			_, err = f.Write(quoted)
		} else {
			_, err = f.Write(body)
		}
	}
	if err == nil {
		_, err = f.Write([]byte("}\n"))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(c.dir, j.name))
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// prune deletes the oldest samples beyond the file and size caps. Instances
// given the same directory may prune it at the same time: a sample already
// gone counts as deleted (removeGone), or each would delete more than the
// caps ask.
func (c *capturer) prune() {
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type fi struct {
		name string
		size int64
	}
	var files []fi
	var total int64
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".json") || n == "" || n[0] < '0' || n[0] > '9' {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fi{n, info.Size()})
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	for len(files) > 1 && (len(files) > c.maxFiles || (c.maxBytes > 0 && total > c.maxBytes)) {
		if removeGone(filepath.Join(c.dir, files[0].name)) {
			total -= files[0].size
		}
		files = files[1:]
	}
}
