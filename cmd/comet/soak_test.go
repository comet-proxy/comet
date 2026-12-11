package main

import (
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSoak runs only via scripts/soak.sh (COMET_SOAK_SECONDS set).
func TestSoak(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("COMET_SOAK_SECONDS"))
	if secs <= 0 {
		t.Skip("set COMET_SOAK_SECONDS (see scripts/soak.sh)")
	}
	conc, _ := strconv.Atoi(os.Getenv("COMET_SOAK_CONC"))
	limit, _ := strconv.Atoi(os.Getenv("COMET_SOAK_LIMIT_MB"))
	h := newHarness(t, []string{"gho_a"}, func(c *Config) {
		c.Log = "off"
		c.Keepalive = time.Second
		c.AcctConc = 0 // every stream is one token's: the soak measures COMET_SOAK_CONC of them
	})
	logMode.Store("off")
	defer logMode.Store("access")
	chunks := make([]string, 50)
	for i := range chunks {
		chunks[i] = "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", 200) + "\"}}]}\n\n"
	}
	stop := time.Now().Add(time.Duration(secs) * time.Second)
	var wg sync.WaitGroup
	var peak uint64
	var mu sync.Mutex
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				for _, tk := range []string{"gho_a", "gho_b", "gho_c"} {
					h.f.push(tk, reply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, chunks: chunks, gap: 100 * time.Millisecond})
				}
				req, _ := http.NewRequest("POST", h.srv.URL+"/chat/completions", strings.NewReader(`{"model":"chat-m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
				req.Header.Set("Authorization", "Bearer gho_aaa")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	go func() {
		for time.Now().Before(stop) {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			mu.Lock()
			peak = max(peak, ms.HeapInuse+ms.StackInuse)
			mu.Unlock()
			time.Sleep(time.Second)
		}
	}()
	wg.Wait()
	t.Logf("peak heap+stack (comet + fake upstream + client in one process): %d MiB", peak>>20)
	if limit > 0 && peak>>20 > uint64(limit)*3 {
		t.Fatalf("memory above budget")
	}
}
