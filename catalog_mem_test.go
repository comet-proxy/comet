package main

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// realisticModels is a /models body shaped like Copilot's: n models of about
// 2.5 KB each (Copilot's rows carry long capability and policy blocks).
func realisticModels(n int, salt string) []byte {
	var b strings.Builder
	b.WriteString(`{"object":"list","data":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"model-%02d%s","name":"Model %d","object":"model","vendor":"Vendor","version":"model-%02d-2026-01-01",`+
			`"model_picker_enabled":true,"preview":false,"supported_endpoints":["/chat/completions","/responses"],`+
			`"capabilities":{"family":"family-%d","object":"model_capabilities","tokenizer":"o200k_base","type":"chat",`+
			`"limits":{"max_context_window_tokens":200000,"max_output_tokens":64000,"max_prompt_tokens":128000,`+
			`"vision":{"max_prompt_image_size":3145728,"max_prompt_images":5,"supported_media_types":["image/jpeg","image/png","image/webp","image/gif"]}},`+
			`"supports":{"parallel_tool_calls":true,"streaming":true,"structured_outputs":true,"tool_calls":true,"vision":true}},`+
			`"policy":{"state":"enabled","terms":"%s"},"billing":{"is_premium":true,"multiplier":1,"restricted_to":["pro","pro_plus","business","enterprise"]}}`,
			i, salt, i, i, i, strings.Repeat("Enable access to the latest model from this vendor in GitHub Copilot. ", 24))
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

// BenchmarkCatalogLookup is the per-request catalog work: has, lookup,
// promptLimit and the rendered body.
func BenchmarkCatalogLookup(b *testing.B) {
	rows, _ := parseModels(realisticModels(40, ""))
	ca := &clientAcct{}
	ca.cat.set(rows)
	cat := &ca.cat
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if has := cat.has(); !has("model-17") {
			b.Fatal("has")
		}
		if m, ok := cat.lookup("model-17"); !ok || m == 0 || cat.promptLimit("model-17") == 0 || cat.rendered.Load() == nil {
			b.Fatal("lookup")
		}
	}
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// TestCatalogHeapPerAccount reports the heap each cached account costs when
// all of them carry the same realistic list, with the Gemini list rendered.
// It measures; it does not assert (the race detector changes the numbers).
func TestCatalogHeapPerAccount(t *testing.T) {
	if testing.Short() {
		t.Skip("measurement")
	}
	for _, same := range []bool{true, false} {
		measureCatalogHeap(t, same)
	}
}

func measureCatalogHeap(t *testing.T, same bool) {
	body := realisticModels(40, "")
	const n = 200
	bodies := make([][]byte, n)
	for i := range bodies {
		bodies[i] = body
		if !same {
			bodies[i] = realisticModels(40, fmt.Sprintf("-%d", i))
		}
	}
	accts := make([]*clientAcct, n)
	before := heapInUse()
	for i := range accts {
		rows, err := parseModels(append([]byte(nil), bodies[i]...))
		if err != nil {
			t.Fatal(err)
		}
		ca := &clientAcct{}
		ca.cat.set(rows)
		geminiModels(&ca.cat)
		accts[i] = ca
	}
	after := heapInUse()
	t.Logf("same list=%v: list %d bytes, %d models; heap per account %d bytes (%d accounts)", same, len(body), 40, int64(after-before)/n, n)
	runtime.KeepAlive(accts)
	runtime.KeepAlive(bodies)
}
