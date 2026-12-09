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

// TestCatalogHeapPerAccount: accounts that carry the same realistic list
// (Gemini list rendered) cost next to nothing each, because the list is
// shared. Before sharing each cost about 227 KB. With -v it also reports the
// cost when every account has a list of its own.
func TestCatalogHeapPerAccount(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("heap measurement")
	}
	if per := measureCatalogHeap(t, true); per > 16<<10 {
		t.Fatalf("accounts with the same list cost %d bytes each: the list is not shared", per)
	}
	if testing.Verbose() {
		measureCatalogHeap(t, false)
	}
}

func measureCatalogHeap(t *testing.T, same bool) int64 {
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
	per := (int64(after) - int64(before)) / n
	t.Logf("same list=%v: list %d bytes, %d models; heap per account %d bytes (%d accounts)", same, len(body), 40, per, n)
	runtime.KeepAlive(accts)
	runtime.KeepAlive(bodies)
	return per
}
