package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v0.7.4", "v0.7.3", true},
		{"v0.8.0", "v0.7.9", true},
		{"v1.0.0", "v0.99.99", true},
		{"v0.7.10", "v0.7.9", true},
		{"v0.7.3", "v0.7.3", false},
		{"v0.7.2", "v0.7.3", false},
		{"v0.7.4", "dev", false},
		{"v0.7.4-rc1", "v0.7.3", false},
		{"latest", "v0.7.3", false},
		{"v+1.0.0", "v0.7.3", false},
		{"v1..0", "v0.7.3", false},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestCheckLatest(t *testing.T) {
	latest := "v0.9.1"
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/"+latest, http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/", func(w http.ResponseWriter, r *http.Request) {})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Setenv("COMET_DOWNLOAD_BASE", srv.URL+"/releases")

	var mu sync.Mutex
	var buf bytes.Buffer
	logHookMu.Lock()
	logHook = func(b []byte) { mu.Lock(); buf.Write(b); mu.Unlock() }
	logHookMu.Unlock()
	t.Cleanup(func() { logHookMu.Lock(); logHook = nil; logHookMu.Unlock() })
	logs := func() string { mu.Lock(); defer mu.Unlock(); s := buf.String(); buf.Reset(); return s }

	old := version
	t.Cleanup(func() { version = old })

	version = "v0.7.4"
	checkLatest(context.Background())
	if l := logs(); !strings.Contains(l, `event="update available"`) || !strings.Contains(l, "latest=v0.9.1") || !strings.Contains(l, "version=v0.7.4") {
		t.Fatalf("newer release: %q", l)
	}
	version = "v0.9.1"
	checkLatest(context.Background())
	if l := logs(); l != "" {
		t.Fatalf("up to date: %q", l)
	}
	version = "dev"
	checkLatest(context.Background())
	if l := logs(); l != "" {
		t.Fatalf("dev build: %q", l)
	}
	version = "v0.7.4"
	t.Setenv("COMET_UPDATE_CHECK", "0")
	checkLatest(context.Background())
	if l := logs(); l != "" {
		t.Fatalf("disabled: %q", l)
	}
	t.Setenv("COMET_UPDATE_CHECK", "")
	t.Setenv("COMET_DOWNLOAD_BASE", srv.URL+"/nothing")
	checkLatest(context.Background())
	if l := logs(); !strings.Contains(l, `event="update check failed"`) {
		t.Fatalf("no release: %q", l)
	}
}

// Mirrors that the old GET-and-follow lookup handled must keep working: HEAD
// rejected, a tag page that 404s (assets only), a relative or multi-hop redirect.
func TestLatestTagMirrors(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"github": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/r/latest" {
				http.Redirect(w, r, "/r/tag/v1.2.3", http.StatusFound)
			}
		},
		"head rejected": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path == "/r/latest" {
				http.Redirect(w, r, "/r/tag/v1.2.3", http.StatusFound)
			}
		},
		"tag page 404": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/r/latest" {
				w.Header().Set("Location", "tag/v1.2.3")
				w.WriteHeader(http.StatusMovedPermanently)
				return
			}
			http.NotFound(w, r)
		},
		"two hops": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/r/latest":
				http.Redirect(w, r, "/r/latest/", http.StatusTemporaryRedirect)
			case "/r/latest/":
				http.Redirect(w, r, "/r/tag/v1.2.3?x=1", http.StatusFound)
			}
		},
	} {
		srv := httptest.NewServer(h)
		tag, err := latestTag(context.Background(), srv.Client(), srv.URL+"/r")
		srv.Close()
		if err != nil || tag != "v1.2.3" {
			t.Errorf("%s: %q %v", name, tag, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	if tag, err := latestTag(context.Background(), srv.Client(), srv.URL+"/r"); err == nil {
		t.Errorf("no redirect: got %q", tag)
	}
}
