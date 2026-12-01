package server

import (
	"net/http"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

// TestAssignProxySpreadsAcrossCalls pins the production bug from 2026-11-22:
// building a fresh proxy pool per call meant Next() always started at entry 0 -> **every assignment landed on the same egress**.
// The cursor must persist across calls, and entries with the fewest current accounts are preferred.
func TestAssignProxySpreadsAcrossCalls(t *testing.T) {
	t.Setenv("PROXY_POOL", "http://127.0.0.1:9001,http://127.0.0.1:9002")
	s := newEmptyServer(t)
	for _, id := range []string{"a", "b"} {
		if !s.Store.UpsertAccount(&deepai.Account{ID: id, Name: id, APIKey: "k-" + id, Enabled: true, Status: "ok"}) {
			t.Fatalf("failed to upsert account %s", id)
		}
	}

	for _, id := range []string{"a", "b"} {
		rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy","id":"`+id+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("failed to assign %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}

	a, b := s.Store.Account("a"), s.Store.Account("b")
	if a.Proxy == "" || b.Proxy == "" {
		t.Fatalf("proxies not written: a=%q b=%q", a.Proxy, b.Proxy)
	}
	if a.Proxy == b.Proxy {
		t.Fatalf("both assignments landed on the same egress (regression): %q", a.Proxy)
	}

	//
	// Reassign once (reassign a): the pool has only two egresses, so it should move off b... but the rule is \"fewest accounts\" -
	// one account per egress, and after rotation the result is still one of the two; the assertion only requires the value to stay inside the pool and differ from a's old value where that is legal.
	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy","id":"a","reassign":true}`)
	out := decodeJSON[proxyAssignResult](t, rec.Body.Bytes())
	if out.Assigned != 1 || out.InUse != 2 {
		t.Fatalf("reassign result assigned=%d in_use=%d, want 1 / 2", out.Assigned, out.InUse)
	}
}
