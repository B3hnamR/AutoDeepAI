package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestParseSemver covers parsing edges: v prefix, prerelease suffix, non-canonical values.
func TestParseSemver(t *testing.T) {
	cases := []struct {
		in   string
		want [3]int
		ok   bool
	}{
		{"v0.1.0", [3]int{0, 1, 0}, true},
		{"1.2.3", [3]int{1, 2, 3}, true},
		{"v1.2", [3]int{1, 2, 0}, true},
		{"v1.2.3-rc1", [3]int{1, 2, 3}, true},
		{"v1.2.3+build.7", [3]int{1, 2, 3}, true},
		{"dev", [3]int{}, false},
		{"docker", [3]int{}, false},
		// git describe forms (v0.1.0-3-gabc123) parse to the base tag:
		// a build 3 commits later still belongs to v0.1.0, which is reasonable to compare against releases.
		{"v0.1.0-3-gabc123", [3]int{0, 1, 0}, true},
		{"v1.2.3.4", [3]int{}, false},
		{"", [3]int{}, false},
	}
	for _, c := range cases {
		got, ok := parseSemver(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseSemver(%q) = %v,%v, want %v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestVersionNewer guards against false "update available": never return true when numbers cannot be parsed.
func TestVersionNewer(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"v0.2.0", "v0.1.0", true},
		{"v0.1.1", "v0.1.0", true},
		{"v0.1.0", "v0.1.0", false},
		{"v0.1.0", "v0.2.0", false},
		{"v1.0.0", "dev", false},
		{"dev", "v0.1.0", false},
		// An rc suffix on a same-day build does not affect the verdict.
		{"v0.2.0-rc1", "v0.1.0", true},
	}
	for _, c := range cases {
		if got := versionNewer(c.latest, c.current); got != c.want {
			t.Errorf("versionNewer(%q,%q) = %v, want %v", c.latest, c.current, got, c.want)
		}
	}
}

// withUpdateFeed points the update feed at a test server and returns a request counter.
func withUpdateFeed(t *testing.T, handler http.HandlerFunc) *atomic.Int64 {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	old := updateFeedURL
	updateFeedURL = srv.URL
	t.Cleanup(func() { updateFeedURL = old })
	return &hits
}

// TestAdminVersionEndpoint verifies the full "update available" flow and its cache.
func TestAdminVersionEndpoint(t *testing.T) {
	hits := withUpdateFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if ua := r.Header.Get("User-Agent"); ua == "" {
			t.Error("request should carry User-Agent (required by the GitHub API)")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.2.0",
			"html_url":     "https://github.com/B3hnamR/AutoDeepAI/releases/tag/v0.2.0",
			"published_at": "2026-11-12T00:00:00Z",
		})
	})

	s, _ := newTestServer(t, nil)
	s.SetVersion("v0.1.0")

	rec := do(t, s, http.MethodGet, "/admin/api/version", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["current"] != "v0.1.0" {
		t.Fatalf("current = %v", out["current"])
	}
	if out["update_available"] != true {
		t.Fatalf("should detect an update: %v", out)
	}
	if out["latest"] != "v0.2.0" {
		t.Fatalf("latest = %v", out["latest"])
	}
	if out["release_url"] == "" || out["release_url"] == nil {
		t.Fatalf("should include release_url: %v", out)
	}

	// The second call must hit the cache: unauthenticated GitHub requests are rate-limited.
	_ = do(t, s, http.MethodGet, "/admin/api/version", "", "")
	if n := hits.Load(); n != 1 {
		t.Fatalf("upstream should be queried once (6h cache), got %d", n)
	}
}

// TestAdminVersionDevBuild verifies dev builds skip comparison (otherwise they would always show "update available").
func TestAdminVersionDevBuild(t *testing.T) {
	hits := withUpdateFeed(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("dev builds must not query the update feed")
	})
	s, _ := newTestServer(t, nil) // no SetVersion -> dev
	rec := do(t, s, http.MethodGet, "/admin/api/version", "", "")
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["update_available"] != false {
		t.Fatalf("dev builds must not report updates: %v", out)
	}
	if out["error"] == nil || out["error"] == "" {
		t.Fatalf("dev builds should explain why: %v", out)
	}
	if hits.Load() != 0 {
		t.Fatalf("dev builds must not hit upstream, got %d hits", hits.Load())
	}
}

// TestAdminVersionUpstreamFailure verifies 200 + current version still return when upstream fails.
func TestAdminVersionUpstreamFailure(t *testing.T) {
	withUpdateFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	s, _ := newTestServer(t, nil)
	s.SetVersion("v0.1.0")

	rec := do(t, s, http.MethodGet, "/admin/api/version", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("upstream failure must not fail the endpoint, got %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["current"] != "v0.1.0" || out["update_available"] != false {
		t.Fatalf("should return the current version without reporting an update: %v", out)
	}
	if out["error"] == nil {
		t.Fatalf("should include an error field explaining the failed check: %v", out)
	}

	// Wrong method returns 405.
	if rec := do(t, s, http.MethodPost, "/admin/api/version", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST should return 405, got %d", rec.Code)
	}
}

// TestHealthIncludesVersion verifies the console can get the version from the public endpoint.
func TestHealthIncludesVersion(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.SetVersion("v0.1.0")
	rec := do(t, s, http.MethodGet, "/health", "", "")
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["version"] != "v0.1.0" {
		t.Fatalf("health.version = %v", out["version"])
	}
}

// TestVersionStatusSingleFlight covers concurrent-query coalescing when the cache is cold.
//
// The console may refresh from multiple tabs at once; without coalescing each request hits GitHub,
// and the unauthenticated GitHub API is rate-limited. Upstream may be hit only once here.
func TestVersionStatusSingleFlight(t *testing.T) {
	var hits atomic.Int64
	gate := make(chan struct{}) // gate so the 8 calls truly overlap: all launch before release
	withUpdateFeed(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-gate
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.2.0"}); err != nil {
			t.Errorf("write test response failed: %v", err)
		}
	})

	s, _ := newTestServer(t, nil)
	s.SetVersion("v0.1.0")

	const n = 8
	// Results go through a channel instead of results[i]: concurrent writes to distinct slice indices are safe,
	// but static analyzers (go-shared-map-write-goroutine) cannot tell the writes are disjoint,
	// so every scan needs manual confirmation. A channel makes "who produces, who consumes" explicit in the type.
	results := make(chan versionInfo, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			results <- s.versionStatus(t.Context())
		}()
	}
	close(gate) // release: all 8 goroutines are now in the singleflight queue
	wg.Wait()
	close(results)

	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream should be queried once, got %d", got)
	}
	seen := 0
	for got := range results {
		seen++
		if got.Current != "v0.1.0" || got.Latest != "v0.2.0" || !got.UpdateAvailable {
			t.Fatalf("result %d is wrong: %+v", seen, got)
		}
	}
	if seen != n {
		t.Fatalf("result count = %d, want %d", seen, n)
	}
}

// TestVersionStatusSurvivesCallerCancel guards against cache pollution from the first caller disconnecting.
//
// Previously the singleflight leader used the caller's ctx directly: close the tab right after opening the console ->
// the in-flight GitHub query aborts -> the failure is cached for 6 hours -> everyone opening the console afterwards
// sees "cannot check for updates", even though GitHub is fully reachable.
func TestVersionStatusSurvivesCallerCancel(t *testing.T) {
	// arrived closes when the upstream actually receives the request; release is closed by the test after cancel.
	// Channels instead of sleeps: no random waiting, and no dependence on machine speed.
	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hits := withUpdateFeed(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(arrived) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"tag_name": "v9.9.9"}); err != nil {
			t.Errorf("write test response failed: %v", err)
		}
	})

	s, _ := newTestServer(t, nil)
	s.SetVersion("v0.1.0")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan versionInfo, 1)
	go func() { done <- s.versionStatus(ctx) }()

	select {
	case <-arrived: // the leader's query is already on its way upstream
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received a request")
	}
	cancel()       // the caller disconnects here (browser closes the tab)
	close(release) // let the upstream return
	leader := <-done

	// Key assertion: cancel happened mid-query; the leader should still get a result, not cache the cancel as a failure.
	if leader.Error != "" {
		t.Fatalf("caller cancel must not pollute the result: %+v", leader)
	}
	got := s.versionStatus(t.Context())
	if got.Error != "" {
		t.Fatalf("cache polluted: %+v", got)
	}
	if got.Latest != "v9.9.9" || !got.UpdateAvailable {
		t.Fatalf("cached result is wrong: %+v", got)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("upstream should be queried once, got %d (cancel may have triggered a re-query)", n)
	}
}
