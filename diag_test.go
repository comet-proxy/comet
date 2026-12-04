package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadTail(t *testing.T) {
	cases := []struct {
		name string
		ep   endpoint
		b    string
		want tailUsage
	}{
		{"chat stream", epChat, `data: {"choices":[{"delta":{},"finish_reason":"length"}]}` + "\n\n" +
			`data: {"choices":[],"finish_reason":null,"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":3}}}` + "\n\ndata: [DONE]\n\n",
			tailUsage{in: 10, out: 5, cached: 4, reasoning: 3, finish: "length"}},
		{"messages stream", epMessages, `event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"input_tokens":7,"cache_read_input_tokens":2,"output_tokens":9}}` + "\n\n",
			tailUsage{in: 7, out: 9, cached: 2, finish: "max_tokens"}},
		{"responses stream", epResponses, `"status":"incomplete","usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":0},"output_tokens":16,"output_tokens_details":{"reasoning_tokens":0}},"user":null},"sequence_number":20,"type":"response.incomplete"}` + "\n\n",
			tailUsage{in: 12, out: 16, finish: "incomplete"}},
		{"responses json", epResponses, `{"output":[{"status":"completed","type":"message"}],"status":"completed","usage":{"input_tokens":1,"output_tokens":2}}`,
			tailUsage{in: 1, out: 2, finish: "completed"}},
	}
	for _, c := range cases {
		if got := readTail([]byte(c.b), c.ep); got != c.want {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
		}
	}
	if !truncatedFinish("length") || !truncatedFinish("MAX_TOKENS") || truncatedFinish("stop") || truncatedFinish("") {
		t.Fatal("truncatedFinish")
	}
	if v := maxOutOf([]byte(`{"model":"x","max_completion_tokens":4096}`)); v != 4096 {
		t.Fatal(v)
	}
}

func TestCaptureKey(t *testing.T) {
	a := captureKey("m", 400, "prompt has 12345 tokens, limit 128000")
	b := captureKey("m", 400, "prompt has 999 tokens, limit 64000")
	if a != b || a != "m|400|prompt has # tokens, limit #" {
		t.Fatalf("%q %q", a, b)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestCapture(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, []string{"gho_aaa"}, func(c *Config) {
		c.CaptureDir, c.CapturePerHour, c.CaptureMaxFiles, c.CaptureMaxSize = dir, 2, 3, 1<<20
	})
	bad := func(msg string) reply {
		return reply{status: 400, body: `{"error":{"message":"` + msg + `","type":"invalid_request_error"}}`}
	}
	for i := 0; i < 3; i++ {
		h.f.push("cop-gho_aaa", bad("bad field 1"+strings.Repeat("0", i)))
		h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[{"role":"user","content":"secret prompt"}]}`, nil)
	}
	waitFor(t, func() bool { return h.s.stats.capturesSaved.Load() == 2 })
	if h.s.stats.capturesDropped.Load() != 1 {
		t.Fatalf("dropped %d", h.s.stats.capturesDropped.Load())
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("%d files", len(ents))
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ents[0].Name()))
	doc := mustJSON(t, raw)
	if doc["status"].(float64) != 400 || doc["path"] != "/v1/chat/completions" || !strings.Contains(string(raw), `"body":{"model":"chat-m"`) {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(string(raw), "sk-test") || strings.Contains(string(raw), "gho_aaa") {
		t.Fatal("credentials in capture")
	}
	if st, _ := os.Stat(filepath.Join(dir, ents[0].Name())); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	// two more kinds of error: the cap of 3 files drops the oldest
	for _, m := range []string{"other error", "third error"} {
		h.f.push("cop-gho_aaa", bad(m))
		h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	}
	waitFor(t, func() bool { return h.s.stats.capturesSaved.Load() == 4 })
	waitFor(t, func() bool { ents, _ = os.ReadDir(dir); return len(ents) == 3 })
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatal("temp file left", e.Name())
		}
	}
	// a rate limit is about the account: not captured
	h.f.push("cop-gho_aaa", reply{status: 429, body: `{"error":{"message":"slow down"}}`})
	h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
	time.Sleep(50 * time.Millisecond)
	if n := h.s.stats.capturesSaved.Load() + h.s.stats.capturesDropped.Load(); n != 5 {
		t.Fatalf("429 sampled: %d", n)
	}
}

func TestCaptureOff(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	if h.s.capture != nil {
		t.Fatal("capture on by default")
	}
	h.f.push("cop-gho_aaa", reply{status: 400, body: `{"error":{"message":"x"}}`})
	h.do(t, "/v1/chat/completions", `{"model":"chat-m","messages":[]}`, nil)
}

func TestCaptureDirState(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "/var/lib/comet/a:/other")
	if d := captureDir("captures"); d != "/var/lib/comet/a/captures" {
		t.Fatal(d)
	}
	if d := captureDir("/abs"); d != "/abs" {
		t.Fatal(d)
	}
}

func TestAccessLogFinish(t *testing.T) {
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.push("cop-gho_aaa", reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: []string{
		`data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"length"}]}` + "\n\n",
		`data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":2}}}` + "\n\ndata: [DONE]\n\n"}})
	h.do(t, "/v1/chat/completions", `{"model":"chat-m","stream":true,"max_tokens":8,"messages":[]}`, nil)
	waitFor(t, func() bool { return strings.Contains(h.logs.String(), "finish=") })
	l := h.logs.String()
	for _, w := range []string{"in_tok=3", "out_tok=8", "cached_tok=2", "max_out=8", "finish=length"} {
		if !strings.Contains(l, w) {
			t.Fatalf("missing %s in %s", w, l)
		}
	}
	if h.s.stats.truncated.Load() != 1 {
		t.Fatal("truncated not counted")
	}
}

// TestDrain: an idle keep-alive connection is retired by the client after a
// "Connection: close" answer, and an in-flight request finishes.
func TestDrain(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{stats: newStats()}
	release := make(chan struct{})
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			w.Header().Set("Connection", "close")
		}
		if r.URL.Path == "/slow" {
			<-release
		}
		_, _ = io.WriteString(w, "ok")
	})}
	ct := &connTracker{}
	hs.ConnState = ct.track
	go func() { _ = hs.Serve(ln) }()
	url := "http://" + ln.Addr().String()
	tr := &http.Transport{}
	c := &http.Client{Transport: tr}
	get := func(p string) (*http.Response, error) {
		resp, err := c.Get(url + p)
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		return resp, err
	}
	if _, err := get("/"); err != nil { // leaves an idle keep-alive connection
		t.Fatal(err)
	}
	slowDone := make(chan error, 1)
	go func() {
		// no keep-alive: a connection that turns idle after its request would
		// (correctly) hold the idle wait for the full COMET_DRAIN_IDLE
		_, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get(url + "/slow")
		slowDone <- err
	}()
	waitFor(t, func() bool { return ct.open() == 2 && ct.idle() == 1 })

	cfg := &Config{DrainIdle: 5 * time.Second, Drain: 5 * time.Second}
	drained := make(chan struct{})
	start := time.Now()
	go func() { drain(s, hs, ln, ct, cfg, true); close(drained) }()
	waitFor(t, func() bool { return s.draining.Load() })
	resp, err := get("/") // reuses the idle connection
	if err != nil || !resp.Close {
		t.Fatalf("err %v, Connection: close not sent", err)
	}
	waitFor(t, func() bool { return ct.idle() == 0 })
	close(release)
	if err := <-slowDone; err != nil {
		t.Fatal("in-flight request:", err)
	}
	<-drained
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("drain took %v: the idle wait should end once no connection is idle", d)
	}
}

func TestUpdateHelpers(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	bin := []byte("binary")
	_ = tw.WriteHeader(&tar.Header{Name: "comet_v1_linux_arm64/README.md", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.WriteHeader(&tar.Header{Name: "comet_v1_linux_arm64/comet", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(bin)
	tw.Close()
	zw.Close()
	got, err := untarFile(buf.Bytes(), "comet_v1_linux_arm64/comet")
	if err != nil || string(got) != "binary" {
		t.Fatal(err, string(got))
	}
	if _, err := untarFile(buf.Bytes(), "nope"); err == nil {
		t.Fatal("missing file accepted")
	}
	sum := sha256.Sum256(buf.Bytes())
	sums := []byte("00 other.tar.gz\n" + hex.EncodeToString(sum[:]) + "  c.tar.gz\n")
	if err := checkSum(sums, "c.tar.gz", buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := checkSum(sums, "c.tar.gz", []byte("tampered")); err == nil {
		t.Fatal("bad checksum accepted")
	}
	if err := checkSum(sums, "d.tar.gz", buf.Bytes()); err == nil {
		t.Fatal("unlisted file accepted")
	}
}

// TestSDListener: accepting and closing keep working when another process
// switches the shared socket to blocking mode (systemd spawning the other
// instance does that unless NonBlocking=yes).
func TestSDListener(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	f, err := base.(*net.TCPListener).File() // a dup: same open file description
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(f.Fd()))
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := newSDListener(fd)
	if err != nil {
		t.Fatal(err)
	}
	if ln.Addr().String() != base.Addr().String() {
		t.Fatalf("addr %v want %v", ln.Addr(), base.Addr())
	}
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	get := func() {
		t.Helper()
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "ok" {
			t.Fatal(string(b))
		}
	}
	get()
	// what a systemd spawn does to the shared description
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	get() // accepted; the listener makes the socket non-blocking again first
	get()
	closed := make(chan struct{})
	go func() { _ = ln.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung: accept is blocking in the kernel")
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after Close")
	}
}
