package main

// A large request of the kind a long agent session sends (thousands of
// parts, parallel calls answered out of order, a hundred tools with
// OpenAPI-style schemas) must translate exactly as before the limits of
// DESIGN.md 13.18 and the changes that came with them (parts read past the
// first 64 of a content, the indexed pending calls, the name suffixes, the
// linear propertyOrdering and prefixItems rules). The hash below is of the
// records of the translator before those changes.

import (
	"crypto/sha256"
	"encoding/hex"
	"math/rand"
	"strconv"
	"strings"
	"testing"
)

// gemLargeBodies builds the requests, deterministically.
func gemLargeBodies() []gemCase {
	r := rand.New(rand.NewSource(7))
	var sb strings.Builder
	w := sb.WriteString
	q := strconv.Quote

	// tools: names that collide once sanitised or cut to 64 characters
	var names []string
	long := strings.Repeat("very_long_tool_name_", 4)
	for i := 0; i < 120; i++ {
		var n string
		switch i % 4 {
		case 0:
			n = "tool_" + strconv.Itoa(i)
		case 1:
			n = "ns.tool-" + strconv.Itoa(i/8) // ns.tool-0 and ns/tool-0 meet as ns_tool-0
		case 2:
			n = "ns/tool-" + strconv.Itoa(i/8)
		default:
			n = long + strconv.Itoa(i)
		}
		names = append(names, n)
	}
	schema := func(i int) string {
		var s strings.Builder
		keys := []string{"path", "count", "tags", "pair", "mode", "opts", "when", "extra"}
		props := []string{
			`{"type":"STRING","description":"a path","enum":[` + func() string {
				var e []string
				for j := 0; j < 20+i%30; j++ {
					e = append(e, q("v"+strconv.Itoa(j)))
				}
				return strings.Join(e, ",")
			}() + `]}`,
			`{"type":"INTEGER","nullable":true,"default":3,"minimum":0}`,
			`{"type":"ARRAY","items":{"type":"STRING"},"minItems":"1"}`,
			`{"type":"ARRAY","prefixItems":[{"type":"STRING"},{"type":"INTEGER"},{"type":"STRING"},{"type":"STRING"}]}`,
			`{"anyOf":[{"type":"STRING"},{"type":"NULL"}],"description":"mode"}`,
			`{"type":"OBJECT","properties":{"x":{"type":"NUMBER"},"y":{"type":"BOOLEAN"}},"required":["x","zz"],"propertyOrdering":["y","x"]}`,
			`{"type":"STRING","format":"date-time","examples":["2026-01-01T00:00:00Z"]}`,
			`{"items":{"type":"STRING"},"anyOf":[{"type":"ARRAY"},{"type":"NULL"}]}`,
		}
		s.WriteString(`{"type":"OBJECT","properties":{`)
		for j, k := range keys {
			if j > 0 {
				s.WriteByte(',')
			}
			s.WriteString(q(k) + ":" + props[(j+i)%len(props)])
		}
		s.WriteString(`},"required":["path","nope"],"propertyOrdering":[`)
		for j := len(keys) - 1; j >= 0; j-- {
			s.WriteString(q(keys[j]))
			if j > 0 {
				s.WriteByte(',')
			}
		}
		s.WriteString(`]}`)
		return s.String()
	}
	tools := func() string {
		var t strings.Builder
		t.WriteString(`"tools":[{"functionDeclarations":[`)
		for i, n := range names {
			if i > 0 {
				t.WriteByte(',')
			}
			key := "parameters"
			if i%5 == 4 {
				key = "parametersJsonSchema"
			}
			t.WriteString(`{"name":` + q(n) + `,"description":"tool ` + strconv.Itoa(i) + `","` + key + `":` + schema(i) + `}`)
		}
		t.WriteString(`]},{"googleSearch":{}}]`)
		return t.String()
	}()

	png := `iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==`
	type call struct {
		name, id string
	}
	var contents []string
	for round := 0; round < 1500; round++ {
		if round%10 == 0 {
			contents = append(contents, `{"role":"user","parts":[{"text":"step `+strconv.Itoa(round)+`"}`+
				map[bool]string{true: `,{"inlineData":{"mimeType":"image/png","data":"` + png + `"}}`, false: ``}[round%30 == 0]+`]}`)
		}
		k := 1 + r.Intn(4)
		if round == 700 {
			k = 300 // one turn of parallel calls past the 64 parts kept and the 16 calls scanned
		}
		var calls []call
		var mp []string
		mp = append(mp, `{"text":"planning `+strconv.Itoa(round)+`","thought":true}`, `{"text":"I will call tools."}`)
		for j := 0; j < k; j++ {
			c := call{name: names[r.Intn(len(names))]}
			if r.Intn(3) > 0 {
				c.id = "c_" + strconv.Itoa(round) + "_" + strconv.Itoa(j)
			}
			calls = append(calls, c)
			p := `{"functionCall":{"name":` + q(c.name) + `,"args":{"n":` + strconv.Itoa(j) + `}`
			if c.id != "" {
				p += `,"id":` + q(c.id)
			}
			p += `}`
			if j == 0 {
				p += `,"thoughtSignature":"c2ln"`
			}
			mp = append(mp, p+`}`)
		}
		contents = append(contents, `{"role":"model","parts":[`+strings.Join(mp, ",")+`]}`)
		// the answers, shuffled (reversed for the big turn); some left out
		order := r.Perm(len(calls))
		if round == 700 {
			for j := range order {
				order[j] = len(calls) - 1 - j
			}
		}
		var up []string
		for _, j := range order {
			c := calls[j]
			if r.Intn(10) == 0 && round != 700 {
				continue
			}
			p := `{"functionResponse":{"name":` + q(c.name)
			if c.id != "" && r.Intn(4) > 0 {
				p += `,"id":` + q(c.id)
			}
			p += `,"response":{"output":"result ` + strconv.Itoa(round) + `/` + strconv.Itoa(j) + `"}`
			if r.Intn(20) == 0 {
				p += `,"parts":[{"inlineData":{"mimeType":"image/png","data":"` + png + `"}}]`
			}
			up = append(up, p+`}}`)
		}
		if len(up) > 0 {
			contents = append(contents, `{"role":"user","parts":[`+strings.Join(up, ",")+`]}`)
		}
		if round%50 == 49 {
			contents = append(contents, `{"role":"user","parts":[{"text":"see the image"},{"inline_data":{"mime_type":"image/png","data":"`+png+`"}},{"text":"`+strconv.Itoa(round)+`"}]}`)
		}
	}
	w(`{"systemInstruction":{"parts":[{"text":"You are a coding agent."},{"text":"Be brief."}]},`)
	w(tools)
	w(`,"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}},"generationConfig":{"temperature":0.2,"maxOutputTokens":8192,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":4096}},"contents":[`)
	w(strings.Join(contents, ","))
	w(`]}`)
	first := sb.String()

	// a structured-output request with a large response schema
	var rs strings.Builder
	rs.WriteString(`{"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{`)
	var keys []string
	for i := 0; i < 400; i++ {
		k := "field_" + strconv.Itoa(i)
		keys = append(keys, q(k))
		if i > 0 {
			rs.WriteByte(',')
		}
		rs.WriteString(q(k) + ":" + schema(i))
	}
	rs.WriteString(`},"propertyOrdering":[`)
	for i := len(keys) - 1; i >= 0; i-- {
		rs.WriteString(keys[i])
		if i > 0 {
			rs.WriteByte(',')
		}
	}
	rs.WriteString(`]}},"contents":[{"role":"user","parts":[{"text":"fill it"}]}]}`)
	return []gemCase{{name: "large session", body: []byte(first)}, {name: "large response schema", body: []byte(rs.String())}}
}

// gemLargeRecords translates the requests with each option set (the
// golden ones) and returns the records, as TestGeminiGolden writes them.
func gemLargeRecords(sets []gemOptSet) string {
	var recs []string
	for _, c := range gemLargeBodies() {
		c.mutant = true // records with a hash of the output
		for _, set := range sets {
			recs = append(recs, gemGoldenRun(c, set))
		}
	}
	return strings.Join(recs, "\n")
}

const gemLargeRecordsSHA = "a61ff7c326ea353c1d3568e2171e2799bee89082f3c0eea844b16325d7334693"

func shaHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestGeminiLargeRequestUnchanged(t *testing.T) {
	t.Parallel()
	recs := gemLargeRecords(gemGoldenOptSets())
	if got := shaHex(recs); got != gemLargeRecordsSHA {
		t.Fatalf("large requests translate differently: records hash %s, want %s\n%s", got, gemLargeRecordsSHA, recs)
	}
}
