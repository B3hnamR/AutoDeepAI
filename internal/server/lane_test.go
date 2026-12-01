package server

import (
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// 426 -> borrow an account's credentials to probe /models for the new lane -> switch lanes and
// retry successfully, persisting the result.
func TestLaneUnsupportedRefreshesAndRetries(t *testing.T) {
	var mu sync.Mutex
	var chatLanes []string
	// The upstream only accepts 9 (the next step above the compile-time lane 8), simulating
	// "raise the lane first, ship the client later".
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		lane := r.Header.Get("X-DeepAI-Code-Theos")
		mu.Lock()
		chatLanes = append(chatLanes, lane)
		mu.Unlock()
		if lane != "9" {
			w.WriteHeader(http.StatusUpgradeRequired)
			_, _ = io.WriteString(w, `{"error":{"code":"lane_version_unsupported","message":"old build"}}`)
			return
		}
		if r.URL.Path == "/deepai_code/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"id":"glm-5.3-flash","name":"GLM","reasoning":true,`+
				`"input":["text"],"contextWindow":1000,"maxTokens":100}],"default":"glm-5.3-flash"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatResponse)
	})
	s, key := newTestServer(t, u)

	if got := s.CurrentLane(); got == "9" {
		t.Fatalf("the initial lane should not be 9: %q", got)
	}
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("the request should succeed after switching lanes, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.CurrentLane() != "9" {
		t.Fatalf("the probed lane should take effect, got %q", s.CurrentLane())
	}
	if got := s.Store.Settings().Lane; got != "9" {
		t.Fatalf("the lane should be persisted, got %q", got)
	}
	if got := s.Store.Settings().LaneBuild; got != deepai.LaneVersion {
		t.Fatalf("LaneBuild should record this build, got %q", got)
	}

	// The second request uses the new lane directly without triggering a probe.
	mu.Lock()
	before := len(chatLanes)
	mu.Unlock()
	rec = do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("the second request should be 200, got %d", rec.Code)
	}
	mu.Lock()
	added := chatLanes[before:]
	mu.Unlock()
	if len(added) != 1 || added[0] != "9" {
		t.Fatalf("the second request should use only the new lane once, got %v", added)
	}
}

// When the state file still holds an old lane probed by the previous version, an upgrade should
// use the new compile-time lane directly instead of waiting for a 426 to switch.
func TestNewPrefersNewerCompiledLane(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.UpdateSettings(func(s *store.Settings) { s.Lane = "6" })
	if err := st.Save(); err != nil {
		t.Fatalf("save state: %v", err)
	}

	s := New(st)
	if got := s.CurrentLane(); got != deepai.LaneVersion {
		t.Fatalf("lane = %q, want the compile-time default %q", got, deepai.LaneVersion)
	}
	if got := s.Up.Lane(); got != deepai.LaneVersion {
		t.Fatalf("client lane = %q, want %q", got, deepai.LaneVersion)
	}
}

// When the probed value was verified by the current build, trust it even if it is older than
// the compile-time default: the upstream may only have the old lane left, and keep sending the
// compile value would just produce endless 426s.
func TestNewTrustsLowerLaneVerifiedByThisBuild(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.UpdateSettings(func(s *store.Settings) {
		s.Lane = "6"
		s.LaneBuild = deepai.LaneVersion
	})
	if err := st.Save(); err != nil {
		t.Fatalf("save state: %v", err)
	}

	s := New(st)
	if got := s.CurrentLane(); got != "6" {
		t.Fatalf("lane = %q, want the 6 verified by this build", got)
	}
	if got := s.Up.Lane(); got != "6" {
		t.Fatalf("client lane = %q, want 6", got)
	}
}

// When the probed value comes from an older build (LaneBuild mismatch), it must not override
// the compile-time value from the upgrade.
func TestNewPrefersCompiledOverProbeFromOlderBuild(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.UpdateSettings(func(s *store.Settings) {
		s.Lane = "6"
		s.LaneBuild = "6" // the compile-time lane when this state was written
	})
	if err := st.Save(); err != nil {
		t.Fatalf("save state: %v", err)
	}

	if got := New(st).CurrentLane(); got != deepai.LaneVersion {
		t.Fatalf("lane = %q, want the post-upgrade compile-time value %q", got, deepai.LaneVersion)
	}
}

// When the probed lane is newer than the compile-time default, the probe result still wins
// (the case where the upstream raises its lane first).
func TestNewKeepsNewerProbedLane(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.UpdateSettings(func(s *store.Settings) { s.Lane = "9" })
	if err := st.Save(); err != nil {
		t.Fatalf("save state: %v", err)
	}

	if got := New(st).CurrentLane(); got != "9" {
		t.Fatalf("lane = %q, want the probed 9 kept", got)
	}
}

// A hand-entered non-numeric lane must not wedge the gateway: fall back to the compile-time default.
func TestNewerLaneFallsBackOnGarbage(t *testing.T) {
	if got := newerLane("  "); got != deepai.LaneVersion {
		t.Fatalf("empty value = %q, want %q", got, deepai.LaneVersion)
	}
	if got := newerLane("latest"); got != deepai.LaneVersion {
		t.Fatalf("non-numeric value = %q, want %q", got, deepai.LaneVersion)
	}
}
