package server

import (
	"net/http"
	"strings"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

type proxyAssignResult struct {
	OK       bool           `json:"ok"`
	Assigned int            `json:"assigned"`
	Cleared  int            `json:"cleared"`
	PoolSize int            `json:"pool_size"`
	InUse    int            `json:"in_use"`
	Proxies  map[string]int `json:"proxies"`
}

// The registration proxy pool is round-robined to pool accounts: by default only empty values are filled, reassign overwrites, clear rolls back.
func TestAssignProxyFromPool(t *testing.T) {
	t.Setenv("PROXY_POOL", "http://127.0.0.1:9001,http://127.0.0.1:9002")
	s := newEmptyServer(t)

	for _, a := range []*deepai.Account{
		{ID: "a", Name: "a", APIKey: "k-a", Enabled: true, Status: "ok"},
		{ID: "b", Name: "b", APIKey: "k-b", Enabled: true, Status: "ok"},
		{ID: "c", Name: "c", APIKey: "k-c", Enabled: true, Status: "ok", Proxy: "http://127.0.0.1:8000"},
	} {
		s.Store.UpsertAccount(a)
	}

	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[proxyAssignResult](t, rec.Body.Bytes())
	if out.Assigned != 2 || out.PoolSize != 2 {
		t.Fatalf("want exactly 2 empty proxies filled, got assigned=%d pool=%d", out.Assigned, out.PoolSize)
	}
	a, b, c := s.Store.Account("a"), s.Store.Account("b"), s.Store.Account("c")
	if a.Proxy == "" || b.Proxy == "" {
		t.Fatalf("empty proxies not filled: a=%q b=%q", a.Proxy, b.Proxy)
	}
	if a.Proxy == b.Proxy {
		t.Fatalf("round-robin should hand out different proxies, got %q for both", a.Proxy)
	}
	if c.Proxy != "http://127.0.0.1:8000" {
		t.Fatalf("existing proxy must not be overwritten, got %q", c.Proxy)
	}

	// By default, no reassignment.
	rec = postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy"}`)
	out = decodeJSON[proxyAssignResult](t, rec.Body.Bytes())
	if out.Assigned != 0 {
		t.Fatalf("repeat call must not assign again, got %d", out.Assigned)
	}

	// reassign overwrites everything.
	rec = postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy","reassign":true}`)
	out = decodeJSON[proxyAssignResult](t, rec.Body.Bytes())
	if out.Assigned != 3 {
		t.Fatalf("reassign should overwrite all 3, got %d", out.Assigned)
	}

	// clear rolls back.
	rec = postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy","clear":true}`)
	out = decodeJSON[proxyAssignResult](t, rec.Body.Bytes())
	if out.Cleared != 3 {
		t.Fatalf("clear should empty all 3, got %d", out.Cleared)
	}
	for _, id := range []string{"a", "b", "c"} {
		if got := s.Store.Account(id).Proxy; got != "" {
			t.Fatalf("%s proxy not emptied: %q", id, got)
		}
	}
}

// Without a proxy pool configured, the error must be actionable instead of silently succeeding.
func TestAssignProxyWithoutPool(t *testing.T) {
	t.Setenv("PROXY_POOL", "")
	t.Setenv("DEEPAI_REGISTER_PROXY_POOL", "")
	t.Setenv("PROXY_POOL_FILE", "")
	s := newEmptyServer(t)
	s.Store.UpsertAccount(&deepai.Account{ID: "a", Name: "a", APIKey: "k-a", Enabled: true})

	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-proxy"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "PROXY_POOL") {
		t.Fatalf("error should mention PROXY_POOL: %s", rec.Body.String())
	}
}
