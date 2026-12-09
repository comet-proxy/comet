package main

// Guards for the request hot path (DESIGN.md 6.8). A request body is read
// once and scanned by spans; these tests make a new whole-body pass or decode
// show up in review instead of slipping in.
//
//   TestBodyScanAnnotations  source check: every whole-buffer primitive in
//                            request-side code is annotated, and the hot ones
//                            are counted against a budget
//   TestBodyAllocBudget      run-time check through the real handler: bytes
//                            allocated per request stay a small fraction of
//                            the body, which a decode or a copy cannot do

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// scanPrimitives are the calls that read or copy their whole operand.
var scanPrimitives = map[string]bool{
	"bytes.Contains": true, "bytes.Index": true, "bytes.LastIndex": true, "bytes.Count": true,
	"bytes.Split": true, "bytes.ReplaceAll": true, "bytes.Replace": true,
	"json.Unmarshal": true, "json.Valid": true, "json.NewDecoder": true,
	"json.Marshal": true, "json.Compact": true, "json.Indent": true,
	// comet's own whole-operand searches (markers.go)
	"scanMarks": true, "marksInEdits": true, "attachWords": true, "nextByte": true,
}

// scanInternals are the functions of markers.go that make up scanMarks: the
// calls between them are the pass itself, not further passes.
var scanInternals = map[string]bool{"scanMarks": true, "attachWords": true, "nextByte": true}

// substringSearch: the primitives that look for a needle.
var substringSearch = map[string]bool{"bytes.Contains": true, "bytes.Index": true, "bytes.LastIndex": true, "bytes.Count": true}

// scanExempt lists the files that never hold a client's request body.
// Everything else, new files included, is checked.
var scanExempt = map[string]string{
	"account.go":      "GitHub and Copilot credential responses",
	"models.go":       "the model catalog",
	"sharedcache.go":  "cache files of credentials and catalogs",
	"update.go":       "release lookups",
	"clientver.go":    "npm dist-tags and the identity file of the Copilot CLI",
	"imgtool_unix.go": "stderr of child processes",
	"stream.go":       "response side: SSE lines and the tail window",
	"chatfix.go":      "response side: SSE lines and complete chat answers",
	"gemini_resp.go":  "response side: upstream chat events",
	"earlycommit.go":  "response side: upstream error bodies",
	"search.go":       "web search (off by default): its own small requests and results",
}

// hotScanBudget is the number of scan primitives allowed under a
// "// bodyscan: hot" annotation, per function. Each one is a pass over the
// body (or the stated part of it) that every request of some kind pays for,
// so adding one means changing this table and saying why in DESIGN.md 6.8.
// A marker to look for does not need a new pass: add it to scanMarks.
var hotScanBudget = map[string]int{
	"body.go:initiator":                  1, // messages: content of the last message
	"images.go:server.fitImages":         1, // the translated body of a Gemini request
	"gemini_req.go:extractDataURLImages": 2, // per tool result text
	"imagesapi.go:mpDelim":               1, // images/edits: the multipart delimiters
}

// hotScanLoops lists the hot scans that may sit inside a loop. Anywhere else
// a scan in a loop is one pass per iteration (the old gates looped over their
// markers), and the test fails.
var hotScanLoops = map[string]string{
	"gemini_req.go:extractDataURLImages": "resumes where the previous hit ended: one pass in total",
	"imagesapi.go:mpDelim":               "resumes after the previous hit: one pass in total",
}

const scanHelp = `
  Request bodies are scanned by spans, in one pass (DESIGN.md 5.3, 6.8).
  If this call cannot be avoided, say what it costs in a comment on the line
  above it, or in the doc comment of its function:
      // bodyscan: bounded: <why the operand is small, or not a request body>
      // bodyscan: gated: <the cheap check or failure that must come first>
      // bodyscan: hot: <why every request has to pay for this pass>
  To look for one more marker in a request body, add it to scanMarks
  (markers.go) and ask for it in reqInfo.want: that costs no extra pass.`

type scanNote struct {
	class, where string
	used         bool
}

func parseScanNote(text string) (class, reason string, ok bool) {
	text = strings.TrimSpace(strings.TrimPrefix(text, "//"))
	rest, found := strings.CutPrefix(text, "bodyscan:")
	if !found {
		return "", "", false
	}
	class, reason, _ = strings.Cut(strings.TrimSpace(rest), ":")
	return strings.TrimSpace(class), strings.TrimSpace(reason), true
}

// quoteLed: is the needle e known to start with a double quote? It sees a
// literal, as in []byte(`"image_url"`); a package-level variable or constant
// declared with such a literal (or a list of them); and a variable that
// ranges over such a list or is assigned from one of these. A needle built at
// run time is not seen.
func quoteLed(e ast.Expr, vars map[string]bool) bool {
	switch x := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(x.Value)
		return x.Kind == token.STRING && err == nil && strings.HasPrefix(s, `"`)
	case *ast.CallExpr: // []byte("...")
		return len(x.Args) == 1 && quoteLed(x.Args[0], vars)
	case *ast.IndexExpr: // markers[i]
		return quoteLed(x.X, vars)
	case *ast.Ident:
		if x.Obj == nil {
			return vars[x.Name] // declared in another file
		}
		switch d := x.Obj.Decl.(type) {
		case *ast.ValueSpec:
			return hasQuoteLedLit(d)
		case *ast.AssignStmt: // m := marker; for _, m := range markers
			for _, r := range d.Rhs {
				if u, ok := r.(*ast.UnaryExpr); ok && u.Op == token.RANGE {
					r = u.X
				}
				if r != e && quoteLed(r, vars) {
					return true
				}
			}
		case *ast.RangeStmt:
			return quoteLed(d.X, vars)
		}
	}
	return false
}

// hasQuoteLedLit: does the declaration hold a string literal that starts
// with a double quote?
func hasQuoteLedLit(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(s, `"`) {
				found = true
			}
		}
		return !found
	})
	return found
}

func TestBodyScanAnnotations(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	hot := map[string]int{}
	seen := map[string]bool{}
	// package-level names declared with a quote-led literal, across files
	quoteLedVars := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || (gd.Tok != token.VAR && gd.Tok != token.CONST) {
				continue
			}
			for _, sp := range gd.Specs {
				if vs := sp.(*ast.ValueSpec); hasQuoteLedLit(vs) {
					for _, id := range vs.Names {
						quoteLedVars[id.Name] = true
					}
				}
			}
		}
	}
	for _, name := range files {
		seen[name] = true
		if strings.HasSuffix(name, "_test.go") || scanExempt[name] != "" {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		// package names as imported in this file
		pkgs := map[string]string{}
		for _, im := range f.Imports {
			switch im.Path.Value {
			case `"bytes"`, `"encoding/json"`:
				short := strings.Trim(im.Path.Value[strings.LastIndex(im.Path.Value, "/")+1:], `"`)
				local := short
				if im.Name != nil {
					local = im.Name.Name
				}
				pkgs[local] = short
			}
		}
		// annotations: by line, and by function
		lineNotes := map[int]*scanNote{}
		funcNotes := map[*ast.FuncDecl]*scanNote{}
		inDoc := map[*ast.Comment]bool{}
		check := func(c *ast.Comment) *scanNote {
			class, reason, ok := parseScanNote(c.Text)
			if !ok {
				return nil
			}
			where := fset.Position(c.Pos()).String()
			if (class != "hot" && class != "gated" && class != "bounded") || reason == "" {
				t.Errorf("%s: malformed annotation %q: want \"// bodyscan: hot|gated|bounded: reason\"", where, c.Text)
				return nil
			}
			return &scanNote{class: class, where: where}
		}
		var funcs []*ast.FuncDecl
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			funcs = append(funcs, fd)
			if fd.Doc == nil {
				continue
			}
			for _, c := range fd.Doc.List {
				inDoc[c] = true
				if n := check(c); n != nil {
					funcNotes[fd] = n
				}
			}
		}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if inDoc[c] {
					continue
				}
				if n := check(c); n != nil {
					lineNotes[fset.Position(c.Pos()).Line] = n
				}
			}
		}
		var loops []ast.Node // loop bodies
		ast.Inspect(f, func(n ast.Node) bool {
			switch l := n.(type) {
			case *ast.ForStmt:
				loops = append(loops, l.Body)
			case *ast.RangeStmt:
				loops = append(loops, l.Body)
			}
			return true
		})
		inLoop := func(pos token.Pos) bool {
			for _, l := range loops {
				if l.Pos() <= pos && pos < l.End() {
					return true
				}
			}
			return false
		}
		enclosing := func(pos token.Pos) *ast.FuncDecl {
			for _, fd := range funcs {
				if fd.Pos() <= pos && pos < fd.End() {
					return fd
				}
			}
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var prim string
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				x, ok := fun.X.(*ast.Ident)
				if !ok || x.Obj != nil || pkgs[x.Name] == "" {
					return true
				}
				prim = pkgs[x.Name] + "." + fun.Sel.Name
			case *ast.Ident: // comet's own
				prim = fun.Name
			}
			if !scanPrimitives[prim] {
				return true
			}
			pos := fset.Position(call.Pos())
			fd := enclosing(call.Pos())
			if name == "markers.go" && fd != nil && scanInternals[fd.Name.Name] && scanInternals[prim] {
				return true // the marker pass itself
			}
			note := lineNotes[pos.Line]
			if note == nil {
				note = lineNotes[pos.Line-1]
			}
			if note == nil && fd != nil {
				note = funcNotes[fd]
			}
			if note == nil {
				t.Errorf("%s: %s without a \"// bodyscan:\" annotation.%s", pos, prim, scanHelp)
				return true
			}
			note.used = true
			if note.class == "hot" {
				key := name + ":" + scanFuncName(fd)
				hot[key]++
				if inLoop(call.Pos()) && hotScanLoops[key] == "" {
					t.Errorf("%s: %s marked \"bodyscan: hot\" inside a loop: that is one pass over the body per iteration.\n"+
						"  To look for several markers, add them to scanMarks (markers.go), which finds all of them in one pass.", pos, prim)
				}
				if substringSearch[prim] && len(call.Args) == 2 && quoteLed(call.Args[1], quoteLedVars) {
					t.Errorf("%s: %s for a needle that starts with '\"', marked \"bodyscan: hot\".\n"+
						"  On a JSON body that search runs at a twentieth of its usual speed (DESIGN.md 6.8).\n"+
						"  Add the needle to scanMarks (markers.go) instead.", pos, prim)
				}
			}
			return true
		})
		for _, n := range lineNotes {
			if !n.used {
				t.Errorf("%s: \"// bodyscan:\" annotation with no scan primitive on its line or the next: remove it", n.where)
			}
		}
		for _, n := range funcNotes {
			if !n.used {
				t.Errorf("%s: \"// bodyscan:\" annotation on a function without scan primitives: remove it", n.where)
			}
		}
	}
	for key := range hotScanLoops {
		if hotScanBudget[key] == 0 {
			t.Errorf("hotScanLoops lists %s, which has no hot budget", key)
		}
	}
	for name := range scanExempt {
		if !seen[name] {
			t.Errorf("scanExempt lists %s, which does not exist", name)
		}
	}
	keys := map[string]bool{}
	for k := range hot {
		keys[k] = true
	}
	for k := range hotScanBudget {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		if hot[k] != hotScanBudget[k] {
			t.Errorf("%s: %d scan primitives marked \"bodyscan: hot\", the budget is %d.\n"+
				"  Every one is a pass over the body that each request of some kind pays for.\n"+
				"  Prefer the walk scanRequest already does, the marker pass (scanMarks) or a cheap gate; if the pass has to stay,\n"+
				"  change hotScanBudget in hotpath_test.go and the table in DESIGN.md 6.8.", k, hot[k], hotScanBudget[k])
		}
	}
}

// --- run-time budget ---

// allocBudgets: bytes comet may allocate while serving one request, as a
// percentage of the request body. The bodies are about 600 KiB, so buffers
// come from the pool and what is left is per-request bookkeeping. Decoding
// the body with encoding/json, or copying it outside the pool, costs 100% or
// more and fails the test; so does a per-message allocation that grows with
// the history. The measured values are in DESIGN.md 6.8.
var allocBudgets = []struct {
	name, path string
	percent    int
	body       func() string
}{
	{"chat text", "/chat/completions", 20, func() string {
		return `{"model":"chat-m","stream":true,"messages":[` + budgetTurns(600<<10, false) + `]}`
	}},
	{"chat tools", "/chat/completions", 20, func() string {
		return `{"model":"gemini-x","stream":true,"tools":[{"type":"function","function":{"name":"run","parameters":{"type":"object"}}}],"messages":[` + budgetTurns(600<<10, true) + `]}`
	}},
	{"chat images", "/chat/completions", 20, func() string {
		return `{"model":"chat-m","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` +
			strings.Repeat("QUJD", 150<<10) + `"}}]}]}`
	}},
	{"messages", "/v1/messages", 20, func() string {
		var sb strings.Builder
		sb.WriteString(`{"model":"claude-sonnet-4.5","max_tokens":100,"system":"be brief","messages":[{"role":"user","content":"go"}`)
		res := strings.Repeat("output line\\n", 250)
		for i := 0; sb.Len() < 600<<10; i++ {
			id := "toolu_" + itoa(i)
			sb.WriteString(`,{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"run","input":{}}]}` +
				`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"` + res + `"}]}`)
		}
		sb.WriteString(`]}`)
		return sb.String()
	}},
	{"responses", "/responses", 20, func() string {
		var sb strings.Builder
		sb.WriteString(`{"model":"gpt-x","stream":true,"input":[{"role":"user","content":"go"}`)
		res := strings.Repeat("output line\\n", 250)
		for i := 0; sb.Len() < 600<<10; i++ {
			id := "call_" + itoa(i)
			sb.WriteString(`,{"type":"function_call","call_id":"` + id + `","name":"run","arguments":"{}"}` +
				`,{"type":"function_call_output","call_id":"` + id + `","output":"` + res + `"}`)
		}
		sb.WriteString(`]}`)
		return sb.String()
	}},
	{"gemini text", "/v1beta/models/gemini-x:generateContent", 40, func() string {
		var sb strings.Builder
		sb.WriteString(`{"contents":[{"role":"user","parts":[{"text":"go"}]}`)
		txt := strings.Repeat("some words here ", 200)
		for sb.Len() < 600<<10 {
			sb.WriteString(`,{"role":"model","parts":[{"text":"` + txt + `"}]},{"role":"user","parts":[{"text":"` + txt + `"}]}`)
		}
		sb.WriteString(`]}`)
		return sb.String()
	}},
	{"gemini tools", "/v1beta/models/gemini-x:generateContent", 75, func() string {
		var sb strings.Builder
		sb.WriteString(`{"tools":[{"functionDeclarations":[{"name":"run","parameters":{"type":"OBJECT","properties":{"cmd":{"type":"STRING"}}}}]}],"contents":[{"role":"user","parts":[{"text":"go"}]}`)
		res := strings.Repeat("output line\\n", 250)
		for i := 0; sb.Len() < 600<<10; i++ {
			sb.WriteString(`,{"role":"model","parts":[{"functionCall":{"name":"run","args":{"cmd":"ls"}}}]}` +
				`,{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"` + res + `"}}}]}`)
		}
		sb.WriteString(`]}`)
		return sb.String()
	}},
	{"gemini media", "/v1beta/models/gemini-x:generateContent", 20, func() string {
		return `{"contents":[{"role":"user","parts":[{"text":"look"},{"inlineData":{"mimeType":"image/png","data":"` +
			strings.Repeat("QUJD", 150<<10) + `"}}]}]}`
	}},
}

// budgetTurns builds a chat history of about n bytes, with or without a
// (valid) tool round per turn.
func budgetTurns(n int, tools bool) string {
	var sb strings.Builder
	sb.WriteString(`{"role":"system","content":"be brief"},{"role":"user","content":"go"}`)
	txt := strings.Repeat("output line\\n", 250)
	for i := 0; sb.Len() < n; i++ {
		if tools {
			id := "call_" + itoa(i)
			sb.WriteString(`,{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"run","arguments":"{}"}}]}` +
				`,{"role":"tool","tool_call_id":"` + id + `","content":"` + txt + `"}`)
		} else {
			sb.WriteString(`,{"role":"assistant","content":"` + txt + `"},{"role":"user","content":"` + txt + `"}`)
		}
	}
	return sb.String()
}

// measureRequestAllocs serves body through the real handler several times
// and returns the smallest number of bytes the process allocated for one
// request: the smallest, because a garbage collection in between empties the
// buffer pools and the next request then pays for refilling them.
func measureRequestAllocs(t testing.TB, h *harness, path, body string) uint64 {
	t.Helper()
	// no collection while measuring: one would empty the buffer pools, and
	// with a small GOGC that happens on every request
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	one := func() uint64 {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+h.tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		h.s.ServeHTTP(rec, req)
		runtime.ReadMemStats(&after)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	for i := 0; i < 3; i++ { // account, catalog, connection, pools
		one()
	}
	best := ^uint64(0)
	for i := 0; i < 9; i++ {
		best = min(best, one())
	}
	return best
}

func TestBodyAllocBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop buffers at random")
	}
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.discard = true // the fake upstream must not buffer the body in this process
	for _, c := range allocBudgets {
		body := c.body()
		got := measureRequestAllocs(t, h, c.path, body)
		pct := int(got * 100 / uint64(len(body)))
		t.Logf("%-13s body %7d B, allocated %7d B (%d%%, budget %d%%)", c.name, len(body), got, pct, c.percent)
		if pct > c.percent {
			t.Errorf("%s: serving a %d-byte request allocated %d bytes (%d%% of the body); the budget is %d%%.\n"+
				"  Something on the request path now decodes or copies the body, or allocates per message.\n"+
				"  Scan by spans (jsonscan.go), put rare work behind a cheap gate, and take large buffers\n"+
				"  from getBuf. See DESIGN.md 6.8 before raising the budget in hotpath_test.go.",
				c.name, len(body), got, pct, c.percent)
		}
	}
	if len(h.f.requests("")) == 0 {
		t.Fatal("no request reached the upstream")
	}
}

// The guard has to be able to fail: a whole-body decode on the request path
// must blow the budget.
func TestBodyAllocBudgetCatchesDecode(t *testing.T) {
	if raceEnabled {
		t.Skip("see TestBodyAllocBudget")
	}
	body := allocBudgets[0].body()
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.discard = true
	clean := measureRequestAllocs(t, h, "/chat/completions", body)
	// an unsupported part trips the gate of stripChatParts, which decodes
	dirty := strings.Replace(body, `{"role":"user","content":"go"}`, `{"role":"user","content":[{"type":"text","text":"go"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}`, 1)
	decoded := measureRequestAllocs(t, h, "/chat/completions", dirty)
	if decoded < uint64(len(body)) || decoded < 4*clean {
		t.Fatalf("a decoding request allocated %d bytes against %d for a clean one (body %d): the measurement no longer sees decodes", decoded, clean, len(body))
	}
}

// scanFuncName names a function for hotScanBudget: "name", or "Type.name"
// for a method, so that same-named methods of different types stay apart.
func scanFuncName(fd *ast.FuncDecl) string {
	if fd == nil {
		return "(package level)"
	}
	if fd.Recv != nil && len(fd.Recv.List) == 1 {
		rt := fd.Recv.List[0].Type
		if st, ok := rt.(*ast.StarExpr); ok {
			rt = st.X
		}
		if id, ok := rt.(*ast.Ident); ok {
			return id.Name + "." + fd.Name.Name
		}
	}
	return fd.Name.Name
}

func TestScanFuncName(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package p\nfunc scan() {}\nfunc (a *alpha) scan() {}\nfunc (b beta) scan() {}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range f.Decls {
		got = append(got, scanFuncName(d.(*ast.FuncDecl)))
	}
	if want := "scan alpha.scan beta.scan"; strings.Join(got, " ") != want || scanFuncName(nil) != "(package level)" {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A small GOGC collects during every request; the measurement must not
// depend on it.
func TestBodyAllocBudgetSmallGOGC(t *testing.T) {
	if raceEnabled {
		t.Skip("see TestBodyAllocBudget")
	}
	defer debug.SetGCPercent(debug.SetGCPercent(5))
	h := newHarness(t, []string{"gho_aaa"}, nil)
	h.f.discard = true
	c := allocBudgets[0]
	body := c.body()
	if got := measureRequestAllocs(t, h, c.path, body); int(got*100/uint64(len(body))) > c.percent {
		t.Fatalf("%s under GOGC=5: allocated %d bytes for a %d-byte body, budget %d%%", c.name, got, len(body), c.percent)
	}
}
