package main

// Equivalence tests for the allocation-free paths of the Gemini translator
// (gemini_req.go, gemini_resp.go), and benchmarks for them.

import (
	"math/rand"
	"strconv"
	"strings"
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

// Item behind frContent's raw results: on raw JSON without control bytes,
// extractDataURLImages and then escaping gives what escaping and then
// extractDataURLImages gives (hasCtl).
func TestToolTextExtractCommutesWithQuoting(t *testing.T) {
	t.Parallel()
	png := gemGoldenPNG()
	pieces := []string{
		`{"a":"`, `"}`, `","b":`, `data:image/png;base64,` + png, `data:image\/png;base64,` + png[:300],
		`data:image/png;base64,` + png[:200] + `\"`, `data:image/png;base64,` + png + `\\`, `data:image/`,
		`;base64,`, `\"`, `\\`, `\\\/`, `\/`, `"`, `\`, `/`, `data:image`, `ata:image`, `x`, `é`, `\u001d`,
		`data:IMAGE/PNG;base64,` + png, `data:image/png;base64,iVBORw0KGgo=`, `data:image/svg+xml;base64,` + png[:400],
		`data:image/` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `;base64,` + png,
	}
	r := rand.New(rand.NewSource(7))
	found := 0
	check := func(raw []byte) {
		if hasCtl(raw) {
			return
		}
		q := appendQuoted(nil, raw)
		wantText, wantImgs := extractDataURLImages(q)
		found += len(wantImgs)
		gotRaw, gotImgs := extractDataURLImages(raw)
		got := appendQuoted(nil, gotRaw)
		if string(got) != string(wantText) || len(gotImgs) != len(wantImgs) {
			t.Fatalf("raw %q:\n got  %q (%d images)\n want %q (%d images)", raw, got, len(gotImgs), wantText, len(wantImgs))
		}
		for i := range gotImgs {
			if gotImgs[i].mime != wantImgs[i].mime || string(gotImgs[i].data) != string(wantImgs[i].data) {
				t.Fatalf("raw %q: image %d differs", raw, i)
			}
		}
	}
	// why control bytes are excluded: 0x1d escapes to \u001d, whose last
	// digit starts a "data:image" that the raw bytes do not hold
	ctl := []byte("{\"a\":\"\x1data:image/png;base64," + png + "\"}")
	if _, imgs := extractDataURLImages(appendQuoted(nil, ctl)); len(imgs) != 1 {
		t.Fatal("escaped control byte: expected the escaped text to yield an image")
	}
	if _, imgs := extractDataURLImages(ctl); len(imgs) != 0 || !hasCtl(ctl) {
		t.Fatal("escaped control byte: the raw bytes must not yield one, and hasCtl must see it")
	}
	for i := 0; i < rounds(20000); i++ {
		var b []byte
		for n := r.Intn(8); n >= 0; n-- {
			b = append(b, pieces[r.Intn(len(pieces))]...)
		}
		check(b)
	}
	if found < rounds(1000) {
		t.Fatalf("only %d images found: the generator does not exercise extraction", found)
	}
}

// BenchmarkGeminiStreamSplit: BenchmarkGeminiStreamText with every event
// arriving in two reads, the first ending mid-line.
func BenchmarkGeminiStreamSplit(b *testing.B) {
	ev := []byte("data: {\"id\":\"c\",\"model\":\"gemini-x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + strings.Repeat("x", 120) + "\"}}]}\n\n")
	a, c := ev[:70], ev[70:]
	f := newGemStream(&gemReq{}, false, "m", "r")
	f.feed(ev)
	b.SetBytes(int64(len(ev)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		f.feed(a)
		f.feed(c)
	}
}

// BenchmarkGeminiTranslateToolJSON:a tool history whose results are JSON
// objects with several members (escaped into the tool message) and whose
// calls carry arguments, about 1 MB.
func BenchmarkGeminiTranslateToolJSON(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"tools":[{"functionDeclarations":[{"name":"run"}]}],"contents":[{"role":"user","parts":[{"text":"go"}]}`)
	res := strings.Repeat(`output line with \"quotes\" and a path C:\\dir\n`, 30)
	for i := 0; sb.Len() < 1<<20; i++ {
		sb.WriteString(`,{"role":"model","parts":[{"functionCall":{"name":"run","args":{"cmd":"go test ./... -run \"X` + strconv.Itoa(i) + `\""}}}]}` +
			`,{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"stdout":"` + res + `","exit_code":1}}}]}`)
	}
	sb.WriteString(`]}`)
	body := []byte(sb.String())
	dst := make([]byte, 0, 2*len(body))
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, err := translateGemini(body, dst[:0], gemOpts{upModel: "gemini-x", clientModel: "g"}); err != nil {
			b.Fatal(err.msg)
		}
	}
}
