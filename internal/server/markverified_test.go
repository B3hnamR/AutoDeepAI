package server

import (
	"net/http"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

// After background verification completes, the register flow backfills email_verified.
func TestMarkVerifiedByID(t *testing.T) {
	s := newEmptyServer(t)
	s.Store.UpsertAccount(&deepai.Account{ID: "acc-1", Name: "n", APIKey: "sk-1", Email: "a@b.com"})

	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"mark-verified","id":"acc-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if a := s.Store.Account("acc-1"); a == nil || !a.EmailVerified {
		t.Fatalf("email_verified not backfilled: %#v", a)
	}

	// Idempotent: repeated calls must not fail.
	if rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"mark-verified","id":"acc-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("repeated call should be idempotent, got %d", rec.Code)
	}
}

// When pool admission fails but verification succeeded, only the email is usable; fall back to email lookup.
func TestMarkVerifiedByEmailFallback(t *testing.T) {
	s := newEmptyServer(t)
	s.Store.UpsertAccount(&deepai.Account{ID: "acc-9", Name: "n", APIKey: "sk-9", Email: "fallback@b.com"})

	rec := postAdmin(t, s, "/admin/api/accounts",
		`{"action":"mark-verified","id":"stale-id","email":"FALLBACK@b.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if a := s.Store.Account("acc-9"); a == nil || !a.EmailVerified {
		t.Fatalf("backfill by email failed: %#v", a)
	}
}

func TestMarkVerifiedMissingAccount(t *testing.T) {
	s := newEmptyServer(t)
	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"mark-verified","id":"nope"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing account should return 404, got %d: %s", rec.Code, rec.Body.String())
	}
}
