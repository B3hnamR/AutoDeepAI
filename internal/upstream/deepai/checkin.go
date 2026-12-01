package deepai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// processStartedAt is the process start time, used for up=<seconds> in the heartbeat.
var processStartedAt = time.Now()

// checkInMinInterval is the minimum interval between two check-in attempts.
//
// The desktop client does not check in proactively before receiving check_in (it
// is triggered by account state refreshes); the gateway has no separate "state
// poll", so first check-in gets a lower bound to avoid hitting a 403 on every hot
// path request.
const checkInMinInterval = 30 * time.Second

// checkInAttemptTimeout is the **default** timeout budget for supplementary check-in:
// check-in is only context and failure does not affect inference.
//
// Measured online (2026-11-13, v0.1.3, 82 minutes) check-in blocked inference 292
// times, mean 4.8s, 53 times hitting 10s, the main source of first-byte latency. The
// budget can be lowered via Client.SetCheckInBudget (console "check-in blocking
// budget"); the default stays the same to avoid changing behavior on upgrade.
const checkInAttemptTimeout = 10 * time.Second

// CheckInRefusedLock is the silent lock duration after hitting check_in_refused.
//
// Once the day's "restart check-in" count is exhausted upstream, the 403 still
// returns a new nonce; without stopping, needAck makes EnsureCheckIn hit again every
// 30s (checkInMinInterval), becoming a self-made check-in storm. Locking for a while
// is much more restrained than "retry even after recognizing the error code". The
// upstream refusal text is "Try again tomorrow"; 6h is used here (matching the
// client's daily quota cadence), after which one more try is allowed; if still
// refused, the lock is renewed.
const CheckInRefusedLock = 6 * time.Hour

// newInstanceID generates a process-level instance number (hex of 16 random bytes, 32 chars).
func newInstanceID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(buf[:])
}

// UptimeSeconds returns the number of seconds the process has been running.
func UptimeSeconds() int { return int(time.Since(processStartedAt).Seconds()) }

type checkInState struct {
	checkIn   *CheckIn  // most recent check-in challenge issued by /theos
	noteAt    time.Time // time the challenge was obtained
	attemptAt time.Time // time of the most recent proactive check-in
	lastRelay time.Time // most recent inference relay time (heartbeat pi field)

	// ackedNonce is the nonce already echoed to upstream (diagnostics / tests).
	//
	// "Got the nonce" and "echoed the nonce" are two different things: only the
	// latter counts as a completed check-in in practice; incomplete clients get
	// switched by upstream to the stand-in model branch (docs/recon.md §5.1).
	ackedNonce string

	// ackedAt is the time of the most recent completed echo; check-in cadence is based on it.
	//
	// 2026-11-13 production incident: the old implementation judged whether a
	// supplementary check-in was needed by "latest nonce != acked nonce", but
	// upstream issues a **new** nonce on every /theos, so the condition became true
	// again after each echo, entirely bypassing the desktop's seconds/2 (default
	// 300s) cadence and effectively degrading to one per checkInMinInterval (30s),
	// adding 292 synchronous blocks online.
	ackedAt time.Time

	// refusedUntil is the silent lock for check_in_refused (zero value = not locked).
	//
	// Accounts rate-limited per day by upstream can't get the real model branch that
	// day, but inference still works; continuing to hit /theos only wastes requests
	// and may deepen risk control.
	refusedUntil time.Time
}

type checkInStore struct {
	mu sync.Mutex
	m  map[string]*checkInState
}

func newCheckInStore() *checkInStore {
	return &checkInStore{m: map[string]*checkInState{}}
}

// checkInKey distinguishes check-in state by API Key: one Client is reused by many
// accounts (bucketed by proxy only), and the check-in challenge must be isolated per account.
func checkInKey(acct *Account) string {
	if acct == nil {
		return ""
	}
	return acct.APIKey
}

func (s *checkInStore) state(key string) *checkInState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.m[key]
	if st == nil {
		st = &checkInState{}
		s.m[key] = st
	}
	return st
}

func (c *Client) stateFor(acct *Account) *checkInState {
	if c.checkIns == nil {
		c.checkIns = newCheckInStore()
	}
	return c.checkIns.state(checkInKey(acct))
}

// captureCheckIn extracts check_in from the /theos response body (present on success and refusal alike).
func (c *Client) captureCheckIn(acct *Account, body []byte) {
	var payload struct {
		CheckIn *CheckIn `json:"check_in"`
	}
	if json.Unmarshal(body, &payload) != nil || !payload.CheckIn.Valid() {
		return
	}
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	defer c.checkIns.mu.Unlock()
	cp := *payload.CheckIn
	st.checkIn = &cp
	st.noteAt = time.Now()
}

// CheckIn returns the cached check-in challenge (for tests / console diagnostics).
func (c *Client) CheckIn(acct *Account) *CheckIn {
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	defer c.checkIns.mu.Unlock()
	if st.checkIn == nil {
		return nil
	}
	cp := *st.checkIn
	return &cp
}

// markAcked records the echoed nonce and echo time (only called when /theos actually carried it).
func (c *Client) markAcked(acct *Account, nonce string) {
	if nonce == "" {
		return
	}
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	st.ackedNonce = nonce
	st.ackedAt = time.Now()
	c.checkIns.mu.Unlock()
}

// markRelay records an inference relay time; the heartbeat pi field uses it to tell "worked recently".
func (c *Client) markRelay(acct *Account) {
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	st.lastRelay = time.Now()
	c.checkIns.mu.Unlock()
}

// lockCheckIn silently locks an account's check-in (used on check_in_refused).
func (c *Client) lockCheckIn(acct *Account, d time.Duration) {
	if acct == nil || d <= 0 {
		return
	}
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	st.refusedUntil = time.Now().Add(d)
	c.checkIns.mu.Unlock()
}

// CheckInRefusedUntil returns the account's check-in silent lock expiry (zero value = not locked).
//
// For console diagnostics / tests: a locked account stops hitting /theos that day
// but inference proceeds as usual.
func (c *Client) CheckInRefusedUntil(acct *Account) time.Time {
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	defer c.checkIns.mu.Unlock()
	return st.refusedUntil
}

// applyCheckInHeaders writes the check-in nonce and heartbeat (used by /theos only).
func (c *Client) applyCheckInHeaders(req *http.Request, acct *Account) {
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	ci := st.checkIn
	relayed := st.lastRelay
	c.checkIns.mu.Unlock()

	ttl := 600
	if ci != nil && ci.Seconds > 0 {
		ttl = ci.Seconds
	}
	if ci != nil && ci.Nonce != "" {
		req.Header.Set(HeaderCheckIn, ci.Nonce)
	}
	pi := 0
	if !relayed.IsZero() && time.Since(relayed) < time.Duration(ttl)*time.Second {
		pi = 1
	}
	// Same shape as the desktop deepAIBeacon: v=<version>;up=<seconds>;pi=<0|1>.
	//
	// The desktop appends `;focus=<0|1>` only when the focus state is known
	// (deepAIBeacon omits unknown facts entirely). The gateway is a server process
	// with no window focus, so this field is not faked.
	req.Header.Set(HeaderBeacon, fmt.Sprintf("v=%s;up=%d;pi=%d", AppVersion, UptimeSeconds(), pi))
}

// CheckInOutcome is the result of one EnsureCheckIn, for the caller to record metrics / logs.
type CheckInOutcome struct {
	// Attempted reports whether /theos was actually hit this time.
	Attempted bool
	// Waited is the synchronous wait time (0 when Attempted is false).
	Waited time.Duration
	// TimedOut reports whether the wait was cut off by the budget (upstream gave no response within budget).
	TimedOut bool
	// Err is the raw /theos error (403 sign-out, timeout, etc.; callers should not reject inference on it).
	Err error
}

// checkInDueAt reports whether the account needs a supplementary check-in right now (read-only, caller holds the lock).
//
// Three rules matching the desktop: locked by check_in_refused → don't check in;
// already echoed → throttle by the seconds/2 half-life; minimum interval fallback
// (so a very long seconds doesn't get triggered back-to-back).
func checkInDueAt(st *checkInState, now time.Time) bool {
	if st == nil {
		return false
	}
	if !st.refusedUntil.IsZero() && now.Before(st.refusedUntil) {
		return false
	}
	if st.checkIn != nil && st.checkIn.Valid() && !st.ackedAt.IsZero() {
		ttl := time.Duration(st.checkIn.Seconds) * time.Second
		if now.Sub(st.ackedAt) < ttl/2 {
			return false
		}
	}
	if !st.attemptAt.IsZero() && now.Sub(st.attemptAt) < checkInMinInterval {
		return false
	}
	return true
}

// CheckInDue reports whether the account needs a supplementary check-in right now (read-only, no request).
//
// The hot path (EnsureCheckIn) and background warmup (Server.WarmCheckIns) share
// this criterion: warmup only makes the hot path see "just echoed" earlier, doesn't
// change the cadence, and doesn't cause an extra storm.
func (c *Client) CheckInDue(acct *Account) bool {
	if acct == nil {
		return false
	}
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	defer c.checkIns.mu.Unlock()
	return checkInDueAt(st, time.Now())
}

// EnsureCheckIn does a supplementary check-in before inference (corresponds to the desktop ensureCheckedIn).
//
// Cadence matches the desktop: based on the "last echo completed" time, upstream is
// left alone within seconds/2 (default 300s); if never echoed (cold start / new
// account) it does one immediately and uses attemptAt to enforce the minimum
// interval. Any failure does not block inference: check-in is a side condition, not admission.
func (c *Client) EnsureCheckIn(ctx context.Context, acct *Account) CheckInOutcome {
	return c.EnsureCheckInWithin(ctx, acct, c.checkInBudget())
}

// EnsureCheckInWithin is the same as EnsureCheckIn but with an explicit budget.
//
// The two callers want opposite budgets:
//   - Hot path (before inference) wants it short: past the budget, release inference
//     with the old nonce (default 10s, tunable to 2.5s);
//   - Background warmup (WarmCheckIns) can be long: it is on no request's critical
//     path, and giving the full 10s is more likely to actually echo the nonce
//     successfully (online residential proxy p95 is about 5s).
func (c *Client) EnsureCheckInWithin(ctx context.Context, acct *Account, budget time.Duration) CheckInOutcome {
	var out CheckInOutcome
	if acct == nil {
		return out
	}
	st := c.stateFor(acct)
	now := time.Now()
	c.checkIns.mu.Lock()
	due := checkInDueAt(st, now)
	if due {
		st.attemptAt = now
	}
	c.checkIns.mu.Unlock()
	if !due {
		return out
	}

	out.Attempted = true
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// The result (including 403) doesn't affect inference; the challenge was already taken in captureCheckIn.
	_, out.Err = c.Theos(cctx, acct)
	out.Waited = time.Since(start)
	out.TimedOut = errors.Is(out.Err, context.DeadlineExceeded)
	return out
}

// checkInBudget returns the wait budget for synchronous check-in.
//
// Priority: Runtime pulled value → instance value (SetCheckInBudget) → default 10s.
func (c *Client) checkInBudget() time.Duration {
	if c.Runtime != nil {
		if d := c.Runtime().CheckInBudget; d > 0 {
			return d
		}
	}
	if c.CheckInBudget > 0 {
		return c.CheckInBudget
	}
	return checkInAttemptTimeout
}

// SetCheckInBudget sets the wait budget for synchronous check-in before inference (<=0 uses the default 10s).
//
// Lowering it doesn't make check-in fail: past the budget, inference is released with
// the old nonce and the next round continues to supplement.
func (c *Client) SetCheckInBudget(d time.Duration) {
	if d < 0 {
		d = 0
	}
	c.CheckInBudget = d
}
