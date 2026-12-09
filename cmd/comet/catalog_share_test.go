package main

import (
	"runtime"
	"testing"
	"time"
	"weak"
)

func rowsOf(t *testing.T, body []byte) []modelRow {
	t.Helper()
	rows, err := parseModels(append([]byte(nil), body...)) // a fresh fetch each time
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// Accounts whose lists render to the same bytes share one copy of the body,
// the indexes and the Gemini list; a different list gets its own; a refresh
// with the same bytes keeps the copy in use.
func TestCatalogShared(t *testing.T) {
	a, b, c := &clientAcct{}, &clientAcct{}, &clientAcct{}
	a.cat.set(rowsOf(t, realisticModels(5, "")))
	b.cat.set(rowsOf(t, realisticModels(5, "")))
	c.cat.set(rowsOf(t, realisticModels(5, "-other")))

	da, db, dc := a.cat.data.Load(), b.cat.data.Load(), c.cat.data.Load()
	if da == nil || da != db {
		t.Fatal("same list not shared")
	}
	if a.cat.rendered.Load() != b.cat.rendered.Load() || a.cat.rendered.Load() != &da.body {
		t.Fatal("rendered body not shared")
	}
	if geminiModels(&a.cat) != geminiModels(&b.cat) {
		t.Fatal("Gemini list not shared")
	}
	if dc == da || geminiModels(&c.cat) == geminiModels(&a.cat) {
		t.Fatal("different lists share data")
	}
	if _, ok := dc.masks["model-00-other"]; !ok {
		t.Fatal("other list's index")
	}

	a.cat.set(rowsOf(t, realisticModels(5, ""))) // a refresh bringing the same list
	if a.cat.data.Load() != da {
		t.Fatal("refresh with the same bytes made a second copy")
	}

	// the request-path reads see the shared data
	if mask, known := b.cat.lookup("model-03"); !known || mask&bitChat == 0 || b.cat.promptLimit("model-03") != 128000 || !b.cat.has()("model-04") {
		t.Fatal("lookups")
	}
}

// Duplicate ids: the first row Copilot sent is listed, as one entry.
func TestCatalogDuplicateFirstWins(t *testing.T) {
	var c catalog
	c.set([]modelRow{
		{id: "b", raw: []byte(`{"id":"b"}`)},
		{id: "a", mask: bitChat, maxPrompt: 7, raw: []byte(`{"id":"a","n":1}`)},
		{id: "a", mask: bitResponses, raw: []byte(`{"id":"a","n":2}`)},
	})
	if got := string(*c.rendered.Load()); got != `{"object":"list","data":[{"id":"a","n":1},{"id":"b"}]}` {
		t.Fatal(got)
	}
	if m, _ := c.lookup("a"); m != bitChat || c.promptLimit("a") != 7 {
		t.Fatal("first row's mask and limit")
	}
	var empty catalog
	empty.set(nil)
	if got := string(*empty.rendered.Load()); got != `{"object":"list","data":[]}` {
		t.Fatal(got)
	}
}

// waitCollected runs the collector until wp is cleared and the table entry
// for the list is gone (the cleanup that removes it runs after the cycle).
func waitCollected(t *testing.T, wp weak.Pointer[catData], tableLen int) {
	t.Helper()
	for i := 0; i < 200; i++ {
		runtime.GC()
		if wp.Value() == nil && catTableLen() <= tableLen {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("list still held: live=%v table=%d (want <= %d)", wp.Value() != nil, catTableLen(), tableLen)
}

// The shared data is released when the last account using it goes: swept,
// evicted, or given a different list.
func TestCatalogReleased(t *testing.T) {
	runtime.GC()
	base := catTableLen()

	// swept
	var cs clientAccounts
	x, y := cs.get("gho_share_x"), cs.get("gho_share_y")
	x.cat.set(rowsOf(t, realisticModels(3, "-swept")))
	y.cat.set(rowsOf(t, realisticModels(3, "-swept")))
	geminiModels(&x.cat)
	wp := weak.Make(x.cat.data.Load())
	x, y = nil, nil
	cs.sweep(time.Now().Add(2 * clientIdle))
	if cs.count() != 0 {
		t.Fatal("not swept")
	}
	waitCollected(t, wp, base)

	// one of two accounts goes: the data stays for the other
	a, b := &clientAcct{}, &clientAcct{}
	a.cat.set(rowsOf(t, realisticModels(3, "-kept")))
	b.cat.set(rowsOf(t, realisticModels(3, "-kept")))
	wp = weak.Make(a.cat.data.Load())
	a = nil
	runtime.GC()
	runtime.GC()
	if wp.Value() == nil || b.cat.data.Load() != wp.Value() {
		t.Fatal("data released while an account still uses it")
	}

	// the last one gets a different list
	b.cat.set(rowsOf(t, realisticModels(3, "-new")))
	waitCollected(t, wp, base+1)
	runtime.KeepAlive(b)
}
