package deepai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNewInstanceIDLayout(t *testing.T) {
	a, b := newInstanceID(), newInstanceID()
	if len(a) != 32 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("instance number = %q, want 32 lowercase hex chars", a)
	}
	if a == b {
		t.Fatal("each call should be a new instance number")
	}
}

func TestCheckInKey(t *testing.T) {
	if got := checkInKey(nil); got != "" {
		t.Fatalf("key for nil account = %q, want empty string", got)
	}
	if got := checkInKey(&Account{APIKey: "sk-a"}); got != "sk-a" {
		t.Fatalf("key = %q, want the api key itself", got)
	}
	// Other fields of the same account must not affect the key (only the API Key isolates).
	if checkInKey(&Account{ID: "x", APIKey: "sk-a"}) != checkInKey(&Account{ID: "y", APIKey: "sk-a"}) {
		t.Fatal("check-in state should be isolated by API Key")
	}
}

// TestStateForLazilyInitializes covers the fallback path for a zero-value Client (bypassing the constructor).
func TestStateForLazilyInitializes(t *testing.T) {
	c := &Client{}
	st := c.stateFor(nil)
	if st == nil {
		t.Fatal("stateFor must not return nil")
	}
	if c.checkIns == nil {
		t.Fatal("stateFor should lazily initialize the check-in store")
	}
	if c.stateFor(nil) != st {
		t.Fatal("check-in state for the same key should be reused stably")
	}

	other := c.stateFor(&Account{APIKey: "sk-other"})
	if other == st {
		t.Fatal("different accounts should not share check-in state")
	}
}

func TestMarkAckedIgnoresEmptyNonce(t *testing.T) {
	c := NewClient()
	acct := &Account{APIKey: "sk-a"}

	c.markAcked(acct, "")
	if got := c.stateFor(acct).ackedNonce; got != "" {
		t.Fatalf("empty nonce should not be recorded, got %q", got)
	}
	c.markAcked(acct, "nonce-1")
	if got := c.stateFor(acct).ackedNonce; got != "nonce-1" {
		t.Fatalf("ackedNonce = %q", got)
	}
}

func TestLockCheckInGuards(t *testing.T) {
	c := NewClient()
	acct := &Account{APIKey: "sk-lock"}

	c.lockCheckIn(nil, time.Hour) // nil account must not panic
	c.lockCheckIn(acct, 0)        // non-positive must not lock
	c.lockCheckIn(acct, -time.Minute)
	if got := c.CheckInRefusedUntil(acct); !got.IsZero() {
		t.Fatalf("invalid call should not lock, got %v", got)
	}

	c.lockCheckIn(acct, time.Hour)
	until := c.CheckInRefusedUntil(acct)
	if until.Before(time.Now().Add(59 * time.Minute)) {
		t.Fatalf("lock expiry should be 1h out, got %v", until)
	}
	// Locks are isolated per account.
	if got := c.CheckInRefusedUntil(&Account{APIKey: "sk-other"}); !got.IsZero() {
		t.Fatalf("lock leaked to another account: %v", got)
	}
}

// TestCheckInReturnsDefensiveCopy confirms mutating the return value does not pollute the cache.
func TestCheckInReturnsDefensiveCopy(t *testing.T) {
	c := NewClient()
	acct := &Account{APIKey: "sk-ci"}
	if got := c.CheckIn(acct); got != nil {
		t.Fatalf("should return nil before a challenge is obtained, got %+v", got)
	}

	c.captureCheckIn(acct, []byte(`{"check_in":{"nonce":"`+strings.Repeat("a", 32)+`","seconds":600}}`))
	got := c.CheckIn(acct)
	if got == nil || got.Seconds != 600 {
		t.Fatalf("challenge not cached: %+v", got)
	}
	got.Nonce = "mutated"
	if c.CheckIn(acct).Nonce == "mutated" {
		t.Fatal("CheckIn should return a copy")
	}
}

// TestCaptureCheckInRejectsInvalid covers silently ignoring invalid/missing check_in.
func TestCaptureCheckInRejectsInvalid(t *testing.T) {
	c := NewClient()
	acct := &Account{APIKey: "sk-bad"}
	for _, body := range []string{
		`not json`,
		`{}`,
		`{"check_in":null}`,
		`{"check_in":{"nonce":"short","seconds":600}}`,                           // wrong nonce length
		`{"check_in":{"nonce":"` + strings.Repeat("g", 32) + `","seconds":600}}`, // not hex
		`{"check_in":{"nonce":"` + strings.Repeat("a", 32) + `","seconds":0}}`,   // seconds must be positive
	} {
		c.captureCheckIn(acct, []byte(body))
		if got := c.CheckIn(acct); got != nil {
			t.Fatalf("body=%s should not cache a challenge, got %+v", body, got)
		}
	}
}

// TestEnsureCheckInSkipsWhileRefused confirms no upstream hit at all during the silent lock.
func TestEnsureCheckInSkipsWhileRefused(t *testing.T) {
	called := 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		called++
		_, _ = w.Write([]byte(`{}`))
	})
	acct := &Account{APIKey: "sk-refused"}

	c.lockCheckIn(acct, time.Hour)
	c.EnsureCheckIn(context.Background(), acct)
	if called != 0 {
		t.Fatalf("no /theos request during the silent lock, actually called %d times", called)
	}

	// After unlock (set the lock expiry into the past) one supplement should happen immediately.
	c.stateFor(acct).refusedUntil = time.Now().Add(-time.Second)
	c.EnsureCheckIn(context.Background(), acct)
	if called != 1 {
		t.Fatalf("one supplement after unlock, got %d", called)
	}

	// A second call within checkInMinInterval should be throttled.
	c.EnsureCheckIn(context.Background(), acct)
	if called != 1 {
		t.Fatalf("no repeat check-in within the throttle window, got %d", called)
	}
}

// TestEnsureCheckInNilAccount confirms a nil account returns directly (pre-inference calls must be side-effect free).
func TestEnsureCheckInNilAccount(t *testing.T) {
	called := 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		called++
	})
	c.EnsureCheckIn(context.Background(), nil)
	if called != 0 {
		t.Fatalf("nil account should not hit upstream, got %d", called)
	}
}

// TestApplyCheckInHeadersBeacon covers the heartbeat pi field and nonce echo.
func TestApplyCheckInHeadersBeacon(t *testing.T) {
	c := NewClient()
	acct := &Account{APIKey: "sk-beacon"}

	// Cold start: no nonce, no relay record -> heartbeat only, pi=0.
	req := mustReq(t, c)
	c.applyCheckInHeaders(req, acct)
	beacon := req.Header.Get(HeaderBeacon)
	if !strings.HasPrefix(beacon, "v="+AppVersion+";up=") || !strings.HasSuffix(beacon, ";pi=0") {
		t.Fatalf("beacon = %q", beacon)
	}
	if beacon != "v="+AppVersion+";up="+strconv.Itoa(UptimeSeconds())+";pi=0" {
		t.Fatalf("bad beacon format: %q", beacon)
	}
	if got := req.Header.Get(HeaderCheckIn); got != "" {
		t.Fatalf("no challenge should mean no %s, got %q", HeaderCheckIn, got)
	}

	// Challenge present + just relayed -> nonce with pi=1.
	nonce := strings.Repeat("b", 32)
	c.captureCheckIn(acct, []byte(`{"check_in":{"nonce":"`+nonce+`","seconds":600}}`))
	c.markRelay(acct)
	req = mustReq(t, c)
	c.applyCheckInHeaders(req, acct)
	if got := req.Header.Get(HeaderCheckIn); got != nonce {
		t.Fatalf("%s = %q, want %q", HeaderCheckIn, got, nonce)
	}
	if !strings.HasSuffix(req.Header.Get(HeaderBeacon), ";pi=1") {
		t.Fatalf("pi should be 1 when just relayed: %q", req.Header.Get(HeaderBeacon))
	}

	// Relay record older than the challenge TTL -> pi falls back to 0.
	c.stateFor(acct).lastRelay = time.Now().Add(-time.Hour)
	req = mustReq(t, c)
	c.applyCheckInHeaders(req, acct)
	if !strings.HasSuffix(req.Header.Get(HeaderBeacon), ";pi=0") {
		t.Fatalf("pi should be 0 after a stale relay record: %q", req.Header.Get(HeaderBeacon))
	}
}

// mustReq builds a minimal request for header checks (httptest avoids real network and handler rules).
func mustReq(t *testing.T, c *Client) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, c.ModelURL(PathTheos), nil)
	if req == nil {
		t.Fatal("failed to build request")
	}
	return req
}

func TestUptimeSecondsMonotonic(t *testing.T) {
	a := UptimeSeconds()
	if a < 0 {
		t.Fatalf("UptimeSeconds() = %d, must not be negative", a)
	}
	if b := UptimeSeconds(); b < a {
		t.Fatalf("uptime must not go backwards: %d -> %d", a, b)
	}
}
