package main

// Keepalives go by what the client last received, not by what upstream last
// sent (relay, stream.go): the Gemini translator turns some upstream bytes
// into nothing (reasoning the client did not ask for, a tool call's arguments
// until they close), and a proxy in front drops a connection that goes too
// long without a byte. The idle timeout still goes by upstream reads.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Short periods keep each test well under a second; the tests run in
// parallel. kaIdle is five keepalive periods: the idle timer is armed too.
const (
	kaPeriod = 30 * time.Millisecond
	kaIdle   = 150 * time.Millisecond
	kaGap    = 3 * time.Millisecond // between upstream chunks that make no output
)

// kaHarness leaves image shrinking off, so that newServer does not touch the
// image tools' package state while other tests run in parallel. (newHarness
// still installs the shared log hook; these tests do not read the log.)
func kaHarness(t *testing.T, mod func(*Config)) *harness {
	t.Helper()
	return newHarness(t, []string{"gho_aaa"}, func(c *Config) {
		c.Keepalive = kaPeriod
		c.IdleTimeout = kaIdle
		c.ImageShrink = false
		if mod != nil {
			mod(c)
		}
	})
}

// drip is an upstream stream that writes one chunk every gap.
func drip(gap time.Duration, chunks ...string) reply {
	return reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: chunks, gap: gap}
}

// chatEv is one chat completion chunk whose only choice has the given delta members.
func chatEv(delta string) string {
	return `data: {"id":"c1","model":"gemini-x","choices":[{"index":0,"delta":{` + delta + `}}]}` + "\n\n"
}

const chatEnd = `data: {"choices":[{"index":0,"finish_reason":"stop","delta":{}}],"usage":{"prompt_tokens":3,"completion_tokens":9}}` + "\n\ndata: [DONE]\n\n"

// reasoning is n reasoning_text deltas.
func reasoning(n int) []string {
	var c []string
	for i := 0; i < n; i++ {
		c = append(c, chatEv(`"reasoning_text":"step `+strconv.Itoa(i)+`. "`))
	}
	return c
}

func gemStreamPath(sse bool) string {
	if sse {
		return "/v1beta/models/gemini-x:streamGenerateContent?alt=sse"
	}
	return "/v1beta/models/gemini-x:streamGenerateContent"
}

type timedAnswer struct {
	out     string
	maxGap  time.Duration // longest wait for the next bytes, from the response headers on
	elapsed time.Duration // from the response headers to the end
}

// timedGemini posts a Gemini request and reads the answer as it arrives.
func timedGemini(t *testing.T, h *harness, path, body string) timedAnswer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("x-goog-api-key", "gho_aaa")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var r timedAnswer
	var out strings.Builder
	buf := make([]byte, 64<<10)
	start := time.Now()
	last := start
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			now := time.Now()
			r.maxGap = max(r.maxGap, now.Sub(last))
			last = now
			out.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("reading the answer: %v (so far %q)", err, out.String())
		}
	}
	r.out, r.elapsed = out.String(), time.Since(start)
	return r
}

// gemAnswer splits a Gemini stream into its keepalives and its other events.
func gemAnswer(t *testing.T, out string, sse bool) (events []map[string]any, pings int) {
	t.Helper()
	if sse {
		pings = strings.Count(out, string(geminiPingSSE))
		for _, ev := range strings.Split(out, "\n\n") {
			if ev == "" || ev+"\n\n" == string(geminiPingSSE) {
				continue
			}
			events = append(events, sseEvents(t, ev+"\n\n")...)
		}
		return events, pings
	}
	if err := json.Unmarshal([]byte(out), &events); err != nil {
		t.Fatalf("not a JSON array: %v: %q", err, out)
	}
	// every element is one line followed by "\n\n"; a keepalive is "\n\n"
	return events, strings.Count(out, "\n")/2 - len(events)
}

// wantPings checks that the client got a keepalive about every period while
// the upstream bytes made no output.
func wantPings(t *testing.T, r timedAnswer, pings int, out string) {
	t.Helper()
	if want := int(r.elapsed/kaPeriod) / 3; pings < want || pings < 3 {
		t.Errorf("%d keepalives in %v, want at least %d: %q", pings, r.elapsed, max(want, 3), out)
	}
	if r.maxGap >= 6*kaPeriod {
		t.Errorf("the client waited %v for a byte (keepalive %v)", r.maxGap, kaPeriod)
	}
}

// Thoughts not asked for: upstream reasons for many keepalive periods and
// comet writes nothing of it, so the keepalives carry the stream; the idle
// timeout, shorter than the reasoning, does not fire.
func TestKeepaliveWhileReasoningIsDropped(t *testing.T) {
	t.Parallel()
	for _, sse := range []bool{true, false} {
		t.Run(map[bool]string{true: "sse", false: "array"}[sse], func(t *testing.T) {
			t.Parallel()
			h := kaHarness(t, nil)
			h.f.push("gho_aaa", drip(kaGap, append(reasoning(100), chatEv(`"content":"Done."`), chatEnd)...))
			r := timedGemini(t, h, gemStreamPath(sse), `{"contents":[{"parts":[{"text":"x"}]}]}`)
			events, pings := gemAnswer(t, r.out, sse)
			if r.elapsed < 8*kaPeriod {
				t.Fatalf("the reasoning took only %v", r.elapsed)
			}
			wantPings(t, r, pings, r.out)
			if len(events) != 2 || !strings.Contains(r.out, `"text":"Done."`) || !strings.Contains(r.out, `"finishReason":"STOP"`) ||
				strings.Contains(r.out, `"thought"`) || strings.Contains(r.out, "DEADLINE_EXCEEDED") {
				t.Fatalf("answer: %q", r.out)
			}
		})
	}
}

// A tool call whose arguments stream for many keepalive periods (a model
// writing a file) is sent once they close; the keepalives carry the stream
// until then. With web search on, calls are held until the round ends.
func TestKeepaliveWhileToolArgumentsStream(t *testing.T) {
	t.Parallel()
	const decl = `{"functionDeclarations":[{"name":"write","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"},"content":{"type":"STRING"}}}}]}`
	for _, search := range []bool{false, true} {
		t.Run(map[bool]string{false: "stream", true: "web search on"}[search], func(t *testing.T) {
			t.Parallel()
			h := kaHarness(t, func(c *Config) { c.WebSearch = search })
			call := func(fn string) string { return chatEv(`"tool_calls":[{"index":0,` + fn + `}]`) }
			chunks := []string{call(`"id":"call_w","type":"function","function":{"name":"write","arguments":"{\"path\":\"a.txt\",\"content\":\""}`)}
			for i := 0; i < 100; i++ {
				chunks = append(chunks, call(`"function":{"arguments":"xxxxxxxx"}`))
			}
			chunks = append(chunks, call(`"function":{"arguments":"\"}"}`),
				`data: {"choices":[{"index":0,"finish_reason":"tool_calls","delta":{}}],"usage":{"prompt_tokens":3,"completion_tokens":9}}`+"\n\ndata: [DONE]\n\n")
			h.f.push("gho_aaa", drip(kaGap, chunks...))
			tools := decl
			if search {
				tools = `{"googleSearch":{}},` + decl
			}
			r := timedGemini(t, h, gemStreamPath(true), `{"contents":[{"parts":[{"text":"write it"}]}],"tools":[`+tools+`]}`)
			events, pings := gemAnswer(t, r.out, true)
			if r.elapsed < 8*kaPeriod {
				t.Fatalf("the arguments took only %v", r.elapsed)
			}
			wantPings(t, r, pings, r.out)
			var calls []map[string]any
			for _, ev := range events {
				if ev["candidates"] == nil {
					t.Fatalf("event %v in %q", ev, r.out)
				}
				for _, p := range partsOf(ev) {
					if fc, ok := p["functionCall"].(map[string]any); ok {
						calls = append(calls, fc)
					}
				}
			}
			if len(calls) != 1 || calls[0]["name"] != "write" {
				t.Fatalf("calls %v in %q", calls, r.out)
			}
			args, _ := calls[0]["args"].(map[string]any)
			if args["path"] != "a.txt" || args["content"] != strings.Repeat("x", 800) {
				t.Fatalf("args %v", args)
			}
		})
	}
}

// Thoughts asked for: the reasoning is the output, and no keepalive is added
// while it flows.
func TestNoKeepaliveWhileReasoningIsShown(t *testing.T) {
	t.Parallel()
	h := kaHarness(t, func(c *Config) { c.Keepalive = 100 * time.Millisecond; c.IdleTimeout = time.Second })
	h.f.push("gho_aaa", drip(5*time.Millisecond, append(reasoning(50), chatEv(`"content":"Done."`), chatEnd)...))
	r := timedGemini(t, h, gemStreamPath(true), `{"contents":[{"parts":[{"text":"x"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`)
	events, pings := gemAnswer(t, r.out, true)
	if pings != 0 || len(events) != 52 || strings.Count(r.out, `"thought":true`) != 50 || r.elapsed < 200*time.Millisecond {
		t.Fatalf("%d keepalives, %d events in %v: %q", pings, len(events), r.elapsed, r.out)
	}
}

// An upstream that sends nothing at all is still cut by the idle timeout,
// although the keepalives keep the client side busy.
func TestIdleTimeoutDespiteKeepalives(t *testing.T) {
	t.Parallel()
	for _, sse := range []bool{true, false} {
		t.Run(map[bool]string{true: "sse", false: "array"}[sse], func(t *testing.T) {
			t.Parallel()
			h := kaHarness(t, nil)
			rep := drip(0, chatEv(`"content":"Hi"`))
			rep.hold = make(chan struct{}) // never released: upstream goes silent
			h.f.push("gho_aaa", rep)
			r := timedGemini(t, h, gemStreamPath(sse), `{"contents":[{"parts":[{"text":"x"}]}]}`)
			events, pings := gemAnswer(t, r.out, sse)
			if len(events) != 2 || !strings.Contains(r.out, `"text":"Hi"`) || pings < 2 || r.elapsed > 2*time.Second {
				t.Fatalf("%d keepalives in %v: %q", pings, r.elapsed, r.out)
			}
			if e, _ := events[1]["error"].(map[string]any); e == nil || e["status"] != "DEADLINE_EXCEEDED" {
				t.Fatalf("last event %v", events[1])
			}
		})
	}
}

// After the stream's last event (the closing chunk, or an error) nothing more
// goes to the client, keepalives included: neither while upstream holds the
// connection open in silence nor while it keeps sending bytes comet drops.
func TestNoKeepaliveAfterLastEvent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		rep  reply
		last string // in the last event
	}{
		{"silent after the end", func() reply {
			r := drip(0, chatEv(`"content":"Hi"`), chatEnd)
			r.hold = make(chan struct{})
			return r
		}(), `"finishReason":"STOP"`},
		{"busy after an error", drip(kaGap, append([]string{chatEv(`"content":"Hi"`), `data: {"error":{"message":"boom"}}` + "\n\n"}, reasoning(60)...)...),
			`upstream error: boom`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := kaHarness(t, nil)
			h.f.push("gho_aaa", c.rep)
			r := timedGemini(t, h, gemStreamPath(true), `{"contents":[{"parts":[{"text":"x"}]}]}`)
			frames := strings.Split(strings.TrimSuffix(r.out, "\n\n"), "\n\n")
			if r.elapsed < 2*kaPeriod || !strings.Contains(frames[len(frames)-1], c.last) {
				t.Fatalf("after %v: %q", r.elapsed, r.out)
			}
		})
	}
}

// Keepalives go between events only. Passthrough writes a partial event as
// it comes, and no keepalive follows it until the event is complete; a
// filter holds a partial line back, so the client is still between events.
func TestKeepaliveOnlyAtEventBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, path, body string
		hdr              map[string]string
		chunks           []string
		want             string // pattern
	}{
		{"messages passthrough", "/v1/messages", `{"model":"claude-sonnet-4.5","stream":true,"max_tokens":5,"messages":[]}`,
			map[string]string{"Anthropic-Version": "2023-06-01"},
			[]string{"event: a\ndata: {\"n\":1}\n\n", "event: b\ndata: {\"n\":", "2}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
			`^(: ping\n\n)*event: a\ndata: \{"n":1\}\n\n(: ping\n\n)+event: b\ndata: \{"n":2\}\n\nevent: message_stop\ndata: \{"type":"message_stop"\}\n\n$`},
		{"chat tool indexer", "/chat/completions", `{"model":"chat-m","stream":true,"messages":[]}`, nil,
			[]string{"data: {\"n\":1}\n\n", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":3`, `,"id":"t"}]}}]}` + "\n\ndata: [DONE]\n\n"},
			`^(: ping\n\n)*data: \{"n":1\}\n\n(: ping\n\n)+data: \{"choices":\[\{"index":0,"delta":\{"tool_calls":\[\{"index":0,"id":"t"\}\]\}\}\]\}\n\ndata: \[DONE\]\n\n$`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := kaHarness(t, func(cf *Config) { cf.Keepalive = 20 * time.Millisecond; cf.IdleTimeout = 0 })
			h.f.push("gho_aaa", drip(100*time.Millisecond, c.chunks...))
			_, out := h.do(t, c.path, c.body, c.hdr)
			if !regexp.MustCompile(c.want).MatchString(out) {
				t.Fatalf("%q", out)
			}
		})
	}
}

// pingRecorder is a ResponseWriter that counts keepalives and any write after
// the test marks relay as returned.
type pingRecorder struct {
	hdr      http.Header
	mu       sync.Mutex
	pings    int
	returned atomic.Bool
	late     atomic.Int32
}

func (w *pingRecorder) Header() http.Header              { return w.hdr }
func (w *pingRecorder) WriteHeader(int)                  {}
func (w *pingRecorder) Flush()                           {}
func (w *pingRecorder) SetWriteDeadline(time.Time) error { return nil }
func (w *pingRecorder) Write(p []byte) (int, error) {
	if w.returned.Load() {
		w.late.Add(1)
	}
	w.mu.Lock()
	w.pings += strings.Count(string(p), string(geminiPingSSE))
	w.mu.Unlock()
	return len(p), nil
}

// The timer that writes keepalives while upstream bytes are dropped stops
// with relay: nothing is written once it returned.
func TestKeepaliveStopsWithRelayWhileDropping(t *testing.T) {
	t.Parallel()
	s := &server{cfg: &Config{Keepalive: 10 * time.Millisecond, IdleTimeout: time.Second}}
	w := &pingRecorder{hdr: http.Header{}}
	st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true, ping: geminiPingSSE}
	pr, pw := io.Pipe()
	go func() {
		for _, c := range reasoning(40) {
			if _, err := io.WriteString(pw, c); err != nil {
				return
			}
			time.Sleep(kaGap)
		}
		_, _ = io.WriteString(pw, chatEnd)
		pw.Close()
	}()
	f := newGemStream(&gemReq{}, false, "gemini-x", "r1")
	if err := s.relay(st, pr, true, func() {}, f); err != nil {
		t.Fatal(err)
	}
	w.returned.Store(true)
	time.Sleep(50 * time.Millisecond)
	w.mu.Lock()
	pings := w.pings
	w.mu.Unlock()
	if pings < 3 || w.late.Load() != 0 {
		t.Fatalf("%d keepalives while dropping, %d writes after relay returned", pings, w.late.Load())
	}
}

// stampWriter records when each write began and returned; its first write
// blocks for hold, as on a client that stopped reading for a while.
type stampWriter struct {
	hdr    http.Header
	hold   time.Duration
	mu     sync.Mutex
	writes []stampedWrite
}

type stampedWrite struct {
	at, done time.Time
	p        string
}

func (w *stampWriter) Header() http.Header              { return w.hdr }
func (w *stampWriter) WriteHeader(int)                  {}
func (w *stampWriter) Flush()                           {}
func (w *stampWriter) SetWriteDeadline(time.Time) error { return nil }
func (w *stampWriter) Write(p []byte) (int, error) {
	at := time.Now()
	w.mu.Lock()
	first := len(w.writes) == 0
	w.mu.Unlock()
	if first {
		time.Sleep(w.hold)
	}
	w.mu.Lock()
	w.writes = append(w.writes, stampedWrite{at, time.Now(), string(p)})
	w.mu.Unlock()
	return len(p), nil
}

func (w *stampWriter) got() []stampedWrite {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]stampedWrite(nil), w.writes...)
}

// silentBody sends first (if any), then nothing for d, then ends.
func silentBody(first string, d time.Duration) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		if first != "" {
			_, _ = io.WriteString(pw, first)
		}
		time.Sleep(d)
		pw.Close()
	}()
	return pr
}

// A write that blocks (a client that stopped reading for a while) is not
// silence: the next keepalive is due a period after it returned, not at once.
func TestNoKeepaliveRightAfterABlockedWrite(t *testing.T) {
	t.Parallel()
	const ka = 20 * time.Millisecond
	s := &server{cfg: &Config{Keepalive: ka, IdleTimeout: time.Second}}
	w := &stampWriter{hdr: http.Header{}, hold: 5 * ka}
	st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true}
	if err := s.relay(st, silentBody("data: 1\n\n", 8*ka), true, func() {}, nil); err != nil {
		t.Fatal(err)
	}
	ws := w.got()
	if len(ws) < 2 || ws[0].p != "data: 1\n\n" || ws[1].p != string(pingComment) {
		t.Fatalf("writes %+v", ws)
	}
	if gap := ws[1].at.Sub(ws[0].done); gap < ka/2 {
		t.Fatalf("a keepalive %v after a write that blocked %v (keepalive %v)", gap, w.hold, ka)
	}
}

// The first keepalive is due a period after the client's last byte, which
// may come well before relay (or withPings) starts: the round before, in a
// web search; early commit's last keepalive, the stream's own headers being
// swallowed after a commit.
func TestFirstKeepaliveDueFromLastByte(t *testing.T) {
	t.Parallel()
	const ka = 60 * time.Millisecond
	cases := []struct {
		name string
		run  func(s *server, w *stampWriter, ago time.Time)
	}{
		{"relay after an earlier round", func(s *server, w *stampWriter, ago time.Time) {
			st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true, lastWrite: ago}
			_ = s.relay(st, silentBody("", 2*ka), true, func() {}, nil)
		}},
		{"relay after early commit", func(s *server, w *stampWriter, ago time.Time) {
			cw := &commitWriter{under: w, rc: http.NewResponseController(w), committed: true, sent: ago}
			st := &streamState{w: cw, rc: http.NewResponseController(cw), boundary: true}
			_ = s.relay(st, silentBody("", 2*ka), true, func() {}, nil)
		}},
		{"withPings between rounds", func(s *server, w *stampWriter, ago time.Time) {
			st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true, lastWrite: ago, ping: geminiPingSSE}
			s.withPings(st, func() { time.Sleep(2 * ka) })
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := &server{cfg: &Config{Keepalive: ka, IdleTimeout: time.Second}}
			w := &stampWriter{hdr: http.Header{}}
			start := time.Now()
			ago := start.Add(-ka * 9 / 10) // the client's last byte: due in about ka/10
			c.run(s, w, ago)
			ws := w.got()
			if len(ws) == 0 {
				t.Fatal("no keepalive")
			}
			if d := ws[0].at.Sub(start); d > ka/2 {
				t.Fatalf("first keepalive %v after the start, %v after the client's last byte (keepalive %v)", d, ws[0].at.Sub(ago), ka)
			}
		})
	}
}

// COMET_KEEPALIVE longer than the idle timeout, and 0, while upstream sends
// only what the translator drops.
func TestKeepaliveSettings(t *testing.T) {
	t.Parallel()
	busy := func(n int) reply { return drip(kaGap, append(reasoning(n), chatEv(`"content":"Done."`), chatEnd)...) }
	cases := []struct {
		name      string
		ka, idle  time.Duration
		rep       reply
		wantPings bool
		last      string // in the last event
	}{
		{"keepalive longer than the idle timeout", 200 * time.Millisecond, 120 * time.Millisecond,
			busy(150), true, `"finishReason":"STOP"`},
		{"keepalive longer than the idle timeout, upstream silent", 200 * time.Millisecond, 120 * time.Millisecond,
			func() reply { r := drip(0, chatEv(`"content":"Hi"`)); r.hold = make(chan struct{}); return r }(), false, "DEADLINE_EXCEEDED"},
		{"keepalive off", 0, kaIdle, busy(100), false, `"finishReason":"STOP"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := kaHarness(t, func(cf *Config) { cf.Keepalive, cf.IdleTimeout = c.ka, c.idle })
			h.f.push("gho_aaa", c.rep)
			r := timedGemini(t, h, gemStreamPath(true), `{"contents":[{"parts":[{"text":"x"}]}]}`)
			_, pings := gemAnswer(t, r.out, true)
			frames := strings.Split(strings.TrimSuffix(r.out, "\n\n"), "\n\n")
			if (pings > 0) != c.wantPings || !strings.Contains(frames[len(frames)-1], c.last) {
				t.Fatalf("%d keepalives in %v: %q", pings, r.elapsed, r.out)
			}
			if c.wantPings && r.maxGap >= 2*c.ka {
				t.Fatalf("the client waited %v for a byte (keepalive %v)", r.maxGap, c.ka)
			}
		})
	}
}

// stallBody sends nothing: once stopped it returns context.Canceled (what a
// cancelled upstream body returns), else io.EOF after d.
type stallBody struct {
	stop chan struct{}
	d    time.Duration
}

func (b *stallBody) Read([]byte) (int, error) {
	t := time.NewTimer(b.d)
	defer t.Stop()
	select {
	case <-b.stop:
		return 0, context.Canceled
	case <-t.C:
		return 0, io.EOF
	}
}

// A relay that starts with a keepalive overdue arms its timer at 0. Its
// first run must still find the timer and re-arm it, so a silent upstream is
// cut by the idle timeout: armed before relay held it, a run that came first
// left the stream with neither keepalive nor idle timeout.
// Serial on purpose: 600 relays ticking every 2 ms starve the timing-sensitive
// parallel keepalive tests if they overlap.
func TestOverdueRelaysStillIdleCut(t *testing.T) {
	s := &server{cfg: &Config{Keepalive: 2 * time.Millisecond, IdleTimeout: 8 * time.Millisecond}}
	n := rounds(20000)
	var missed atomic.Int32
	var wg sync.WaitGroup
	sem := make(chan struct{}, 600) // more relays than CPUs: starts get preempted
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			w := &flushDiscard{hdr: http.Header{}}
			st := &streamState{w: w, rc: http.NewResponseController(w), boundary: true, lastWrite: time.Now().Add(-time.Second)}
			// Long enough that only a relay the idle timeout never cut runs into it,
			// even when the host is loaded and callbacks run late.
			body := &stallBody{stop: make(chan struct{}), d: 5 * time.Second}
			var once sync.Once
			if err := s.relay(st, body, true, func() { once.Do(func() { close(body.stop) }) }, nil); !errors.Is(err, errIdle) {
				missed.Add(1)
			}
		}()
	}
	wg.Wait()
	if m := missed.Load(); m > 0 {
		t.Fatalf("%d of %d relays started with a keepalive overdue were not cut by the idle timeout", m, n)
	}
}
