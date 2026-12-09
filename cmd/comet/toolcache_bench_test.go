package main

import (
	"math/rand"
	"strconv"
	"testing"
)

// BenchmarkGeminiTools: what translating an agent's tools costs per request,
// translated each time without toolCache (fresh), with it emptied before
// each request (miss: translated and kept) and from it (cached: every
// iteration after the first is a hit). The body is a realistic tool set
// (realisticTools) and a short conversation; "none" is the conversation
// without tools.
//
//	scripts/qgo.sh test -run '^$' -bench GeminiTools -benchtime 200x ./cmd/comet
func BenchmarkGeminiTools(b *testing.B) {
	conv := `"contents":[{"role":"user","parts":[{"text":"list the open issues"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"github_list_1","args":{"owner":"o","repo":"r"}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"github_list_1","response":{"output":"[]"}}}]}]`
	for _, n := range []int{0, 50, 100, 200, 300} {
		body := []byte(`{` + conv + `}`)
		name := "none"
		if n > 0 {
			body = []byte(`{"tools":` + realisticTools(rand.New(rand.NewSource(int64(n))), n) + `,` + conv + `}`)
			name = strconv.Itoa(n) + "tools_" + strconv.Itoa(len(body)>>10) + "KB"
		}
		for _, up := range []string{"gemini-2.5-pro", "gpt-5"} {
			for _, mode := range []string{"fresh", "miss", "cached"} {
				o := gemOpts{upModel: up, clientModel: "g", noToolCache: mode == "fresh"}
				b.Run(name+"/"+up+"/"+mode, func(b *testing.B) {
					dst := make([]byte, 0, len(body)+len(body)/8+4096)
					b.SetBytes(int64(len(body)))
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						if mode == "miss" {
							toolCacheReset()
						}
						if _, _, err := translateGemini(body, dst[:0], o); err != nil {
							b.Fatal(err.msg)
						}
					}
				})
			}
		}
	}
}
