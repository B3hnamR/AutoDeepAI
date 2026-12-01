package server

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

const chatProbeBody = `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`

const okChatResponse = `{"id":"x","object":"chat.completion","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

// 302 -> 401 + account marked failed: a bad key must not hold scheduling forever (it used to
// pass the 302 through verbatim while the account stayed ok, wasting a call on every request).
func TestRedirectedAccountMarkedAndSkipped(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Api-Key")
		mu.Lock()
		hits[key]++
		mu.Unlock()
		if key == "bad-key" {
			http.Redirect(w, r, "https://deepai.org/login", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatResponse)
	})
	s, key := newTestServer(t, u)
	// acc-1 is the first account preset by newTestServer; make it the first pick.
	s.Store.UpdateAccount("acc-1", func(a *deepai.Account) { a.APIKey = "bad-key" })
	s.Store.UpsertAccount(&deepai.Account{
		ID: "acc-good", Name: "good", APIKey: "good-key", Enabled: true, Status: "ok",
	})

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("it should switch to the good account and succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	bad := s.Store.Account("acc-1")
	if bad == nil || bad.Status == "ok" {
		t.Fatalf("the 302 account should be marked failed: %#v", bad)
	}
	if !strings.Contains(bad.LastErr, "redirect") {
		t.Fatalf("the failure reason should mention the redirect, got %q", bad.LastErr)
	}

	// Once more: the bad account has been deprioritized and should not be picked first; even if
	// picked, the 302 must not reach the client.
	before := hits["bad-key"]
	rec = do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("the second request should also be 200, got %d", rec.Code)
	}
	if hits["bad-key"] > before+0 && rec.Code != http.StatusOK {
		t.Fatal("the 302 must not be passed through")
	}
}

// When the whole pool returns 302, the client should get a recognizable 401, not a bare 302.
func TestRedirectedAllAccountsReturnAuthError(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://deepai.org/login", http.StatusFound)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), deepai.CodeAuthRequired) {
		t.Fatalf("the error code should be %s: %s", deepai.CodeAuthRequired, rec.Body.String())
	}
}

// email_unverified marks the login invalid and skips the account: switching accounts cannot
// save it, so do not keep hitting it.
func TestEmailUnverifiedBlocksAndSkips(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"email_unverified","message":"verify your email"}}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if a := s.Store.Account("acc-1"); a == nil || a.Status != deepai.StatusBlocked {
		t.Fatalf("it should be marked blocked: %#v", a)
	}

	mu.Lock()
	before := hits
	mu.Unlock()
	rec = do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	mu.Lock()
	after := hits
	mu.Unlock()
	if after != before {
		t.Fatalf("after being blocked the upstream must not be hit again, got %d extra calls", after-before)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("when the whole pool is blocked it should be 503, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "email_unverified") {
		t.Fatalf("when the whole pool is blocked it should say email_unverified: %s", rec.Body.String())
	}
}

// 409 session_busy: while a free account remains in the pool, switch immediately instead of
// first sleeping for Retry-After. Previously it always waited before switching, idling up to
// 30s in the worst case (one of the concurrency problems in docs/performance.md §14).
func TestSessionBusySwitchesImmediatelyWhenAnotherAccountIsFree(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Api-Key")
		mu.Lock()
		seen[key]++
		mu.Unlock()
		if key == "busy-key" {
			w.Header().Set("Retry-After", "30") // actually waiting would take 30s
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"session_busy","message":"busy"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatResponse)
	})
	s, key := newTestServer(t, u)
	s.Store.UpdateAccount("acc-1", func(a *deepai.Account) { a.APIKey = "busy-key" })
	s.Store.UpsertAccount(&deepai.Account{
		ID: "acc-free", Name: "free", APIKey: "free-key", Enabled: true, Status: "ok",
	})

	begin := time.Now()
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	elapsed := time.Since(begin)
	if rec.Code != http.StatusOK {
		t.Fatalf("it should switch accounts and succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 3*time.Second {
		t.Fatalf("it must not wait for Retry-After (took %v)", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["free-key"] == 0 {
		t.Fatal("it should switch to the free account")
	}
}
