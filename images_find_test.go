package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// findImagesRef is findImages as it was before imgWalk (the reference):
// field scans for the image block, then eachMember to descend, per level.
func findImagesRef(b []byte) []imgRef {
	var m [2]member
	if !scanTop(b, m[:], "messages", "input") {
		return nil
	}
	var out []imgRef
	for _, mm := range m {
		if isArray(b, mm.value) {
			walkImagesRef(b, mm.value, 0, &out)
		}
	}
	return out
}

func walkImagesRef(b []byte, sp span, depth int, out *[]imgRef) {
	if depth > 64 {
		return
	}
	switch {
	case isArray(b, sp):
		forEachElem(b, sp, func(el span) bool {
			walkImagesRef(b, el, depth+1, out)
			return true
		})
	case isObject(b, sp):
		if r, ok := imageBlockRef(b, sp); ok {
			*out = append(*out, r)
			return
		}
		eachMember(b, sp, func(_ []byte, v span) bool {
			if v.ok() && (b[v.start] == '{' || b[v.start] == '[') {
				walkImagesRef(b, v, depth+1, out)
			}
			return true
		})
	}
}

func imageBlockRef(b []byte, obj span) (imgRef, bool) {
	t := field(b, obj, "type")
	if !isString(b, t) {
		return imgRef{}, false
	}
	switch typ := strValue(b, t); typ {
	case "image_url", "input_image":
		u := field(b, obj, "image_url")
		if isObject(b, u) {
			u = field(b, u, "url")
		}
		if !isString(b, u) {
			return imgRef{}, false
		}
		head := interior(b, u)
		head = bytes.ReplaceAll(head[:min(len(head), 128)], []byte(`\/`), []byte("/"))
		mt, _, ok := parseDataURL(string(head))
		if !ok || !strings.HasPrefix(mt, "image/") {
			return imgRef{}, false
		}
		return imgRef{part: obj, ptype: typ, data: u, url: true, mime: mt}, true
	case "image":
		src := field(b, obj, "source")
		if strValue(b, field(b, src, "type")) != "base64" {
			return imgRef{}, false
		}
		d, mt := field(b, src, "data"), field(b, src, "media_type")
		if !isString(b, d) || !isString(b, mt) {
			return imgRef{}, false
		}
		return imgRef{part: obj, ptype: typ, data: d, mtype: mt, mime: lower(strValue(b, mt))}, true
	}
	return imgRef{}, false
}

// --- generated bodies ---

type imgGen struct{ r *rand.Rand }

func (g imgGen) pick(s ...string) string { return s[g.r.Intn(len(s))] }

func (g imgGen) ws() string {
	if g.r.Intn(4) == 0 {
		return g.pick(" ", "\n", "\t", "\r\n  ")
	}
	return ""
}

func (g imgGen) b64() string {
	n := g.r.Intn(40)
	if g.r.Intn(10) == 0 {
		n = 3000 + g.r.Intn(3000)
	}
	const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var sb strings.Builder
	for i := 0; i < n; i++ {
		if g.r.Intn(60) == 0 {
			sb.WriteString(g.pick(`\/`, `\"`, `\\`, `/`, `"`))
			continue
		}
		sb.WriteByte(a[g.r.Intn(len(a))])
	}
	return sb.String()
}

func (g imgGen) str(s string) string { return `"` + s + `"` }

// key returns k, sometimes written with an escape (the raw bytes differ).
func (g imgGen) key(k string) string {
	if g.r.Intn(25) == 0 && len(k) > 1 {
		return g.str(k[:1] + `\u00` + fmt.Sprintf("%02x", k[1]) + k[2:])
	}
	return g.str(k)
}

func (g imgGen) typ(t string) string {
	switch g.r.Intn(20) {
	case 0:
		return g.str(strings.Replace(t, "_", `_`, 1))
	case 1:
		return g.str(strings.ToUpper(t))
	case 2:
		return g.pick("1", "null", "true", `{"x":1}`, `["image"]`)
	}
	return g.str(t)
}

func (g imgGen) obj(members ...string) string {
	g.r.Shuffle(len(members), func(i, j int) { members[i], members[j] = members[j], members[i] })
	var parts []string
	for _, m := range members {
		if m != "" {
			parts = append(parts, g.ws()+m+g.ws())
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (g imgGen) mem(k, v string) string { return g.key(k) + g.ws() + ":" + g.ws() + v }

func (g imgGen) dataURL() string {
	mt := g.pick("image/png", "image/jpeg", `image\/png`, "IMAGE/GIF", "text/plain", "application/pdf", "image/webp")
	pre := g.pick("data:", "data:", "data:", "http://x/", "")
	enc := g.pick(";base64,", ";base64,", ",", ";base64")
	return g.str(pre + mt + enc + g.b64())
}

// block is one content block of any protocol, image or not.
func (g imgGen) block(depth int) string {
	extra := func() string {
		if g.r.Intn(5) == 0 {
			return g.mem(g.pick("cache_control", "detail", "type", "source", "url", "image_url", "x"), g.value(depth+1))
		}
		return ""
	}
	switch g.r.Intn(9) {
	case 0: // chat image_url
		u := g.dataURL()
		if g.r.Intn(3) > 0 {
			u = g.obj(g.mem("url", u), extra())
		}
		return g.obj(g.mem("type", g.typ("image_url")), g.mem("image_url", u), extra())
	case 1: // responses input_image
		return g.obj(g.mem("type", g.typ("input_image")), g.mem("image_url", g.dataURL()), g.mem("detail", g.str("auto")), extra())
	case 2, 3: // messages image
		src := g.obj(g.mem("type", g.typ("base64")), g.mem("media_type", g.str(g.pick("image/png", "IMAGE/JPEG", `image\/png`))), g.mem("data", g.str(g.b64())), extra())
		if g.r.Intn(8) == 0 {
			src = g.pick(`"base64"`, "null", "[]")
		}
		return g.obj(g.mem("type", g.typ("image")), g.mem("source", src), extra())
	case 4: // tool results holding blocks
		return g.obj(g.mem("type", g.typ(g.pick("tool_result", "function_call_output"))), g.mem("content", g.blocks(depth+1)), extra())
	case 5:
		return g.obj(g.mem("type", g.typ("text")), g.mem("text", g.str(g.pick("hi", `say \"image_url\"`, "{[", `\\`))), extra())
	case 6: // duplicate keys: the last one counts
		return g.obj(g.mem("type", g.typ("text")), g.mem("type", g.typ("image")), g.mem("source", g.str("x")),
			g.mem("source", g.obj(g.mem("type", g.str("base64")), g.mem("data", g.str(g.b64())), g.mem("media_type", g.str("image/png")))))
	case 7:
		return g.value(depth + 1)
	default:
		return g.str("plain text")
	}
}

func (g imgGen) blocks(depth int) string {
	if depth > 6 || g.r.Intn(4) == 0 {
		return g.str("text content")
	}
	n := g.r.Intn(4)
	var parts []string
	for i := 0; i < n; i++ {
		parts = append(parts, g.ws()+g.block(depth+1)+g.ws())
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func (g imgGen) value(depth int) string {
	if depth > 6 {
		return g.pick("1", "-2.5e3", "true", "null", `"s"`, "{}", "[]")
	}
	switch g.r.Intn(6) {
	case 0:
		return g.blocks(depth + 1)
	case 1:
		return g.obj(g.mem("a", g.value(depth+1)), g.mem("b", g.value(depth+1)))
	default:
		return g.pick("1", "-2.5e3", "true", "null", `"s"`, "{}", "[]", `{"type":"image"}`, `""`)
	}
}

func (g imgGen) body() string {
	var msgs []string
	for i := g.r.Intn(4); i >= 0; i-- {
		msgs = append(msgs, g.obj(g.mem("role", g.str(g.pick("user", "assistant", "tool"))), g.mem("content", g.blocks(0))))
	}
	if g.r.Intn(4) == 0 {
		msgs = append(msgs, g.block(0))
	}
	list := "[" + strings.Join(msgs, ",") + "]"
	top := []string{g.mem("model", g.str("m"))}
	switch g.r.Intn(4) {
	case 0:
		top = append(top, g.mem("messages", list))
	case 1:
		top = append(top, g.mem("input", list))
	case 2:
		top = append(top, g.mem("input", g.pick(`"just text"`, list)), g.mem("messages", list))
	default:
		top = append(top, g.mem("messages", g.pick(`"x"`, list)), g.mem("system", g.blocks(0)), g.mem("messages", list))
	}
	return g.obj(top...)
}

// nested wraps an image block d levels deep in arrays and objects.
func nestedImage(d int, objects bool) string {
	img := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}`
	for i := 0; i < d; i++ {
		if objects && i%2 == 1 {
			img = `{"k":` + img + `}`
		} else {
			img = `[` + img + `]`
		}
	}
	return `{"messages":` + img + `}`
}

// mutate damages a body the way a broken client or a cut transfer would.
func mutate(r *rand.Rand, s string) string {
	if len(s) == 0 {
		return s
	}
	junk := []string{`"`, `\`, `{`, `}`, `[`, `]`, `,`, `:`, ` `, `x`, `1`, `x"y`, `a{`, `""`, `{}`, `[]`, `"type":"image",`, `,"type":"image_url"`, `null`, "\x00"}
	p := r.Intn(len(s))
	switch r.Intn(6) {
	case 0:
		return s[:p] + s[p+1:]
	case 1:
		return s[:p] + junk[r.Intn(len(junk))] + s[p:]
	case 2:
		return s[:p]
	case 3: // swap a structural byte for another one
		for i := 0; i < 50; i++ {
			q := r.Intn(len(s))
			if strings.IndexByte(`{}[],:"`, s[q]) >= 0 {
				return s[:q] + string(`{}[],:" x`[r.Intn(9)]) + s[q+1:]
			}
		}
		return s
	case 4:
		q := r.Intn(len(s))
		if q > p {
			p, q = q, p
		}
		return s[:p] + s[q:p] + s[p:]
	default:
		return s[:p] + s[p+1:] + junk[r.Intn(len(junk))]
	}
}

func TestFindImagesMatchesReference(t *testing.T) {
	t.Parallel()
	g := imgGen{rand.New(rand.NewSource(42))}
	var bodies []string
	generated := rounds(4000) // bodies[:generated] come from imgGen, the rest are built by hand
	for i := 0; i < generated; i++ {
		bodies = append(bodies, g.body())
	}
	for d := 55; d <= 70; d++ {
		bodies = append(bodies, nestedImage(d, false), nestedImage(d, true))
	}
	for _, d := range []int{250, 254, 255, 256, 257, 300} {
		bodies = append(bodies, nestedImage(d, false), nestedImage(d, true))
	}
	n, found, mutated := 0, 0, 0
	check := func(s string) bool {
		t.Helper()
		got, want := findImages([]byte(s)), findImagesRef([]byte(s))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("body %.300q\nfindImages %+v\nreference  %+v", s, got, want)
		}
		n++
		return len(want) > 0
	}
	// found and mutated count the generated bodies only: the floors below are
	// about imgGen, and the hand-built ones always carry an image
	for i, s := range bodies {
		if check(s) && i < generated {
			found++
		}
		for k := 0; k < 12; k++ {
			m := s
			for j := g.r.Intn(3); j >= 0; j-- {
				m = mutate(g.r, m)
			}
			if check(m) && i < generated {
				found++
				mutated++
			}
		}
	}
	fast := 0
	for _, s := range bodies {
		if imgWalkOK([]byte(s)) {
			fast++
		}
	}
	t.Logf("%d bodies; of the generated ones and their mutations, %d with images (%d of them mutated); one-pass walk on %d of %d undamaged", n, found, mutated, fast, len(bodies))
	if found < rounds(1000) || mutated < rounds(1000) {
		t.Fatal("too few bodies with images: the generator is off")
	}
	if fast < len(bodies)/2 {
		t.Fatal("the one-pass walk gave up on most bodies")
	}
}

// imgWalkOK reports whether findImages took the one-pass walk for every array.
func imgWalkOK(b []byte) bool {
	var m [2]member
	if !scanTop(b, m[:], "messages", "input") {
		return false
	}
	for _, mm := range m {
		if isArray(b, mm.value) {
			w := imgWalk{b: b}
			if end, _, ok := w.value(mm.value.start, 0); !ok || end != mm.value.end {
				return false
			}
		}
	}
	return true
}

func FuzzFindImages(f *testing.F) {
	g := imgGen{rand.New(rand.NewSource(7))}
	for i := 0; i < 20; i++ {
		f.Add(g.body())
	}
	f.Add(nestedImage(64, true))
	f.Add(nestedImage(65, false))
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := findImages([]byte(s)), findImagesRef([]byte(s)); !reflect.DeepEqual(got, want) {
			t.Fatalf("findImages %+v\nreference  %+v", got, want)
		}
	})
}
