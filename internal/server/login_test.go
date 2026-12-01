package server

import (
	"encoding/json"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// Browser login (including Google login) callbacks only exchange for an API key, without a machine fingerprint.
// Pool enrollment must add a separate UUID: the upstream grants daily free quota per machine, so reusing the local
// fingerprint would make multiple accounts share one quota (only the first could claim it).
func TestLoginPollAssignsMachineID(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/theos") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"200","granted":"200","lane_version":4}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	s, _ := newTestServer(t, u)

	sess := &loginSession{ID: "sid", State: "st", Created: time.Now()}
	sess.setResult(&loginResult{Creds: &deepai.Credentials{APIKey: "oauth-key", Username: "google-user"}})
	s.Login.put(sess)

	rec := do(t, s, http.MethodPost, "/admin/api/login/poll", "", `{"session_id":"sid"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/poll should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("login/poll should return status=ok: %s", rec.Body.String())
	}

	var acct *deepai.Account
	for _, a := range s.Store.Accounts() {
		if a.APIKey == "oauth-key" {
			acct = a
			break
		}
	}
	if acct == nil {
		t.Fatal("the browser-login account was not enrolled into the pool")
	}
	if acct.Source != "oauth" {
		t.Errorf("source should be oauth, got %q", acct.Source)
	}
	if strings.TrimSpace(acct.MachineID) == "" {
		t.Fatal("browser-login enrollment did not assign a separate machine fingerprint")
	}
	// Enrollment starts a background liveness probe: wait for it to finish writing, otherwise TempDir cleanup races the write.
	s.Pool.Wait()
}

// When a proxy pool is configured (PROXY_POOL / PROXY_POOL_FILE), browser-login enrollment must assign
// egress round-robin: the daily free quota of the same direct IP is shared. This test enrolls twice on the same Server,
// verifying the cursor keeps advancing within the process (rather than restarting from the first proxy each time).
func TestLoginPollAssignsProxyFromPool(t *testing.T) {
	t.Setenv("PROXY_POOL", "http://127.0.0.1:1,http://127.0.0.1:2")

	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/theos") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"200","granted":"200","lane_version":4}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	s, _ := newTestServer(t, u)

	poll := func(id, key string) *deepai.Account {
		t.Helper()
		sess := &loginSession{ID: id, State: "st-" + id, Created: time.Now()}
		sess.setResult(&loginResult{Creds: &deepai.Credentials{APIKey: key, Username: "user-" + id}})
		s.Login.put(sess)
		rec := do(t, s, http.MethodPost, "/admin/api/login/poll", "", `{"session_id":"`+id+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("login/poll(%s) should return 200, got %d: %s", id, rec.Code, rec.Body.String())
		}
		for _, a := range s.Store.Accounts() {
			if a.APIKey == key {
				return a
			}
		}
		t.Fatalf("account %s not enrolled", key)
		return nil
	}

	a1 := poll("sid-1", "oauth-key-1")
	a2 := poll("sid-2", "oauth-key-2")
	if a1.Proxy == "" || a2.Proxy == "" {
		t.Fatalf("oauth enrollment should auto-assign a proxy, got %q / %q", a1.Proxy, a2.Proxy)
	}
	if a1.Proxy == a2.Proxy {
		t.Fatalf("the proxy pool should round-robin to different egresses, got %q for both", a1.Proxy)
	}
	s.Pool.Wait()
}

// Re-signing in via browser OAuth with the same username and a rotated API key must update
// the existing account in place rather than creating a duplicate row.
func TestLoginPollDedupesByUsernameWithRotatedKey(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/theos") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"76","granted":"76","lane_version":8}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	s, _ := newTestServer(t, u)

	if !s.Store.UpsertAccount(&deepai.Account{
		ID:       "desk-1",
		Name:     "alice",
		Username: "alice",
		Source:   "desktop",
		APIKey:   "old-desktop-key",
		Group:    "prod",
		Enabled:  true,
		Status:   "unknown",
	}) {
		t.Fatal("initial desktop account insert failed")
	}

	sess := &loginSession{ID: "sid-dup", State: "st-dup", Created: time.Now()}
	sess.setResult(&loginResult{Creds: &deepai.Credentials{APIKey: "new-oauth-key", Username: "Alice"}})
	s.Login.put(sess)

	rec := do(t, s, http.MethodPost, "/admin/api/login/poll", "", `{"session_id":"sid-dup"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/poll = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"new":false`) {
		t.Fatalf("expected existing account update (new:false), got %s", rec.Body.String())
	}
	accts := s.Store.Accounts()
	if len(accts) != 2 {
		t.Fatalf("account count = %d, want 2 (seed + updated desk-1, no duplicate)", len(accts))
	}
	merged := s.Store.Account("desk-1")
	if merged == nil || merged.APIKey != "new-oauth-key" || merged.Group != "prod" {
		t.Fatalf("unexpected merged account: %+v", merged)
	}
	s.Pool.Wait()
}

// Fake upstream: exchanges codes; other paths respond as needed.
func loginUpstream(t *testing.T, apiKey, username string) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/desktop_auth/exchange/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"api_key":"`+apiKey+`","username":"`+username+`","is_pro":false}`)
		case strings.HasSuffix(r.URL.Path, "/theos"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"200","granted":"200","lane_version":4}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// Starts one login session and returns (session_id, state).
func startLogin(t *testing.T, s *Server) (string, string) {
	t.Helper()
	rec := do(t, s, http.MethodPost, "/admin/api/login/start", "", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/start should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		SessionID string `json:"session_id"`
		Port      int    `json:"port"`
		Loopback  bool   `json:"loopback"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("parse login/start response: %v", err)
	}
	if out.SessionID == "" || out.Port <= 0 {
		t.Fatalf("login/start response missing session_id/port: %s", rec.Body.String())
	}
	if !out.Loopback {
		t.Fatalf("the test environment should bind local loopback, got loopback=false: %s", rec.Body.String())
	}
	sess := s.Login.get(out.SessionID)
	if sess == nil {
		t.Fatal("login/start did not register a session")
	}
	return out.SessionID, sess.State
}

// In Docker / remote deployments the browser callback is unreachable; the user pastes the address-bar URL back into the console,
// and the gateway exchanges the code and completes enrollment — equivalent to the local callback path.
func TestLoginCallbackPasteCompletesLogin(t *testing.T) {
	u := loginUpstream(t, "pasted-key", "pasted-user")
	s, _ := newTestServer(t, u)

	sid, state := startLogin(t, s)
	cb := "http://127.0.0.1:34105/auth-callback?code=bmQ6lztT61GCm9ED_bcN&state=" + state
	rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/callback should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("should return status=ok: %s", rec.Body.String())
	}

	var acct *deepai.Account
	for _, a := range s.Store.Accounts() {
		if a.APIKey == "pasted-key" {
			acct = a
			break
		}
	}
	if acct == nil {
		t.Fatal("the pasted-callback account was not enrolled")
	}
	if acct.Source != "oauth" {
		t.Errorf("source should be oauth, got %q", acct.Source)
	}
	if strings.TrimSpace(acct.MachineID) == "" {
		t.Error("pasted-callback enrollment did not assign a separate machine fingerprint")
	}
	if s.Login.get(sid) != nil {
		t.Error("the session should be deleted after login completes")
	}
	// The enrollment probe goroutine calls Save(): wait for it to finish, otherwise TempDir cleanup reports
	// "directory not empty" (more likely with -race on CI).
	s.Pool.Wait()

	// The code is single-use: pasting the same code again must not enroll twice.
	again := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`)
	if again.Code == http.StatusOK {
		t.Fatalf("pasting twice in the same session must not succeed: %s", again.Body.String())
	}
}

// Only callbacks from "this login" are accepted: a mismatched state must be refused (prevents pasting into the wrong tab).
func TestLoginCallbackRejectsForeignState(t *testing.T) {
	u := loginUpstream(t, "k", "u")
	s, _ := newTestServer(t, u)

	sid, _ := startLogin(t, s)
	cb := "http://127.0.0.1:34105/auth-callback?code=abc&state=deadbeef"
	rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a mismatched state should return 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.Store.Accounts()) != 1 {
		t.Errorf("a refused callback must not enroll; account count = %d", len(s.Store.Accounts()))
	}
}

// Pasting only a code yields no state, so it cannot be confirmed as belonging to this login: refuse directly with a hint.
func TestLoginCallbackRejectsBareCode(t *testing.T) {
	u := loginUpstream(t, "k", "u")
	s, _ := newTestServer(t, u)

	sid, _ := startLogin(t, s)
	rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"bmQ6lztT61GCm9ED_bcN-AhOdT2GzgAdHC2iJvT-Bxc"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("pasting only a code should return 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "state") {
		t.Errorf("the error should hint at the missing state: %s", rec.Body.String())
	}
}

// Exchange failures (expired / already-used code) need a readable message and the session must end.
func TestLoginCallbackExchangeFailure(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/desktop_auth/exchange/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_code","message":"expired"}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	s, _ := newTestServer(t, u)

	sid, state := startLogin(t, s)
	cb := "http://127.0.0.1:34105/auth-callback?code=abc&state=" + state
	rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("an exchange failure should return 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "can only be exchanged once") {
		t.Errorf("should hint that the code is single-use: %s", rec.Body.String())
	}
	if s.Login.get(sid) != nil {
		t.Error("the session should be cleaned up after an exchange failure")
	}
}

// TestLoginSessionsPrunesExpiredOnGet covers session reclamation: abandoned logins must not hold a port forever.
//
// put only prunes when a new login starts; if the user abandons a login and never starts another, the session and its
// loopback listener linger forever. Every poll / open of the login page goes through get, so reclaim there.
func TestLoginSessionsPrunesExpiredOnGet(t *testing.T) {
	ls := newLoginSessions()
	old := &loginSession{ID: "old", Created: time.Now()}
	fresh := &loginSession{ID: "fresh", Created: time.Now()}
	ls.put(old)
	ls.put(fresh)

	// After put, age old artificially to simulate "left unattended for a while".
	ls.mu.Lock()
	old.Created = time.Now().Add(-2 * loginTTL)
	ls.mu.Unlock()

	// The requested session is returned as-is even when expired: callers use it to distinguish expired from 404.
	if got := ls.get("old"); got == nil {
		t.Fatal("the requested expired session should still be returned (the caller decides expired)")
	}
	ls.mu.Lock()
	_, keptOld := ls.m["old"]
	ls.mu.Unlock()
	if !keptOld {
		t.Fatal("the requested session must not be deleted inside get")
	}

	// Request a different id: old is now a "sibling session" and should be reclaimed; fresh is unaffected.
	if got := ls.get("fresh"); got == nil {
		t.Fatal("an unexpired session must not be reclaimed")
	}
	ls.mu.Lock()
	_, stillOld := ls.m["old"]
	_, keptFresh := ls.m["fresh"]
	ls.mu.Unlock()
	if stillOld {
		t.Fatal("the expired sibling session should be reclaimed by get")
	}
	if !keptFresh {
		t.Fatal("fresh must not be reclaimed")
	}
}

// Since desktop 0.3.45, login uses PKCE: the authorize URL must carry an S256 challenge,
// and the exchange must send back the paired code_verifier.
func TestLoginPKCECarriedThrough(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/desktop_auth/exchange/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"api_key":"pkce-key","username":"pkce-user","is_pro":false}`)
		case strings.HasSuffix(r.URL.Path, "/theos"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"200","granted":"200","lane_version":7}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	s, _ := newTestServer(t, u)

	sid, state := startLogin(t, s)
	sess := s.Login.get(sid)
	if sess == nil {
		t.Fatal("login/start did not register a session")
	}
	if sess.Verifier == "" || sess.Challenge == "" {
		t.Fatalf("the session should carry the PKCE pair, got verifier=%q challenge=%q", sess.Verifier, sess.Challenge)
	}
	if got := deepai.PKCEChallenge(sess.Verifier); got != sess.Challenge {
		t.Fatalf("challenge and verifier do not pair: %q vs %q", got, sess.Challenge)
	}

	// The /login/open redirect target (Location) must carry the challenge and S256.
	rec := do(t, s, http.MethodGet, "/login/open?id="+sid, "", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("login/open should return 302, got %d: %s", rec.Code, rec.Body.String())
	}
	loc, err := neturl.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if got := loc.Query().Get(deepai.PKCEParamChallenge); got != sess.Challenge {
		t.Fatalf("authorize URL %s = %q, want %q", deepai.PKCEParamChallenge, got, sess.Challenge)
	}
	if got := loc.Query().Get(deepai.PKCEMethodParam); got != deepai.PKCEMethodS256 {
		t.Fatalf("authorize URL %s = %q, want S256", deepai.PKCEMethodParam, got)
	}

	cb := "http://127.0.0.1:34105/auth-callback?code=pkce-code&state=" + state
	if rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("login/callback should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotVerifier := exchangeVerifier(t, u); gotVerifier != sess.Verifier {
		t.Fatalf("the exchange request's %s = %q, want the session verifier %q",
			deepai.PKCEParamVerifier, gotVerifier, sess.Verifier)
	}
	s.Pool.Wait()
}

// exchangeVerifier extracts the code_verifier carried by the exchange request from the fake upstream's recorded requests.
func exchangeVerifier(t *testing.T, u *upstream) string {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := len(u.requests) - 1; i >= 0; i-- {
		req := u.requests[i]
		if !strings.HasSuffix(req.Path, "/desktop_auth/exchange/") {
			continue
		}
		got, _ := req.Payload[deepai.PKCEParamVerifier].(string)
		return got
	}
	t.Fatal("the upstream never received an exchange request")
	return ""
}

// With AUTODEEP_LOGIN_PKCE=0, PKCE is not sent (the escape hatch if the upstream changes PKCE semantics incompatibly).
func TestLoginPKCEDisabledByEnv(t *testing.T) {
	t.Setenv(LoginPKCEEnv, "0")
	u := loginUpstream(t, "legacy-key", "legacy-user")
	s, _ := newTestServer(t, u)

	sid, state := startLogin(t, s)
	sess := s.Login.get(sid)
	if sess == nil {
		t.Fatal("login/start did not register a session")
	}
	if sess.Verifier != "" || sess.Challenge != "" {
		t.Fatalf("with PKCE disabled, no verifier/challenge should be generated, got %q / %q", sess.Verifier, sess.Challenge)
	}

	rec := do(t, s, http.MethodGet, "/login/open?id="+sid, "", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("login/open should return 302, got %d", rec.Code)
	}
	loc, err := neturl.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if loc.Query().Has(deepai.PKCEParamChallenge) {
		t.Fatalf("with PKCE disabled, no challenge should be sent: %s", loc.RawQuery)
	}

	cb := "http://127.0.0.1:34105/auth-callback?code=legacy-code&state=" + state
	if rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("login/callback should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	s.Pool.Wait()
}

// When the upstream origin is the backup production domain api2.deepai.org, /login/open must pin the browser login page
// to api.deepai.org, with isSafeLoginURL allowing that legitimate redirect while still refusing other domains.
func TestLoginOpenPinsAPI2ToDefaultOrigin(t *testing.T) {
	u := loginUpstream(t, "k", "u")
	s, _ := newTestServer(t, u)
	s.Up.Origin = deepai.AlternateOrigin

	sid, _ := startLogin(t, s)
	rec := do(t, s, http.MethodGet, "/login/open?id="+sid, "", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("/login/open with the api2 upstream should return 302, got %d: %s", rec.Code, rec.Body.String())
	}
	loc, err := neturl.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if loc.Scheme != "https" || !strings.EqualFold(loc.Host, "api.deepai.org") {
		t.Fatalf("the login redirect under api2 should pin to https://api.deepai.org, got %s", loc.String())
	}

	if !isSafeLoginURL("https://api.deepai.org/deepai_code/desktop_auth/?state=x", deepai.AlternateOrigin) {
		t.Fatal("the api2 origin should allow the pinned api.deepai.org login URL")
	}
	if isSafeLoginURL("https://api2.deepai.org/deepai_code/desktop_auth/?state=x", deepai.AlternateOrigin) {
		t.Fatal("the api2 origin must not allow the unpinned api2.deepai.org login URL")
	}
	if isSafeLoginURL("https://evil.example/deepai_code/desktop_auth/?state=x", deepai.AlternateOrigin) {
		t.Fatal("third-party domains must be refused by isSafeLoginURL")
	}
}

// With PKCE enabled and the upstream offering /desktop_auth/exchange/v2/, the exchange should hit the v2 path directly.
func TestLoginPKCEUsesExchangeV2(t *testing.T) {
	var gotV2 bool
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/desktop_auth/exchange/v2/"):
			gotV2 = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"api_key":"pkce-v2-key","username":"pkce-v2-user","is_pro":false}`)
		case strings.HasSuffix(r.URL.Path, "/theos"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"200","granted":"200","lane_version":8}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	s, _ := newTestServer(t, u)

	sid, state := startLogin(t, s)
	sess := s.Login.get(sid)
	cb := "http://127.0.0.1:34105/auth-callback?code=pkce-v2-code&state=" + state
	rec := do(t, s, http.MethodPost, "/admin/api/login/callback", "",
		`{"session_id":"`+sid+`","callback":"`+cb+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/callback should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !gotV2 {
		t.Fatal("the PKCE exchange should hit /desktop_auth/exchange/v2/")
	}
	u.mu.Lock()
	var found bool
	for _, req := range u.requests {
		if strings.HasSuffix(req.Path, "/desktop_auth/exchange/v2/") {
			if v, _ := req.Payload[deepai.PKCEParamVerifier].(string); v == sess.Verifier {
				found = true
			}
		}
	}
	u.mu.Unlock()
	if !found {
		t.Fatal("the v2 exchange request did not carry the paired code_verifier")
	}
	s.Pool.Wait()
}
