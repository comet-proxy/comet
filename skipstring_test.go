package main

// skipString against the version that called IndexByte at every quote
// (refSkipString in scanref_test.go): same end and same ok on every input
// and from every start index.

import (
	"math/rand"
	"strings"
	"testing"
)

// checkSkipString compares new and old from every start index of b.
func checkSkipString(t testing.TB, b []byte) bool {
	t.Helper()
	for i := 0; i <= len(b); i++ {
		e, ok := skipString(b, i)
		re, rok := refSkipString(b, i)
		if e != re || ok != rok {
			t.Errorf("skipString(%q, %d) = %d %v, want %d %v", b, i, e, ok, re, rok)
			return false
		}
		v, vok := skipValue(b, i)
		rv, rvok := refSkipValue(b, i)
		if v != rv || vok != rvok {
			t.Errorf("skipValue(%q, %d) = %d %v, want %d %v", b, i, v, vok, rv, rvok)
			return false
		}
	}
	return true
}

func TestSkipStringEdgeCases(t *testing.T) {
	t.Parallel()
	var cases []string
	for _, s := range []string{
		``, `"`, `""`, `"a"`, `"\"`, `"\""`, `"\\"`, `"\\\"`, `"\\\""`, `"\\\\"`, `"a\`, `"a\\`, `"\`, `"abc`,
		`"\"\"\""`, `"\\\\\\\"x"`, `x"`, `"a"b"`, `"""`, `"\\"\"`,
	} {
		cases = append(cases, s)
	}
	// a closing quote, an escaped one, or none, at every distance from the
	// opening quote and from the end of the buffer, with backslash runs of
	// every length up to 9 (odd: escaped, even: not)
	for d := 0; d <= 80; d++ {
		for bs := 0; bs <= 9; bs++ {
			body := strings.Repeat("a", d) + strings.Repeat(`\`, bs)
			cases = append(cases, `"`+body+`"`, `"`+body+`"tail`, `"`+body, `"`+body+`"`+strings.Repeat("b", d)+`"`)
		}
	}
	// escaped quotes every k bytes, across eight-byte words and swarHop runs
	for k := 1; k <= 70; k++ {
		seg := strings.Repeat("x", k-1) + `\"`
		for reps := 1; reps <= 6; reps++ {
			s := `"` + strings.Repeat(seg, reps)
			cases = append(cases, s, s+`"`, s+`\\"`, s+`\`)
		}
	}
	for _, c := range cases {
		if !checkSkipString(t, []byte(c)) {
			return
		}
	}
}

func TestSkipStringRandom(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(5))
	const alpha = `""\\\aaaaaaaaaaaaaaa x` + "\x00\x80\xff"
	n := rounds(20000)
	for i := 0; i < n; i++ {
		b := make([]byte, r.Intn(120))
		for j := range b {
			b[j] = alpha[r.Intn(len(alpha))]
		}
		// sparse quotes too: long runs with a quote now and then
		if i%4 == 0 && len(b) > 0 {
			for j := range b {
				b[j] = 'q'
			}
			for k := r.Intn(4); k >= 0; k-- {
				b[r.Intn(len(b))] = '"'
				if p := r.Intn(len(b)); r.Intn(2) == 0 {
					b[p] = '\\'
				}
			}
		}
		if !checkSkipString(t, b) {
			return
		}
	}
}

// TestSkipStringRealBodies: every string of bodies shaped like real traffic.
func TestSkipStringRealBodies(t *testing.T) {
	t.Parallel()
	for _, c := range realBodies(16 << 10) {
		b := c.body
		for i := 0; i < len(b); i++ {
			if b[i] != '"' {
				continue
			}
			e, ok := skipString(b, i)
			re, rok := refSkipString(b, i)
			if e != re || ok != rok {
				t.Fatalf("%s: skipString at %d = %d %v, want %d %v", c.name, i, e, ok, re, rok)
			}
		}
		if e, ok := skipValue(b, 0); !ok || e != len(b) {
			t.Fatalf("%s: skipValue = %d %v", c.name, e, ok)
		}
	}
	// a long base64 payload and one with an escaped quote every 9 bytes
	for _, s := range []string{strings.Repeat("QUJDRA==", 1<<14), strings.Repeat(`abcdefg\"`, 1<<12)} {
		b := []byte(`"` + s + `"`)
		if e, ok := skipString(b, 0); !ok || e != len(b) {
			t.Fatalf("skipString on %d bytes = %d %v", len(b), e, ok)
		}
		if !checkSkipString(t, b[:200]) {
			return
		}
	}
}

func FuzzSkipString(f *testing.F) {
	for _, s := range []string{`""`, `"\"`, `"\\"`, `"a\"b\\\"c"`, `"` + strings.Repeat(`ab\"`, 20) + `"`, `"` + strings.Repeat("x", 40) + `\`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1024 {
			b = b[:1024]
		}
		checkSkipString(t, b)
	})
}

// BenchmarkSkipString: strings with escaped quotes at different densities,
// and a base64 payload with none; "ref" is the previous version.
func BenchmarkSkipString(b *testing.B) {
	for _, c := range []struct{ name, s string }{
		{"code", benchText(benchCode, 1<<20, 1)},
		{"prose", benchText(benchProse, 1<<20, 1)},
		{"escaped_json", strings.Repeat(`{\"cmd\":\"go test ./...\",\"n\":1},`, 1<<15)},
		{"base64", strings.Repeat("QUJDRA==", 1<<17)},
		{"short", "role"},
	} {
		buf := []byte(`"` + c.s + `"`)
		for _, f := range []struct {
			name string
			fn   func([]byte, int) (int, bool)
		}{{"new", skipString}, {"ref", refSkipString}} {
			b.Run(c.name+"/"+f.name, func(b *testing.B) {
				b.SetBytes(int64(len(buf)))
				for i := 0; i < b.N; i++ {
					if e, ok := f.fn(buf, 0); !ok || e != len(buf) {
						b.Fatal(e, ok)
					}
				}
			})
		}
	}
}
