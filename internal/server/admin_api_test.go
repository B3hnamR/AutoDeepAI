package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// overview should only contain metadata that does not grow with the account count, not the account list.
func TestOverviewEndpointShape(t *testing.T) {
	s, key := newTestServer(t, nil)

	rec := do(t, s, http.MethodGet, "/admin/api/overview", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, k := range []string{"accounts", "ready", "keys", "models", "settings", "stats", "default_model", "machine_id"} {
		if _, ok := d[k]; !ok {
			t.Fatalf("overview missing field %q", k)
		}
	}
	// The account list must go through the paginated endpoint; overview should not send it.
	if _, ok := d["items"]; ok {
		t.Fatal("overview should not contain items")
	}
	if got, _ := d["accounts"].(float64); got < 1 {
		t.Fatalf("bad accounts count: %v", d["accounts"])
	}
}

// The paginated endpoint should honor offset/limit and return the filtered total.
func TestAccountsPageEndpoint(t *testing.T) {
	s, key := newTestServer(t, nil)
	for _, id := range []string{"b1", "b2"} {
		s.Store.UpsertAccount(&deepai.Account{ID: id, APIKey: "sk-" + id, Group: "g2", Enabled: true})
	}

	rec := do(t, s, http.MethodGet, "/admin/api/accounts?offset=0&limit=2", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Items  []map[string]any `json:"items"`
		Total  int              `json:"total"`
		Offset int              `json:"offset"`
		Limit  int              `json:"limit"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if page.Total != 3 {
		t.Fatalf("total = %d, want 3", page.Total)
	}
	if len(page.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(page.Items))
	}
	// What is sent down is a projection: must have a masked key and no password.
	if _, ok := page.Items[0]["key"]; !ok {
		t.Fatal("missing key projection")
	}
	if _, ok := page.Items[0]["password"]; ok {
		t.Fatal("password should not be sent down")
	}

	// Group filter
	rec = do(t, s, http.MethodGet, "/admin/api/accounts?group=g2", key, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if page.Total != 2 {
		t.Fatalf("group-filtered total = %d, want 2", page.Total)
	}
}

// An idle refresh should hit the ETag and return 304.
func TestOverviewETag(t *testing.T) {
	s, key := newTestServer(t, nil)

	rec := do(t, s, http.MethodGet, "/admin/api/overview", key, "")
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("overview missing ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.RemoteAddr = "127.0.0.1:34567"
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)

	if rec2.Code != http.StatusNotModified {
		t.Fatalf("an ETag hit should return 304, got %d", rec2.Code)
	}
}

// The metadata endpoint only gives the account **count**, not an account array (which grows
// linearly with pool size).
//
// This contract replaces the retired /admin/api/state?accounts=0 compatibility branch.
func TestOverviewOmitsAccountList(t *testing.T) {
	s, key := newTestServer(t, nil)

	rec := do(t, s, http.MethodGet, "/admin/api/overview", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, isArray := d["accounts"].([]any); isArray {
		t.Fatalf("overview should not send an account array, got %#v", d["accounts"])
	}
	if _, ok := d["accounts"].(float64); !ok {
		t.Fatalf("accounts should be the total account count, got %#v", d["accounts"])
	}
	if _, ok := d["stats"]; !ok {
		t.Fatal("metadata should still exist")
	}
}

// The logs endpoint should accept filter parameters.
func TestLogsEndpointFilters(t *testing.T) {
	s, key := newTestServer(t, nil)
	s.Store.Record(store.LogEntry{Time: 1, Endpoint: "chat", Status: 200}, 0)
	s.Store.Record(store.LogEntry{Time: 2, Endpoint: "audio", Status: 500}, 0)

	rec := do(t, s, http.MethodGet, "/admin/api/logs?endpoint=chat", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var d struct {
		Logs []map[string]any `json:"logs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(d.Logs) != 1 || d.Logs[0]["endpoint"] != "chat" {
		t.Fatalf("filter had no effect: %#v", d.Logs)
	}
}

// TestLogsEndpointRejectsUnsupportedMethod guards the method set of /admin/api/logs.
//
// Previously only DELETE was blocked: POST / PUT fell into the "query" branch and echoed the
// logs back. Seeing 200, callers easily believed a "write succeeded" when nothing happened.
func TestLogsEndpointRejectsUnsupportedMethod(t *testing.T) {
	s, key := newTestServer(t, nil)
	s.Store.Record(store.LogEntry{Time: 1, Endpoint: "chat", Status: 200}, 0)

	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		rec := do(t, s, m, "/admin/api/logs", key, "{}")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /admin/api/logs = %d, want 405", m, rec.Code)
		}
		if strings.Contains(rec.Body.String(), `"logs"`) {
			t.Errorf("%s /admin/api/logs still returned a log body: %s", m, rec.Body.String())
		}
	}
	// GET / DELETE must keep working.
	if rec := do(t, s, http.MethodGet, "/admin/api/logs", key, ""); rec.Code != http.StatusOK {
		t.Errorf("GET = %d, want 200", rec.Code)
	}
	if rec := do(t, s, http.MethodDelete, "/admin/api/logs", key, ""); rec.Code != http.StatusOK {
		t.Errorf("DELETE = %d, want 200", rec.Code)
	}
}

func TestAdminSettingsTrayOptionsAndCallback(t *testing.T) {
	s, key := newTestServer(t, nil)
	var callbackGot store.Settings
	var callbackCalled int
	s.OnSettingsSaved = func(st store.Settings) {
		callbackCalled++
		callbackGot = st
	}

	rec := do(t, s, http.MethodPost, "/admin/api/settings", key, `{"show_in_tray":true,"close_to_tray":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if callbackCalled != 1 || !callbackGot.ShowInTray || !callbackGot.CloseToTray {
		t.Fatalf("OnSettingsSaved called=%d got=%+v", callbackCalled, callbackGot)
	}
	var resp struct {
		OK       bool           `json:"ok"`
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.Settings["show_in_tray"] != true || resp.Settings["close_to_tray"] != true {
		t.Fatalf("settings response missing tray flags: %+v", resp.Settings)
	}
}
