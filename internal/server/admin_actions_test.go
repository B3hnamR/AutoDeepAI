package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autodeepai/internal/core/credimport"
	"autodeepai/internal/upstream/deepai"
)

// These tests cover 5 actions with **zero coverage** before the refactor: import / manual / remove / toggle /
// clear-errors. After the table-driven refactor (admin_actions.go), every action's input struct
// changed; these tests pin their behavior.

// theosUpstream returns a fake upstream whose /theos reports quota.
func theosUpstream(t *testing.T) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, deepai.PathTheos) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"enabled":true,"balance":"200","granted":"200"}`))
			return
		}
		http.NotFound(w, r)
	})
}

func TestAdminActionManualThenToggleClearRemove(t *testing.T) {
	s, _ := newTestServer(t, theosUpstream(t))

	// manual: create an account.
	rec := do(t, s, http.MethodPost, "/admin/api/accounts", "",
		`{"action":"manual","api_key":"sk-manual-1","name":"manual-acct","group":"g9"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("manual = %d: %s", rec.Code, rec.Body.String())
	}
	type manualResp struct {
		OK  bool   `json:"ok"`
		New bool   `json:"new"`
		ID  string `json:"id"`
	}
	created := decodeJSON[manualResp](t, rec.Body.Bytes())
	if !created.OK || !created.New || created.ID == "" {
		t.Fatalf("unexpected manual response: %+v", created)
	}
	acct := s.Store.Account(created.ID)
	if acct == nil {
		t.Fatal("account missing after manual")
	}
	if acct.Name != "manual-acct" || acct.Group != "g9" || acct.Source != "manual" {
		t.Fatalf("account fields not written per request: %+v", acct)
	}
	if !acct.Enabled {
		t.Fatal("a new account should be enabled by default")
	}
	s.Pool.Wait() // wait for the async liveness probe to finish, avoiding a race with TempDir cleanup

	// toggle: flips the enabled state.
	if rec := do(t, s, http.MethodPost, "/admin/api/accounts", "",
		`{"action":"toggle","id":"`+created.ID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("toggle = %d", rec.Code)
	}
	if s.Store.Account(created.ID).Enabled {
		t.Fatal("toggle did not disable the account")
	}
	do(t, s, http.MethodPost, "/admin/api/accounts", "", `{"action":"toggle","id":"`+created.ID+`"}`)
	if !s.Store.Account(created.ID).Enabled {
		t.Fatal("the second toggle did not re-enable")
	}

	// clear-errors: clears the failure count and error state.
	s.Store.UpdateAccount(created.ID, func(a *deepai.Account) {
		a.Failures = 7
		a.Status = "error"
		a.LastErr = "boom"
	})
	if rec := do(t, s, http.MethodPost, "/admin/api/accounts", "",
		`{"action":"clear-errors","id":"`+created.ID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("clear-errors = %d", rec.Code)
	}
	cleared := s.Store.Account(created.ID)
	if cleared.Failures != 0 || cleared.Status != "unknown" || cleared.LastErr != "" {
		t.Fatalf("clear-errors did not fully clear: %+v", cleared)
	}

	// remove: returns ok=true for an existing account, ok=false for a nonexistent one.
	type okResp struct {
		OK bool `json:"ok"`
	}
	rec = do(t, s, http.MethodPost, "/admin/api/accounts", "", `{"action":"remove","id":"`+created.ID+`"}`)
	removed := decodeJSON[okResp](t, rec.Body.Bytes())
	if !removed.OK {
		t.Fatalf("removing an existing account should return ok=true: %s", rec.Body.String())
	}
	if s.Store.Account(created.ID) != nil {
		t.Fatal("account still exists after remove")
	}

	rec = do(t, s, http.MethodPost, "/admin/api/accounts", "", `{"action":"remove","id":"no-such-id"}`)
	removed = decodeJSON[okResp](t, rec.Body.Bytes())
	if removed.OK {
		t.Fatalf("removing a nonexistent account should return ok=false: %s", rec.Body.String())
	}

	// toggle / clear-errors on nonexistent account -> 404.
	if rec := do(t, s, http.MethodPost, "/admin/api/accounts", "", `{"action":"toggle","id":"no-such-id"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("toggle nonexistent account should return 404, got %d", rec.Code)
	}
	if rec := do(t, s, http.MethodPost, "/admin/api/accounts", "", `{"action":"clear-errors","id":"no-such-id"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("clear-errors nonexistent account should return 404, got %d", rec.Code)
	}
}

func TestAdminActionImportFromDir(t *testing.T) {
	s, _ := newTestServer(t, nil)

	base := t.TempDir()
	dir := filepath.Join(base, "userdata", "secrets")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cred := `{"apiKey":"sk-from-desktop","username":"desk@example.com"}`
	if err := os.WriteFile(filepath.Join(dir, credimport.CredentialFile), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}

	type importResp struct {
		OK       bool `json:"ok"`
		Count    int  `json:"count"`
		Imported []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
			New  bool   `json:"new"`
		} `json:"imported"`
	}

	body := mustMarshal(t, map[string]string{"action": "import", "dir": base}) // Windows paths contain backslashes and must go through JSON encoding
	rec := do(t, s, http.MethodPost, "/admin/api/accounts", "", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[importResp](t, rec.Body.Bytes())
	if !got.OK || got.Count != 1 || len(got.Imported) != 1 {
		t.Fatalf("unexpected import result: %+v", got)
	}
	if !got.Imported[0].New {
		t.Fatal("the first import should create a new account")
	}
	if !strings.HasSuffix(got.Imported[0].Path, credimport.CredentialFile) {
		t.Fatalf("import path = %q", got.Imported[0].Path)
	}
	if acct := s.Store.Account(got.Imported[0].ID); acct == nil || acct.Source != "desktop" {
		t.Fatalf("imported account not stored or wrong source: %+v", acct)
	}

	// Import again: the same key goes through Upsert, not a new creation.
	rec = do(t, s, http.MethodPost, "/admin/api/accounts", "", body)
	again := decodeJSON[importResp](t, rec.Body.Bytes())
	if len(again.Imported) != 1 || again.Imported[0].New {
		t.Fatalf("a repeated import should reuse the existing account: %+v", again)
	}
	s.Pool.Wait()
}

func TestAdminActionRejectsBadInput(t *testing.T) {
	s, _ := newTestServer(t, nil)

	cases := []struct {
		name string
		body string
		want int
	}{
		{"unknown action", `{"action":"nope"}`, http.StatusBadRequest},
		{"missing action", `{}`, http.StatusBadRequest},
		{"invalid JSON", `{`, http.StatusBadRequest},
		{"manual missing key", `{"action":"manual"}`, http.StatusBadRequest},
		{"import directory missing", `{"action":"import","dir":"/no/such/dir"}`, http.StatusBadRequest},
		{"set-group missing group", `{"action":"set-group","id":"x"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if rec := do(t, s, http.MethodPost, "/admin/api/accounts", "", c.body); rec.Code != c.want {
			t.Errorf("%s: status = %d, want %d: %s", c.name, rec.Code, c.want, rec.Body.String())
		}
	}

	// The unknown-action error text must include the action name for easier console debugging.
	rec := do(t, s, http.MethodPost, "/admin/api/accounts", "", `{"action":"nope"}`)
	if !strings.Contains(rec.Body.String(), "unknown action: nope") {
		t.Fatalf("error text missing the action name: %s", rec.Body.String())
	}

	// Verbs beyond the read methods should return 405.
	if rec := do(t, s, http.MethodPut, "/admin/api/accounts", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d, want 405", rec.Code)
	}
}
