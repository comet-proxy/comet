package main

// Equivalence tests for the allocation-free paths of the Gemini translator
// (gemini_req.go, gemini_resp.go), and benchmarks for them.

import (
	"math/rand"
	"testing"
)

// appendID must give what quoteJSON gives, for any string.
func TestAppendIDMatchesQuoteJSON(t *testing.T) {
	cases := []string{"", "call_run_0", "call_1f2e", "a-b_C9", "9x", "a b", `q"x`, `b\s`, "<&>", " ", "\xff\xfe", "é", "\x00\n\t", "call_" + string(make([]byte, 70))}
	r := rand.New(rand.NewSource(1))
	const alphabet = "abcXYZ019_-<>&\"\\ \n\x00\x7f\xc3\xa9\xe2\x80\xa8\xff"
	for i := 0; i < 2000; i++ {
		b := make([]byte, r.Intn(12))
		for j := range b {
			b[j] = alphabet[r.Intn(len(alphabet))]
		}
		cases = append(cases, string(b))
	}
	for _, s := range cases {
		if got, want := string(appendID([]byte("x"), s)), "x"+string(quoteJSON(s)); got != want {
			t.Errorf("appendID(%q) = %s, quoteJSON gives %s", s, got, want)
		}
	}
	if n := testing.AllocsPerRun(100, func() { _ = appendID(make([]byte, 0, 64), "call_run_12") }); n > 1 {
		t.Errorf("appendID allocates %v times", n)
	}
}
