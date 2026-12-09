package main

import (
	"net/http/httptest"
	"testing"
)

// A cached token is found without allocating: no sha256, no account, no
// slice of presented keys.
func TestClientLookupNoAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under -race")
	}
	var c clientAccounts
	want := c.get("gho_cached")
	r := httptest.NewRequest("POST", "/?key=gho_cached", nil)
	r.Header.Set("Authorization", "Bearer gho_cached")
	r.Header.Set("X-Api-Key", "sk-not-github")
	allocs := testing.AllocsPerRun(100, func() {
		var ca *clientAcct
		for _, k := range presentedKeys(r, true) {
			if ca = c.get(k); ca != nil {
				break
			}
		}
		if ca != want {
			t.Fatal("wrong account")
		}
	})
	if allocs != 0 {
		t.Fatalf("lookup allocates %v times", allocs)
	}
}

// The order in which a request's credentials are tried is unchanged, and a
// value that is not a GitHub token never makes an account.
func TestPresentedKeysOrder(t *testing.T) {
	r := httptest.NewRequest("POST", "/?key=gho_q", nil)
	r.Header.Set("Authorization", "Bearer  gho_b ")
	r.Header.Set("Api-Key", "gho_c")
	r.Header.Set("X-Api-Key", "gho_d")
	r.Header.Set("X-Goog-Api-Key", "gho_g")
	got := presentedKeys(r, true)
	want := []string{"gho_g", "gho_d", "gho_c", "gho_b", "gho_q"}
	if len(got) != len(want) {
		t.Fatalf("%q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%q, want %q", got, want)
		}
	}
	if got := presentedKeys(r, false); len(got) != 3 || got[0] != "gho_d" || got[2] != "gho_b" {
		t.Fatalf("openai order %q", got)
	}

	var c clientAccounts
	if c.get("sk-abc") != nil || c.count() != 0 {
		t.Fatal("non-GitHub value made an account")
	}
	a := c.get("github_pat_x")
	if a == nil || a.a.kind != credPAT || a.a.id == "" || a.a.gh != "github_pat_x" || c.get("github_pat_x") != a {
		t.Fatal("account not built or not cached")
	}
}
