package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/upstream/deepai"
)

// fixtureModels is a catalog covering every shape: free / paid / per-second billing / responses endpoint.
func fixtureModels() []deepai.Model {
	return []deepai.Model{
		{
			ID: "free-chat", Name: "Free Chat", Reasoning: true,
			Input: []string{"text", "image"}, ContextWindow: 1048576, MaxTokens: 131072,
			TheosPerRequest: "0",
		},
		{
			ID: "paid-chat", Name: "Paid Chat", Premier: true, Reasoning: true,
			Input: []string{"text"}, ContextWindow: 1000000, MaxTokens: 64000,
			TheosPerRequest: "15", TheosPerSecond: map[string]string{"standard": "0.5"},
		},
		{
			ID: "paid-responses", Name: "Paid Responses", Premier: true,
			Input: []string{"text", "image"}, API: "openai-responses",
			TheosPerRequest: "50",
		},
	}
}

// TestPublicModelsExposeDeepAIMeta pins the deepai metadata fields of /v1/models.
//
// Clients (including scripts outside the console) rely on them for the context window and
// billing; a missing field does not error, it just silently becomes undefined.
func TestPublicModelsExposeDeepAIMeta(t *testing.T) {
	s, key := newTestServer(t, nil)
	s.Store.SetModels(fixtureModels(), "free-chat")

	rec := do(t, s, http.MethodGet, "/v1/models", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models = %d: %s", rec.Code, rec.Body.String())
	}

	var payload struct {
		Object string `json:"object"`
		Data   []struct {
			ID     string         `json:"id"`
			Object string         `json:"object"`
			Owned  string         `json:"owned_by"`
			Deep   map[string]any `json:"deepai"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("the response is not valid JSON: %v", err)
	}
	if payload.Object != "list" || len(payload.Data) != 3 {
		t.Fatalf("bad list structure: object=%q count=%d", payload.Object, len(payload.Data))
	}

	for _, m := range payload.Data {
		if m.Object != "model" || m.Owned != "deepai" {
			t.Errorf("%s: wrong object/owned_by", m.ID)
		}
		for _, field := range []string{
			"name", "reasoning", "input", "context_window", "max_tokens",
			"premier", "free", "api", "theos_per_request", "theos_per_second",
			"effective_context_window", "context_body_bytes",
		} {
			if _, ok := m.Deep[field]; !ok {
				t.Errorf("%s: deepai metadata is missing %q", m.ID, field)
			}
		}
	}

	// free must share one source of truth with Model.Free(): a paid model must not be marked
	// free even when cheap.
	byID := map[string]map[string]any{}
	for _, m := range payload.Data {
		byID[m.ID] = m.Deep
	}
	if byID["free-chat"]["free"] != true {
		t.Error("free-chat should be marked free=true")
	}
	if byID["paid-chat"]["free"] != false {
		t.Error("paid-chat should be marked free=false")
	}
	sec, ok := byID["paid-chat"]["theos_per_second"].(map[string]any)
	if !ok || sec["standard"] != "0.5" {
		t.Fatalf("theos_per_second not exposed: %#v", byID["paid-chat"]["theos_per_second"])
	}

	// context_window keeps the upstream nominal value (320k/1M as-is) and the effective value
	// is sent in its own field: per issue #7 measurements, the upstream starts silently
	// truncating request bodies around 196 KB, so the nominal value alone misleads clients.
	if got := byID["free-chat"]["context_window"]; got != float64(1048576) {
		t.Fatalf("context_window should keep the upstream nominal value 1048576, got %v", got)
	}
	if got := byID["free-chat"]["effective_context_window"]; got != float64(320000) {
		t.Fatalf("effective_context_window = %v, want 320000 (catalogContextCap)", got)
	}
	if got := byID["free-chat"]["context_body_bytes"]; got != float64(respstate.ContextBodyBytes()) {
		t.Fatalf("context_body_bytes = %v, want %d", got, respstate.ContextBodyBytes())
	}
}

// TestAdminModelsExposeFreeAndPerSecond pins the console model list fields.
//
// The console's "billing" column reads the free field sent down by the backend (it no longer
// computes its own criteria), and the "per-second billing" column reads theosPerSecond; missing
// either one silently blanks the column.
func TestAdminModelsExposeFreeAndPerSecond(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.Store.SetModels(fixtureModels(), "free-chat")

	rec := do(t, s, http.MethodGet, "/admin/api/models", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/models = %d", rec.Code)
	}

	var got struct {
		Models []map[string]any `json:"models"`
		Def    string           `json:"default_model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("the response is not valid JSON: %v", err)
	}
	if got.Def != "free-chat" {
		t.Fatalf("default_model = %q", got.Def)
	}
	if len(got.Models) != 3 {
		t.Fatalf("model count = %d, want 3", len(got.Models))
	}

	for _, m := range got.Models {
		if _, ok := m["free"]; !ok {
			t.Errorf("%v: missing free (the console billing column depends on it)", m["id"])
		}
		if _, ok := m["theosPerSecond"]; !ok {
			t.Errorf("%v: missing theosPerSecond (the console per-second billing column depends on it)", m["id"])
		}
		if _, ok := m["contextWindow"]; !ok {
			t.Errorf("%v: missing contextWindow", m["id"])
		}
	}

	freeCount := 0
	for _, m := range got.Models {
		if m["free"] == true {
			freeCount++
		}
	}
	if freeCount != 1 {
		t.Fatalf("free model count = %d, want 1 (only free-chat)", freeCount)
	}
}

// TestAdminModelsFallbackWhenCatalogEmpty confirms that on a fresh install with an unreachable
// upstream, both the console and /v1/models fall back to the same fallback model (there was a
// case where one side was empty and the other was not).
func TestAdminModelsFallbackWhenCatalogEmpty(t *testing.T) {
	s, key := newTestServer(t, nil)

	var admin struct {
		Models  []map[string]any `json:"models"`
		Default string           `json:"default_model"`
	}
	if err := json.Unmarshal(do(t, s, http.MethodGet, "/admin/api/models", "", "").Body.Bytes(), &admin); err != nil {
		t.Fatalf("failed to parse the admin response: %v", err)
	}
	var pub struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(do(t, s, http.MethodGet, "/v1/models", key, "").Body.Bytes(), &pub); err != nil {
		t.Fatalf("failed to parse the public response: %v", err)
	}

	if len(admin.Models) != 1 || admin.Models[0]["id"] != deepai.DefaultModel {
		t.Fatalf("bad admin fallback catalog: %#v", admin.Models)
	}
	if admin.Default != deepai.DefaultModel {
		t.Fatalf("admin default_model = %q", admin.Default)
	}
	if len(pub.Data) != 1 || pub.Data[0].ID != deepai.DefaultModel {
		t.Fatalf("bad public fallback catalog: %#v", pub.Data)
	}
}

// Since 2026-11-14 the upstream /models requires Api-Key: catalog refresh must borrow an
// account's credentials, and with an empty pool it must give an actionable error rather than
// throwing the upstream 401 at the console.
func TestRefreshModelsNeedsAccount(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)
	s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		a.Enabled = false
		return true
	})

	_, err := s.RefreshModels(context.Background())
	if err == nil {
		t.Fatal("it should error on no account available")
	}
	if !strings.Contains(err.Error(), "Api-Key") {
		t.Fatalf("the error should state that Api-Key is required, got %v", err)
	}
	if got := countPath(u, deepai.ModelBasePath+deepai.PathModels); got != 0 {
		t.Fatalf("without credentials no request should be sent, got %d", got)
	}
}

// With an account available, its key must be sent (otherwise the catalog fetch 401s for sure).
func TestRefreshModelsSendsAccountKey(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	models, err := s.RefreshModels(context.Background())
	if err != nil {
		t.Fatalf("RefreshModels: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("the catalog should not be empty")
	}
	if key := u.last(t).Header.Get(deepai.HeaderKeyName); key != "upstream-key" {
		t.Fatalf("the catalog fetch Api-Key = %q, want upstream-key", key)
	}
}

// probeAccount prefers a "ready + with machine fingerprint" account; failing that it falls back
// to any enabled account with a key.
func TestProbeAccountPrefersReadyWithMachine(t *testing.T) {
	s, _ := newTestServer(t, nil) // acc-1: ok, but no machine fingerprint
	s.Store.UpsertAccount(&deepai.Account{
		ID: "with-machine", Name: "wm", APIKey: "k-wm", Enabled: true, Status: "ok",
		MachineID: "11111111-1111-1111-1111-111111111111",
	})
	s.Store.UpsertAccount(&deepai.Account{
		ID: "disabled", Name: "off", APIKey: "k-off", Enabled: false,
	})

	got := s.probeAccount()
	if got == nil || got.ID != "with-machine" {
		t.Fatalf("the ready account with a machine fingerprint should be preferred, got %+v", got)
	}

	s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		if a.ID == "with-machine" || a.ID == "disabled" {
			a.Enabled = false
		}
		return true
	})
	if got := s.probeAccount(); got == nil || got.ID != "acc-1" {
		t.Fatalf("it should fall back to the still-enabled acc-1, got %+v", got)
	}
}
