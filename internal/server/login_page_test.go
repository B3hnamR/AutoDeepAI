package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
)

// The admin password login page (/login) and its validation endpoint (/admin/api/auth).
//
// Regression background: the console header originally had a password input box directly in
// it, keeping the password visible on screen on a long-lived page. After moving to a separate
// login page, this chain must not break: the page opens, validation works, and a loopback
// caller is not blocked when no password is set.

func TestLoginPageServed(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	rec := do(t, s, http.MethodGet, "/login", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/login HTTP %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("/login Content-Type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{`id="loginForm"`, `id="loginPw"`, `id="loginErr"`, `/js/login.js`} {
		if !strings.Contains(body, want) {
			t.Errorf("/login is missing %s", want)
		}
	}
	// The login page must not carry the console's form (the two pages have different duties;
	// mixing them suggests data can be changed without logging in).
	if strings.Contains(body, `id="acctTable"`) {
		t.Error("/login should not contain the console account table")
	}
}

func TestLoginScriptServed(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	rec := do(t, s, http.MethodGet, "/js/login.js", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/js/login.js HTTP %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "/admin/api/auth") {
		t.Error("login.js should call /admin/api/auth to validate the password")
	}
}

func TestAdminAuthEndpoint(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	// No admin password set: loopback requests pass directly (otherwise the console is
	// unreachable forever).
	if rec := do(t, s, http.MethodPost, "/admin/api/auth", "", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("with no password set it should be 200, got %d", rec.Code)
	}

	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })
	if rec := do(t, s, http.MethodPost, "/admin/api/auth", "", "{}"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing password should be 401, got %d", rec.Code)
	}
	// do() puts the password in Authorization: Bearer.
	if rec := do(t, s, http.MethodPost, "/admin/api/auth", "wrong", "{}"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password should be 401, got %d", rec.Code)
	}
	if rec := do(t, s, http.MethodPost, "/admin/api/auth", "s3cret", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("correct password should be 200, got %d", rec.Code)
	}
	// The response body must not contain the password itself.
	var body map[string]any
	rec := do(t, s, http.MethodPost, "/admin/api/auth", "s3cret", "{}")
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(body) != 1 || body["ok"] != true {
		t.Fatalf("the response body should contain only {ok:true}, got %#v", body)
	}
}

func TestHealthExposesAdminRequired(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	read := func() bool {
		rec := do(t, s, http.MethodGet, "/health", "", "")
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("parse /health: %v", err)
		}
		v, ok := body["admin_required"].(bool)
		if !ok {
			t.Fatalf("/health is missing the admin_required field: %#v", body)
		}
		return v
	}

	if read() {
		t.Fatal("admin_required should be false when no password is set")
	}
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })
	if !read() {
		t.Fatal("admin_required should be true once a password is set")
	}
}
