package main

// scanTopMarks with the attachment group (topmarks.go): .docx" found at its
// closing quote by the walk, the three words without a quote by attachWords
// afterwards. The answer must be scanMarks(b, want) for every want, and
// scanRequest must fill reqInfo as prevScanRequest does (topmarks_ref_test.go)
// with the attachment group asked for. topmarks_test.go checks the other
// groups the same way; this adds every want that holds mkAttach.

import (
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// wantsAttach: every want with the attachment group.
var wantsAttach = func() []markSet {
	var ws []markSet
	for w := markSet(0); w <= mkAll; w++ {
		if w&mkAttach != 0 {
			ws = append(ws, w)
		}
	}
	return ws
}()

// wantsAttachReq: ri.want for scanRequest: the sets the proxy asks for with
// attachment conversion on (chat: parts and attachments with the file
// blocks; messages: attachments with the file blocks), those it asked for
// before mkFile, and a few more.
var wantsAttachReq = []markSet{mkParts | mkAttach | mkFile, mkAttach | mkFile, mkAttach, mkParts | mkAttach, mkAttach | mkToolResult,
	mkAttach | mkImageURL | mkInputImage | mkTypeImage, mkAll &^ mkFile, mkAll}

// The filter with .docx", the needle that ends at its quote: where marksAt
// finds a wanted group, markNext or markEnd lets the quote through, for
// every want. (Of the quotes of a string, the walk asks markEnd only at the
// two ends; those in between have a backslash before them, where markEnd is
// false anyway.) The two read b[q-1],
// b[q+1] and b[q+2]; marksAt the five bytes before the quote and what
// follows it. So: every byte before the quote after ".doc" (and other
// prefixes), with what may follow it; and every pair of bytes after the
// quote, followed by the rest of each needle, after ".docx" (both ends at
// once) and at the start of the buffer.
func TestMarkNextExactDocx(t *testing.T) {
	t.Parallel()
	var leads [mkAll + 1]uint8
	for w := markSet(0); w <= mkAll; w++ {
		leads[w] = leadOf(w)
		// the attachment group adds the one bit and changes nothing else
		if leads[w]&^leadDocx != leadOf(w&^mkAttach) || (leads[w]&leadDocx != 0) != (w&mkAttach != 0) {
			t.Fatalf("leadOf(%06b) = %05b, leadOf without the attachment group %05b", w, leads[w], leadOf(w&^mkAttach))
		}
	}
	check := func(buf []byte, q int) {
		found := marksAt(buf, q)
		for w := markSet(0); w <= mkAll; w++ {
			if found&w != 0 && !markNext(buf, q, leads[w]) && !markEnd(buf, q, leads[w]) {
				t.Fatalf("markNext and markEnd skip the quote at %d of %q, where marksAt finds %06b of %06b", q, buf, found&w, w)
			}
		}
	}
	tails := []string{"", "z", "zz", "}", `,"b"`}
	for _, nd := range allNeedles {
		if len(nd) > 3 && nd[0] == '"' {
			tails = append(tails, nd[1:], nd[3:])
		}
	}
	buf := make([]byte, 0, 64)
	for _, pre := range []string{".doc", "a.doc", "\".doc", ".DOC", "", "do", "x"} {
		for c := 0; c < 256; c++ {
			for _, tail := range tails {
				buf = append(append(append(buf[:0], pre...), byte(c), '"'), tail...)
				check(buf, len(pre)+1)
			}
		}
	}
	pres := []string{".docx", ""}
	if testing.Short() || raceEnabled {
		pres = pres[:1]
	}
	var rs raceSample
	for _, pre := range pres {
		for c := 0; c < 1<<16; c++ {
			if !rs.keep() {
				continue
			}
			for _, tail := range tails[1:] {
				buf = append(append(append(buf[:0], pre...), '"', byte(c>>8), byte(c)), tail...)
				check(buf, len(pre))
			}
		}
	}
}

// attachPieces: the pieces of topPieces, and the attachment words where
// attachWords hands over to bytes.Contains (more than one 'p' in sixteen
// bytes) or where .docx" is cut or escaped.
func attachPieces() []string {
	return append(topPieces(),
		strings.Repeat("p", 70)+"wordprocessingml", strings.Repeat("ppr", 30)+"application/zip", strings.Repeat("ap", 60),
		strings.Repeat("p", 80)+`a.docx\"`, `.docx\"`, `.docx\\"`, `x\"`, `.docx`, `docx"`, `.DOCX"`, `.doc"x"`,
		`a.docx","b.docx"`, `"q3.docx"`, `"data:application/octet-stream;base64,UEsDBA=="`, `"application/zi"`, `"wordprocessing"`,
		// file blocks with and without the words: mkFile, then the pass for the words
		`{"type":"file","file":{"file_data":"data:application/zip;base64,UEsDBA=="}}`, `{"file_data":"x"}`, `"file_data"application/zip`,
		`{"type":"document","source":{"type":"base64","data":"UEsDBA=="}},"application/octet-stream"`, `{"type" :`+"\n"+`"document"}`,
		`{"type":"document","x":"wordprocessingml"}`, `"type":"documen"`, `"type":"documentx"`, `"type": "d\"ocument"`)
}

func TestTopMarksAttachPlacement(t *testing.T) {
	t.Parallel()
	n := 0
	var rs raceSample
	for _, tpl := range topTemplates {
		for _, p := range attachPieces() {
			if !rs.keep() {
				continue
			}
			b := []byte(strings.ReplaceAll(tpl, "%s", p))
			if !checkTopMarks(t, b, wantsAttach, wantsAttachReq, []string{""}, true) {
				return
			}
			n++
			for cut := len(b) - 1; cut >= 0 && cut >= len(b)-6; cut-- {
				if !checkTopMarks(t, b[:cut], wantsAttach, wantsAttachReq[:2], []string{""}, false) {
					return
				}
				n++
			}
		}
	}
	t.Logf("%d bodies", n)
}

func TestTopMarksAttachRandom(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261210))
	n := rounds(30000)
	ok, attach := 0, 0
	for i := 0; i < n; i++ {
		var b []byte
		switch i % 5 {
		case 0, 1:
			b = randTopBody(r)
		case 2:
			b = randScanBody(r)
		default:
			soup := string(randomMarkBody(r, 1+r.Intn(12)))
			b = []byte([]string{
				`{"model":"m","messages":[{"role":"user","content":"` + soup + `"}]}`,
				`{"model":"m","messages":[{"role":"user","content":"` + strings.ReplaceAll(strings.ReplaceAll(soup, `\`, `\\`), `"`, `\"`) + `"}]}`,
				`{"a":` + soup + `}`, `{"input":[` + soup + `]}`, `{"model":"m"}` + soup, soup,
			}[r.Intn(6)])
		}
		reqs := []markSet{wantsAttach[r.Intn(len(wantsAttach))], wantsAttachReq[r.Intn(len(wantsAttachReq))]}
		if !checkTopMarks(t, b, wantsAttach, reqs, []string{[]string{"", "sess-1"}[i%2]}, i%4 == 0) {
			return
		}
		var m [kCount]member
		var ends [kCount]arrEnds
		if g, k := scanTopMarks(b, m[:], ends[:], topWalk, mkAttach, topKeys[:]...); k {
			ok++
			if g != 0 {
				attach++
			}
		}
	}
	// the generators must keep producing bodies the scan accepts, with attachment words in them
	if ok < n/4 || attach < n/50 {
		t.Fatalf("of %d bodies %d scan and %d of those have an attachment word: the generators have drifted", n, ok, attach)
	}
	t.Logf("%d bodies, %d scan, %d with an attachment word", n, ok, attach)
}

// TestTopMarksAttachRealBodies: bodies shaped like real traffic with each
// needle dropped in, cut one byte short, and the attachment words alone.
func TestTopMarksAttachRealBodies(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(29))
	bodies := realBodies(24 << 10)
	for bi, c := range bodies {
		if !checkTopMarks(t, c.body, wantsAttach, wantsAttachReq, []string{"", "sess-1"}, true) {
			return
		}
		for i, nd := range slices.Concat(allNeedles, []string{`a.docx\"`, `"x.docx"`}) {
			if !raceSpread(i, bi, len(bodies)) {
				continue
			}
			for _, at := range []int{1, len(c.body) - 2, len(c.body) - 1, len(c.body), r.Intn(len(c.body)), r.Intn(len(c.body))} {
				b := append(append(append([]byte(nil), c.body[:at]...), nd...), c.body[at:]...)
				if !checkTopMarks(t, b, wantsAttach, wantsAttachReq[:2], []string{""}, false) ||
					!checkTopMarks(t, b[:at+len(nd)-1], wantsAttach, wantsAttachReq[:1], []string{""}, false) {
					return
				}
			}
		}
	}
	if testing.Short() || raceEnabled {
		return
	}
	// the very bodies of BenchmarkScanRequestReal, with the wants of the proxy
	for _, c := range realBodies(5 << 20) {
		img := imageMark(c.ep)
		if !checkTopMarks(t, c.body, []markSet{mkAttach | img, mkParts | mkAttach | img, mkAttach | mkFile | img, mkParts | mkAttach | mkFile | img}, nil, nil, false) {
			return
		}
	}
}

func FuzzScanTopMarksAttach(f *testing.F) {
	ps := attachPieces()
	for i, tpl := range topTemplates {
		f.Add([]byte(strings.ReplaceAll(tpl, "%s", ps[(i*11)%len(ps)])), byte(mkAttach|markSet(i)), i%2 == 0)
	}
	r := rand.New(rand.NewSource(31))
	for i := 0; i < 40; i++ {
		f.Add(randTopBody(r), byte(mkAttach)|byte(r.Intn(int(mkAll)+1)), i%3 == 0)
	}
	for _, c := range realBodies(2 << 10) {
		f.Add(c.body, byte(mkParts|mkAttach|mkFile), false)
	}
	f.Fuzz(func(t *testing.T, b []byte, want byte, pre bool) {
		checkTopMarks(t, b, wantsAttach, []markSet{(markSet(want) & mkAll) | mkAttach}, []string{"", "sess-1"}, pre)
	})
}
