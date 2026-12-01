package server

import (
	"net/http"
	"os"
	"testing"
)

// breakStatePath makes the next Store.Save fail deterministically: the state file is replaced by a directory of the same name.
//
// rename(temp file -> target) fails on both Linux and Windows, more reliable than changing permissions (on Windows the directory read-only bit barely blocks writes).
func breakStatePath(t *testing.T, s *Server) {
	t.Helper()
	path := s.Store.Path()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove state file: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("create directory with the same name: %v", err)
	}
}

// TestAdminMutationReportsSaveFailure pins "user-initiated changes must report save failures".
//
// Historical behavior: `_ = s.Store.Save()` swallowed errors; with a full disk / locked file the API returned 200, the change lived only in memory, and was lost on restart with no log clue.
func TestAdminMutationReportsSaveFailure(t *testing.T) {
	s, _ := newTestServer(t, nil)
	before := len(s.Store.Keys())
	breakStatePath(t, s)

	rec := do(t, s, http.MethodPost, "/admin/api/keys", "", `{"name":"save-fails"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (save failures must be reported): %s", rec.Code, rec.Body.String())
	}
	if got := len(s.Store.Keys()); got != before+1 {
		t.Fatalf("key count = %d, want %d (the in-memory change did happen, it just was not persisted)", got, before+1)
	}
}

// TestAdminKeysRejectsMalformedJSON covers "malformed request bodies silently treated as empty requests".
//
// Historical behavior: decode errors were ignored -> POST /admin/api/keys with wrong fields created a key with an empty name and returned 200.
func TestAdminKeysRejectsMalformedJSON(t *testing.T) {
	s, _ := newTestServer(t, nil)
	before := len(s.Store.Keys())

	rec := do(t, s, http.MethodPost, "/admin/api/keys", "", `{"name":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if got := len(s.Store.Keys()); got != before {
		t.Fatalf("malformed request must not create a key: %d -> %d", before, got)
	}

	// An empty body stays legal: equivalent to "create a key with default parameters".
	rec = do(t, s, http.MethodPost, "/admin/api/keys", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("empty body status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := len(s.Store.Keys()); got != before+1 {
		t.Fatalf("empty body should create one key: %d -> %d", before, got)
	}
}
