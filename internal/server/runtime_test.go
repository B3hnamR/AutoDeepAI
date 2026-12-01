package server

import (
	"testing"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// TestRuntimeConfigIsPulled pins "cached clients see new settings immediately after a change".
//
// This preserves the behavior of the push-to-pull migration: previously applyRuntimeSettings had to
// walk every client Set and clientFor had to patch new clients again; now clients
// fetch per request, so Server.runtimeConfig only needs to read from settings. This test uses the
// proxy client cached by clientFor directly, avoiding testing only s.Up.
func TestRuntimeConfigIsPulled(t *testing.T) {
	s, _ := newTestServer(t, nil)

	// Create an account with a proxy: clientFor caches a dedicated client for it.
	acct := &deepai.Account{ID: "proxy-acc", APIKey: "sk-p", Proxy: "http://127.0.0.1:9"}
	c := s.clientFor(acct)
	if c == nil {
		t.Fatal("clientFor returned nil")
	}
	if c.Runtime == nil {
		t.Fatal("proxy client should carry a Runtime source (otherwise still push-style; a missed update desyncs)")
	}

	s.Store.UpdateSettings(func(st *store.Settings) { st.CheckinBlockMS = 1234 })
	if got := c.Runtime().CheckInBudget; got != 1234*time.Millisecond {
		t.Fatalf("checkin budget = %v, expected 1.234s (pull-style should take effect immediately)", got)
	}

	// Lane: CurrentLane trusts the probed value unconditionally only when LaneBuild matches the compile-time version.
	s.Store.UpdateSettings(func(st *store.Settings) {
		st.Lane = "6"
		st.LaneBuild = deepai.LaneVersion
	})
	if got := c.Runtime().Lane; got != "6" {
		t.Fatalf("lane = %q, expected 6 (pull-style should take effect immediately)", got)
	}

	// The direct client and the proxy client must see the same values.
	if got := s.Up.Runtime().Lane; got != "6" {
		t.Fatalf("direct client lane = %q, expected to match the proxy client", got)
	}
}
