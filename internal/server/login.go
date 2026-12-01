package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"autodeepai/internal/core/credimport"
	"autodeepai/internal/platform/configenv"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/platform/machine"
	"autodeepai/internal/upstream/deepai"
)

// Browser login (RFC 8252 loopback callback), identical to the desktop client:
//
//	GET  https://api.deepai.org/deepai_code/desktop_auth/?state=…&port=…
//	  -> after the browser completes login it calls back http://127.0.0.1:<port>/auth-callback?code=...&state=...
//	POST https://api.deepai.org/deepai_code/desktop_auth/exchange/  {"code": …}
//	  → {api_key, username, is_pro}
const loginTTL = 10 * time.Minute

// LoginPKCEEnv controls whether browser login carries PKCE (enabled by default).
//
// Desktop login switched to PKCE (S256) on 2026-11-22 (client 0.3.45); the upstream treats the challenge as
// "optional but validated": omitting it still returns 200, while a malformed challenge returns 400 `Invalid sign-in proof.`. It is sent by default to match the desktop client; if a future upstream change makes PKCE semantics
// incompatible with this implementation (exchange starts returning 400/401), setting it to 0 reverts to the old shape without code changes.
const LoginPKCEEnv = "AUTODEEP_LOGIN_PKCE"

// loginPKCEEnabled reports whether PKCE is enabled for this login.
func loginPKCEEnabled() bool { return configenv.Bool(LoginPKCEEnv, true) }

type loginResult struct {
	Creds *deepai.Credentials
	Err   string
}

type loginSession struct {
	ID      string
	State   string
	Port    int
	Created time.Time
	srv     *http.Server
	// Verifier / Challenge are this session's PKCE pair (both empty when PKCE is disabled).
	//
	// Challenge goes only to the upstream (in the authorize URL); Verifier is only sent back at exchange time:
	// both must be present together or empty together; never send just one.
	Verifier  string
	Challenge string

	mu         sync.Mutex
	result     *loginResult
	exchanging bool // some path is already exchanging the code for a key (loopback callback and pasted callback URL are mutually exclusive)
	consumed   bool // already enrolled and finalized; only one of poll / paste may finalize
}

// setResult records the exchange result; an existing result is not overwritten (first wins).
func (s *loginSession) setResult(r *loginResult) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.result != nil {
		return false
	}
	s.result = r
	return true
}

// snapshotResult returns the current result (nil means still waiting).
func (s *loginSession) snapshotResult() *loginResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

// beginExchange claims the single slot for "exchange code for key".
//
// The loopback callback and the pasted callback URL are two parallel entry points, but the same code can be exchanged only once (the upstream rejects the second with 400/401). Exchange is serialized here; whoever claims first does the exchange.
func (s *loginSession) beginExchange() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.consumed || s.exchanging || s.result != nil {
		return false
	}
	s.exchanging = true
	return true
}

// claim finalizes: returns this result and marks the session consumed (repeat calls return nil).
func (s *loginSession) claim() *loginResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.consumed {
		return nil
	}
	s.consumed = true
	return s.result
}

type loginSessions struct {
	mu sync.Mutex
	m  map[string]*loginSession
}

func newLoginSessions() *loginSessions { return &loginSessions{m: map[string]*loginSession{}} }

func (ls *loginSessions) put(s *loginSession) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	for k, v := range ls.m {
		if time.Since(v.Created) > loginTTL {
			delete(ls.m, k)
			go shutdownLoginServer(v.srv)
		}
	}
	ls.m[s.ID] = s
}

func (ls *loginSessions) get(id string) *loginSession {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	// Reclaim stale sibling sessions (along with their loopback listeners) while here.
	//
	//
	// Cleaning only in put is not enough: the path "start login -> user gives up -> never starts again" would leave sessions and listeners alive forever (one port each). Every poll / open on the login page reaches here,
	// acting as a low-frequency janitor, so no extra background goroutine is needed.
	//
	//
	// The requested session is returned as-is even when expired: callers must distinguish "expired" (429/200+expired) from "missing" (404), so it must not be swallowed into nil here.
	for k, v := range ls.m {
		if k == id {
			continue
		}
		if time.Since(v.Created) > loginTTL {
			delete(ls.m, k)
			go shutdownLoginServer(v.srv)
		}
	}
	return ls.m[id]
}

func (ls *loginSessions) remove(id string) *loginSession {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	s := ls.m[id]
	delete(ls.m, id)
	return s
}

func (ls *loginSessions) closeAll() {
	if ls == nil {
		return
	}
	ls.mu.Lock()
	servers := make([]*http.Server, 0, len(ls.m))
	for id, s := range ls.m {
		if s.srv != nil {
			servers = append(servers, s.srv)
		}
		delete(ls.m, id)
	}
	ls.mu.Unlock()
	for _, srv := range servers {
		shutdownLoginServer(srv)
	}
}

func shutdownLoginServer(srv *http.Server) {
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// handleLoginStart starts one browser login and returns a URL to open.
func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}

	id := deepai.RandomHex(16)
	state := deepai.RandomToken(32)
	session := &loginSession{ID: id, State: state, Created: time.Now()}
	if loginPKCEEnabled() {
		//
		// Desktop 0.3.45+ logs in with PKCE (S256); when randomness is unavailable, prefer sending nothing over sending a mismatched pair.
		if verifier, challenge, err := deepai.NewPKCE(); err == nil {
			session.Verifier, session.Challenge = verifier, challenge
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/auth-callback", func(cw http.ResponseWriter, cr *http.Request) {
		code := cr.URL.Query().Get("code")
		if cr.Method != http.MethodGet || code == "" || len(code) > 4096 ||
			cr.URL.Query().Get("state") != state || !secureEqual(cr.URL.Query().Get("state"), state) {
			cw.WriteHeader(http.StatusBadRequest)
			_, _ = cw.Write([]byte("Invalid sign-in callback."))
			return
		}
		// The user may have already pasted the same callback in the console; whoever exchanges first wins.
		if !session.beginExchange() {
			cw.WriteHeader(http.StatusConflict)
			_, _ = cw.Write([]byte("This sign-in link was already used."))
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		creds, err := s.Up.ExchangeCode(ctx, code, session.Verifier)
		cancel()
		if err != nil {
			s.finishLogin(session, nil, err)
			cw.WriteHeader(http.StatusBadGateway)
			_, _ = cw.Write([]byte("Sign-in failed. Return to the console and try again."))
			return
		}
		s.finishLogin(session, creds, nil)
		cw.Header().Set("Content-Type", "text/html; charset=utf-8")
		cw.Header().Set("Cache-Control", "no-store")
		_, _ = cw.Write([]byte("<h2>Signed in to DeepAI Code</h2><p>You can close this tab and return to the console.</p>"))
	})

	//
	// The loopback callback is only the "auto-collect" path; when the loopback cannot be bound (typically in Docker, where 127.0.0.1 belongs to the container and the host browser cannot open it), the flow must not break, so fall back to pasting the callback URL.
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err != nil {
		session.Port = fallbackLoginPort()
	} else {
		session.Port = ln.Addr().(*net.TCPAddr).Port
		session.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = session.srv.Serve(ln) }()
	}
	s.Login.put(session)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"open_url":   "/login/open?id=" + url.QueryEscape(id),
		"port":       session.Port,
		"loopback":   session.srv != nil,
		"expires_in": int(loginTTL.Seconds()),
	})
}

// fallbackLoginPort gives the upstream a "plausible" port when the local loopback cannot be bound.
//
// The upstream only embeds this value into http://127.0.0.1:<port>/auth-callback; when the callback cannot open, the browser address bar still holds the full URL (with code and state), which is exactly what the paste-callback path needs.
func fallbackLoginPort() int {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 47821
	}
	return 45000 + (int(b[0])<<8|int(b[1]))%10000
}

// handleLoginOpen redirects to the upstream login page.
//
// The redirect target is rebuilt entirely server-side from the session's state/port and re-validated for scheme/host/path; request parameters are never used to build the URL.
func (s *Server) handleLoginOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only", "invalid_request_error")
		return
	}
	session := s.Login.get(strings.TrimSpace(r.URL.Query().Get("id")))
	if session == nil || session.Port == 0 {
		httpx.WriteErr(w, http.StatusNotFound, "login session does not exist or has expired", "invalid_request_error")
		return
	}
	if time.Since(session.Created) > loginTTL {
		s.Login.remove(session.ID)
		shutdownLoginServer(session.srv)
		httpx.WriteErr(w, http.StatusGone, "login session expired", "invalid_request_error")
		return
	}
	target := s.Up.SignInURL(session.State, session.Port, session.Challenge)
	if !isSafeLoginURL(target, s.Up.Origin) {
		httpx.WriteErr(w, http.StatusInternalServerError, "login URL validation failed", "server_error")
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

// isSafeLoginURL checks whether the login redirect target lands on an allowed upstream sign-in origin.
//
// When the upstream origin is the production fallback domain (api2.deepai.org), SignInURL pins to api.deepai.org per desktop 0.3.50+ rules; the same SignInOrigin is used here so legitimate redirects are not wrongly rejected.
func isSafeLoginURL(raw, origin string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	o, err := url.Parse(deepai.SignInOrigin(origin))
	if err != nil {
		return false
	}
	if u.Scheme != o.Scheme || !strings.EqualFold(u.Host, o.Host) {
		return false
	}
	return u.Path == "/deepai_code/desktop_auth/" || u.Path == "/deepai_code/desktop_auth"
}

// handleLoginPoll polls the browser login result.
func (s *Server) handleLoginPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	if !httpx.DecodeOptionalJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.SessionID) == "" {
		httpx.WriteErr(w, http.StatusBadRequest, "missing session_id", "invalid_request_error")
		return
	}

	session := s.Login.get(body.SessionID)
	if session == nil {
		httpx.WriteErr(w, http.StatusNotFound, "login session does not exist or has expired", "invalid_request_error")
		return
	}
	if time.Since(session.Created) > loginTTL {
		s.Login.remove(body.SessionID)
		shutdownLoginServer(session.srv)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "expired"})
		return
	}

	result := session.snapshotResult()
	if result == nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "pending"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, s.completeLogin(session))
}

// handleLoginCallback completes login using the "pasted callback URL".
//
// In Docker / remote deployments, the upstream sends the browser to http://127.0.0.1:<port>/auth-callback?code=...
// where that 127.0.0.1 is the host's own loopback while the listener is inside the container (on a random session port that even -p cannot map to the container's loopback), so the page can never open. But the code/state in the address bar are valid:
// this endpoint exchanges the code for a key and enrolls on the user's behalf, equivalent to the loopback callback.
func (s *Server) handleLoginCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
		Callback  string `json:"callback"`
		Code      string `json:"code"`
		State     string `json:"state"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "request body is not valid JSON", "invalid_request_error")
		return
	}
	session := s.Login.get(strings.TrimSpace(body.SessionID))
	if session == nil {
		httpx.WriteErr(w, http.StatusNotFound, "login session does not exist, has ended, or has expired (the same code can only be exchanged once)", "invalid_request_error")
		return
	}
	if time.Since(session.Created) > loginTTL {
		s.Login.remove(session.ID)
		shutdownLoginServer(session.srv)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "expired"})
		return
	}

	code, state, err := parseLoginCallback(body.Callback, body.Code, body.State)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if !secureEqual(state, session.State) {
		httpx.WriteErr(w, http.StatusBadRequest, "the callback's state does not match this login: make sure you pasted the address-bar URL of this login", "invalid_request_error")
		return
	}
	if !session.beginExchange() {
		httpx.WriteErr(w, http.StatusConflict, "this login was already processed (the same code can only be exchanged once); start a new login", "invalid_request_error")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	creds, xerr := s.Up.ExchangeCode(ctx, code, session.Verifier)
	cancel()
	if xerr != nil {
		s.finishLogin(session, nil, xerr)
		_ = s.completeLogin(session) // finalize: remove the session and close the loopback listener
		status, msg := loginExchangeError(xerr)
		httpx.WriteErr(w, status, msg, "invalid_request_error")
		return
	}
	s.finishLogin(session, creds, nil)
	httpx.WriteJSON(w, http.StatusOK, s.completeLogin(session))
}

// loginExchangeError translates an upstream exchange failure into a message the console can show directly.
func loginExchangeError(err error) (int, string) {
	var he *deepai.HTTPError
	if errors.As(err, &he) {
		switch {
		case he.Status == http.StatusBadRequest, he.Status == http.StatusUnauthorized,
			he.Status == http.StatusForbidden:
			return http.StatusBadRequest, "this callback was already used or has expired (the code can only be exchanged once); start a new login"
		case he.Status == http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "too many login attempts; try again later"
		}
	}
	return http.StatusBadGateway, "exchange failed: " + errString(err)
}

// parseLoginCallback extracts the code and state from "pasted content".
//
// It accepts two forms: a full callback URL (copied straight from the address bar) and a bare query string (only the part after ? copied).
// Pasting only the code is rejected: without the state there is no way to confirm it belongs to this login.
func parseLoginCallback(callback, code, state string) (string, string, error) {
	code, state = strings.TrimSpace(code), strings.TrimSpace(state)
	raw := strings.TrimSpace(callback)
	if raw != "" {
		c, st, ok := splitCallbackQuery(raw)
		if !ok {
			return "", "", errors.New("could not parse the code from the pasted content: paste the full http://127.0.0.1:.../auth-callback?code=...&state=... link from the address bar")
		}
		code, state = c, st
	}
	if code == "" || len(code) > 4096 {
		return "", "", errors.New("missing code: paste the full callback URL")
	}
	if state == "" {
		return "", "", errors.New("the callback has no state: paste the full callback URL, not just the code")
	}
	return code, state, nil
}

// splitCallbackQuery handles both pasted forms: a full URL and a bare query string.
func splitCallbackQuery(raw string) (string, string, bool) {
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", "", false
		}
		q := u.Query()
		return q.Get("code"), q.Get("state"), q.Get("code") != ""
	case strings.Contains(raw, "="):
		q, err := url.ParseQuery(strings.TrimPrefix(raw, "?"))
		if err != nil {
			return "", "", false
		}
		return q.Get("code"), q.Get("state"), q.Get("code") != ""
	}
	return "", "", false
}

// completeLogin finalizes a login whose credentials were exchanged: enroll + probe + close the session.
//
// Polling, the loopback callback, and the pasted callback URL all drive it; claim guarantees the same session enrolls only once (otherwise two concurrent entry points would write the same account twice and probe twice).
func (s *Server) completeLogin(session *loginSession) map[string]any {
	result := session.claim()
	if result == nil {
		return map[string]any{"status": "pending"}
	}
	// Success or failure, the session ends here: the code is single-use and the listening port should not stay open.
	s.Login.remove(session.ID)
	shutdownLoginServer(session.srv)

	if result.Err != "" || result.Creds == nil {
		return map[string]any{"status": "error", "error": result.Err}
	}
	acct, err := credimport.AccountFromCredentials(result.Creds, "oauth")
	if err != nil {
		return map[string]any{"status": "error", "error": err.Error()}
	}
	//
	// Browser login (including Google/Apple) returns only an API key with no machine fingerprint. Reusing this machine's fingerprint would make several accounts share one daily free allowance, with only the first one actually getting it; a distinct
	// UUID is filled in at enrollment, consistent with the action=enroll rule.
	if strings.TrimSpace(acct.MachineID) == "" {
		acct.MachineID = machine.NewUUID()
	}
	//
	// Browser login is direct by default, and the daily free allowance is shared per direct IP; when a proxy pool is configured, hand out one egress round-robin so multiple accounts do not pile onto the same IP.
	// It must be written before UpsertAccount: the post-enrollment liveness check reuses it directly.
	if strings.TrimSpace(acct.Proxy) == "" {
		if pool := s.Pool.EnrollProxyPool(); pool.Len() > 0 {
			acct.Proxy = pool.Next()
		}
	}
	isNew := s.Store.UpsertAccount(acct)
	s.persist()
	s.Pool.ProbeAndSaveAsync(acct)

	return map[string]any{
		"status": "ok", "new": isNew, "id": acct.ID,
		"username": acct.Username, "is_pro": acct.IsPro,
	}
}

// finishLogin records the exchange result and wakes waiters (the first result wins).
func (s *Server) finishLogin(session *loginSession, creds *deepai.Credentials, err error) {
	session.setResult(&loginResult{Creds: creds, Err: errString(err)})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%v", err)
}
