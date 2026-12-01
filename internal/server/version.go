package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/platform/logx"
)

// --- Version and update check ---
//
// The console header shows the current version; clicking it asks "is there a new version?". The check runs **server-side**:
//   - the frontend CSP is connect-src 'self', which never allowed direct calls to api.github.com;
//   - a task that issued only one request should not have every machine hit GitHub separately (rate limits).
//
//
// A 6-hour cache keeps upgrade notices timely without turning console refreshes into a GitHub stress test. Unreachable (offline / blocked / private repo) is not an error path: return the current version plus an error field,
// and the frontend just shows the version number without any error popup.

// updateFeedURL is the API URL of the "latest release".
var updateFeedURL = "https://api.github.com/repos/B3hnamR/AutoDeepAI/releases/latest"

const (
	// updateCacheTTL is the validity period of query results.
	updateCacheTTL = 6 * time.Hour
	// updateTimeout is the budget for a single upstream query.
	updateTimeout = 8 * time.Second
)

// versionInfo is the response of /admin/api/version.
type versionInfo struct {
	Current         string `json:"current"`
	Latest          string `json:"latest,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	ReleaseURL      string `json:"release_url,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	// Cached indicates the result came from the cache (for debugging).
	Cached bool `json:"cached,omitempty"`
	// A non-empty Error means the query failed; the frontend may ignore it and still show the version.
	Error string `json:"error,omitempty"`
}

// SetVersion records the build version (called by main with the -ldflags-injected version).
func (s *Server) SetVersion(v string) {
	s.Version = strings.TrimSpace(v)
}

// currentVersion returns the displayed version (empty values normalize to dev).
func (s *Server) currentVersion() string {
	if v := strings.TrimSpace(s.Version); v != "" {
		return v
	}
	return "dev"
}

// handleAdminVersion returns the comparison between the current version and the latest release.
func (s *Server) handleAdminVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only", "invalid_request_error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, s.versionStatus(r.Context()))
}

// versionChecker wraps the 6-hour cache and request coalescing for the "latest release" (zero value usable).
type versionChecker struct {
	mu       sync.Mutex
	cache    *versionInfo
	at       time.Time
	inFlight chan struct{}
}

// query looks up the latest release with caching and singleflight.
func (v *versionChecker) query(ctx context.Context, current string) versionInfo {
	for {
		v.mu.Lock()
		if v.cache != nil && time.Since(v.at) < updateCacheTTL {
			cached := *v.cache
			cached.Cached = true
			cached.Current = current
			v.mu.Unlock()
			return cached
		}
		if wait := v.inFlight; wait != nil {
			v.mu.Unlock()
			select {
			case <-wait:
				continue // the result is in the cache now; loop back to the top and read it
			case <-ctx.Done():
				return versionInfo{Current: current, Error: ctx.Err().Error()}
			}
		}
		done := make(chan struct{})
		v.inFlight = done
		v.mu.Unlock()

		// Strip the first caller's cancellation so closing a tab does not cache a failure for 6 hours.
		info := queryLatestVersion(context.WithoutCancel(ctx), current)
		v.mu.Lock()
		v.cache = &info
		v.at = time.Now()
		v.inFlight = nil
		v.mu.Unlock()
		close(done)
		return info
	}
}

// versionStatus queries the latest release with caching.
func (s *Server) versionStatus(ctx context.Context) versionInfo {
	return s.update.query(ctx, s.currentVersion())
}

// queryLatestVersion actually hits GitHub (the caller already handles caching and coalescing).
func queryLatestVersion(ctx context.Context, current string) versionInfo {
	info := versionInfo{Current: current}
	// Development builds (no tag) skip the comparison: it would always say "update available" and only create noise.
	if current == "dev" {
		info.Error = "development build has no injected version; skipping update check"
		return info
	}
	latest, err := fetchLatestRelease(ctx)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	info.Latest = latest.Tag
	info.ReleaseURL = latest.URL
	info.PublishedAt = latest.PublishedAt
	info.UpdateAvailable = versionNewer(latest.Tag, current)
	logVersionCheck(info)
	return info
}

// release holds the GitHub release fields used here.
type release struct {
	Tag         string `json:"tag_name"`
	URL         string `json:"html_url"`
	PublishedAt string `json:"published_at"`
}

// fetchLatestRelease fetches the latest release (read-only public endpoint, no token needed).
func fetchLatestRelease(ctx context.Context) (*release, error) {
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateFeedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "autodeepai-update-check")
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &updateError{status: resp.StatusCode}
	}
	var rel release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rel.Tag) == "" {
		return nil, &updateError{status: resp.StatusCode, note: "release is missing tag_name"}
	}
	return &rel, nil
}

// updateHTTPClient is the client used for update queries.
//
// The account-pool client is not reused: it carries proxy and browser fingerprint headers, while this query wants the console machine's direct connection; even with a proxy pool configured, GitHub should not be hit through it.
var updateHTTPClient = &http.Client{Timeout: updateTimeout}

// updateError describes a failed query (with status code, for logs and frontend display).
type updateError struct {
	status int
	note   string
}

func (e *updateError) Error() string {
	if e.note != "" {
		return e.note
	}
	return "failed to query the latest version: HTTP " + strconv.Itoa(e.status)
}

// versionNewer reports whether latest is newer than current (loose semver: compares major.minor.patch only).
//
// current may be non-canonical such as "dev" / "docker" / "v0.1.0-3-gabc":
// when no numbers can be parsed, treat it as "no comparison" to avoid false upgrade notices.
func versionNewer(latest, current string) bool {
	l, ok1 := parseSemver(latest)
	c, ok2 := parseSemver(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := 0; i < 3; i++ {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

// parseSemver extracts three numbers from v1.2.3 / 1.2.3-rc1 / v1.2.
func parseSemver(v string) ([3]int, bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	// Strip pre-release / build suffixes: 1.2.3-rc1+meta -> 1.2.3
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		return [3]int{}, false
	}
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// logVersionCheck records one update-query result (instead of logging in the handler every time).
func logVersionCheck(info versionInfo) {
	switch {
	case info.UpdateAvailable:
		logx.Info("update available", "current", info.Current, "latest", info.Latest)
	case info.Error != "":
		logx.Warn("update check failed", "current", info.Current, "error", info.Error)
	}
}
