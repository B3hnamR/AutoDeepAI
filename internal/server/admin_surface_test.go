package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// keyView mirrors the per-key view sent down by safeKeyList.
type keyView struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Group    string `json:"group"`
	Enabled  bool   `json:"enabled"`
	Created  int64  `json:"created_at"`
	LastUsed int64  `json:"last_used"`
	Requests int64  `json:"requests"`
}

func keysOf(t *testing.T, rec interface{ Body() []byte }) []keyView {
	t.Helper()
	var out struct {
		Keys []keyView `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body(), &out); err != nil {
		t.Fatalf("key list is not valid JSON: %v\n%s", err, rec.Body())
	}
	return out.Keys
}

// body lets httptest.ResponseRecorder / in-memory buffers fetch bytes uniformly.
type bodyRecorder struct{ b []byte }

func (r bodyRecorder) Body() []byte { return r.b }

// TestAdminKeysNeverLeakPlaintext is a security assertion: the list endpoint may only send masked values.
func TestAdminKeysNeverLeakPlaintext(t *testing.T) {
	s, key := newTestServer(t, nil)

	rec := do(t, s, http.MethodGet, "/admin/api/keys", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/keys = %d, want 200", rec.Code)
	}
	keys := keysOf(t, bodyRecorder{rec.Body.Bytes()})
	if len(keys) != 1 {
		t.Fatalf("key count = %d, want 1", len(keys))
	}
	if keys[0].Key == key {
		t.Fatal("list endpoint sent the full key")
	}
	if keys[0].Key != mask(key) {
		t.Fatalf("masked value = %q, want %q", keys[0].Key, mask(key))
	}
	if keys[0].Group != "default" || !keys[0].Enabled {
		t.Fatalf("bad key view fields: %+v", keys[0])
	}
	if !strings.Contains(rec.Body.String(), `"keys"`) {
		t.Fatal("response missing keys field")
	}
	// The full key must not appear anywhere in the response body.
	if strings.Contains(rec.Body.String(), key) {
		t.Fatal("response body contains the full key")
	}
}

// TestAdminKeysReveal verifies on-demand reveal of the full key: the list stays masked; only an
// explicit POST action=reveal returns a single plaintext key and forbids caching.
func TestAdminKeysReveal(t *testing.T) {
	s, key := newTestServer(t, nil)

	// 1) Reveal the full key on demand using the masked value from the list.
	rec := do(t, s, http.MethodPost, "/admin/api/keys", "", `{"action":"reveal","key":"`+mask(key)+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reveal = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var got struct {
		OK  bool   `json:"ok"`
		Key string `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if !got.OK || got.Key != key {
		t.Fatalf("reveal result = %+v, want the full key %q", got, key)
	}

	// 2) Empty key returns 400.
	rec = do(t, s, http.MethodPost, "/admin/api/keys", "", `{"action":"reveal"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty-key reveal = %d, want 400", rec.Code)
	}

	// 3) Non-existent key returns 404.
	rec = do(t, s, http.MethodPost, "/admin/api/keys", "", `{"action":"reveal","key":"sk-not-exists"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-existent key reveal = %d, want 404", rec.Code)
	}

	// 4) Cross-origin POST must be blocked by the same-origin check (403).
	req := httptest.NewRequest(http.MethodPost, "/admin/api/keys", strings.NewReader(`{"action":"reveal","key":"`+mask(key)+`"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin reveal = %d, want 403", rec.Code)
	}
}

func TestAdminKeysCreateAndGroupAndDelete(t *testing.T) {
	s, first := newTestServer(t, nil)

	// Create: name/group are persisted, the key looks like sk-xxx and differs from the existing key.
	rec := do(t, s, http.MethodPost, "/admin/api/keys", "", `{"name":"second-key","group":"g2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		OK  bool   `json:"ok"`
		Key string `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !created.OK || created.Key == "" || created.Key == first {
		t.Fatalf("bad create result: %+v", created)
	}
	if !strings.HasPrefix(created.Key, "sk-") {
		t.Fatalf("key format = %q", created.Key)
	}

	keys := keysOf(t, bodyRecorder{do(t, s, http.MethodGet, "/admin/api/keys", "", "").Body.Bytes()})
	if len(keys) != 2 {
		t.Fatalf("key count = %d, want 2", len(keys))
	}
	var found bool
	for _, k := range keys {
		if k.Key == mask(created.Key) {
			found = true
			if k.Name != "second-key" || k.Group != "g2" {
				t.Fatalf("bad created key fields: %+v", k)
			}
		}
	}
	if !found {
		t.Fatal("the created key did not appear in the list")
	}

	// set-group: the masked value is used as the reference (that is what the console actually sends).
	rec = do(t, s, http.MethodPost, "/admin/api/keys", "",
		`{"action":"set-group","key":"`+mask(created.Key)+`","group":"g3"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("set-group = %d: %s", rec.Code, rec.Body.String())
	}
	var grouped struct {
		OK    bool   `json:"ok"`
		Group string `json:"group"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &grouped)
	if !grouped.OK || grouped.Group != "g3" {
		t.Fatalf("group change had no effect: %+v", grouped)
	}
	if got := s.Store.KeyGroup(created.Key); got != "g3" {
		t.Fatalf("group in storage = %q, want g3", got)
	}

	// set-group missing key -> 400.
	if rec := do(t, s, http.MethodPost, "/admin/api/keys", "", `{"action":"set-group","group":"g4"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key should give 400, got %d", rec.Code)
	}
	// set-group nonexistent key -> 404.
	if rec := do(t, s, http.MethodPost, "/admin/api/keys", "", `{"action":"set-group","key":"sk-nonexistent","group":"g4"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("nonexistent key should give 404, got %d", rec.Code)
	}

	// toggle: flip the enabled state.
	rec = do(t, s, http.MethodDelete, "/admin/api/keys?toggle="+mask(created.Key), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle = %d", rec.Code)
	}
	for _, k := range keysOf(t, bodyRecorder{do(t, s, http.MethodGet, "/admin/api/keys", "", "").Body.Bytes()}) {
		if k.Key == mask(created.Key) && k.Enabled {
			t.Fatal("toggle did not disable the key")
		}
	}

	// Delete.
	if rec := do(t, s, http.MethodDelete, "/admin/api/keys?key="+mask(created.Key), "", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d", rec.Code)
	}
	if got := len(keysOf(t, bodyRecorder{do(t, s, http.MethodGet, "/admin/api/keys", "", "").Body.Bytes()})); got != 1 {
		t.Fatalf("key count after delete = %d, want 1", got)
	}

	// Unsupported method.
	if rec := do(t, s, http.MethodPut, "/admin/api/keys", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d, want 405", rec.Code)
	}
}

func TestAdminStatsReadAndReset(t *testing.T) {
	s, _ := newTestServer(t, nil)

	rec := do(t, s, http.MethodGet, "/admin/api/stats", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/stats = %d", rec.Code)
	}
	var st struct {
		TotalRequests int64   `json:"total_requests"`
		Failed        int64   `json:"failed_requests"`
		Chars         int64   `json:"total_chars_out"`
		TokensIn      int64   `json:"total_tokens_in"`
		TokensOut     int64   `json:"total_tokens_out"`
		Cost          float64 `json:"total_cost"`
		StartedAt     int64   `json:"started_at"`
		ResetAt       int64   `json:"reset_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("stats are not valid JSON: %v", err)
	}
	if st.ResetAt != 0 {
		t.Fatalf("reset_at should be 0 before any reset, got %d", st.ResetAt)
	}
	if st.StartedAt == 0 {
		t.Fatal("started_at should not be 0")
	}

	// Produce a real record and confirm the counters are written into stats.
	s.Store.Record(store.LogEntry{Status: http.StatusOK, TokensIn: 10, TokensOut: 5, Cost: 0.5}, 100)
	if got := s.Store.Stats(); got.TotalRequests != 1 || got.TotalTokensIn != 10 || got.TotalCost != 0.5 {
		t.Fatalf("record not counted into stats: %+v", got)
	}

	if rec := do(t, s, http.MethodDelete, "/admin/api/stats", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d", rec.Code)
	}
	if err := json.Unmarshal(do(t, s, http.MethodGet, "/admin/api/stats", "", "").Body.Bytes(), &st); err != nil {
		t.Fatalf("failed to parse stats after reset: %v", err)
	}
	if st.TotalRequests != 0 || st.TokensIn != 0 || st.Cost != 0 {
		t.Fatalf("counters not zeroed after reset: %+v", st)
	}
	if st.ResetAt == 0 {
		t.Fatal("reset_at should be written after reset")
	}
	if st.StartedAt == 0 {
		t.Fatal("reset should not clear started_at")
	}
}

func TestAdminModelsGetAndRefresh(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != deepai.ModelBasePath+deepai.PathModels {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[
			{"id":"glm-5.3-flash","name":"GLM","input":["text"],"contextWindow":1000,"maxTokens":100},
			{"id":"other-model","name":"Other","input":["text"]}
		],"default":"glm-5.3-flash"}`))
	})
	s, _ := newTestServer(t, u)

	rec := do(t, s, http.MethodGet, "/admin/api/models", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/models = %d", rec.Code)
	}
	var got struct {
		Models    []map[string]any `json:"models"`
		Default   string           `json:"default_model"`
		UpdatedAt int64            `json:"models_updated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("model list is not valid JSON: %v", err)
	}
	// Never refreshed: must fall back to the built-in fallback model, consistent with /v1/models.
	if len(got.Models) != 1 || got.Models[0]["id"] != deepai.DefaultModel {
		t.Fatalf("before refresh the fallback model should be given, got: %+v", got.Models)
	}
	if got.Default != deepai.DefaultModel {
		t.Fatalf("default_model = %q, want %q", got.Default, deepai.DefaultModel)
	}

	// POST triggers the fetch: the fake upstream's catalog must win.
	rec = do(t, s, http.MethodPost, "/admin/api/models", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d: %s", rec.Code, rec.Body.String())
	}
	var refreshed struct {
		OK    bool             `json:"ok"`
		Count int              `json:"count"`
		List  []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("refresh response is not JSON: %v", err)
	}
	if !refreshed.OK {
		t.Fatalf("refresh did not return ok: %s", rec.Body.String())
	}
	if refreshed.Count != 2 {
		t.Fatalf("refresh returned count=%d, want 2: %s", refreshed.Count, rec.Body.String())
	}
	if len(s.Store.Models()) != 2 {
		t.Fatalf("catalog after refresh = %d entries, want 2", len(s.Store.Models()))
	}
	if s.Store.DefaultModel() != "glm-5.3-flash" {
		t.Fatalf("default model = %q", s.Store.DefaultModel())
	}

	// Upstream failure -> 502 upstream_error.
	failing := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	s2, _ := newTestServer(t, failing)
	rec = do(t, s2, http.MethodPost, "/admin/api/models", "", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("on upstream failure = %d, want 502", rec.Code)
	}
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("error response is not JSON: %v", err)
	}
	if e.Error.Type != "upstream_error" || !strings.Contains(e.Error.Message, "failed to refresh model catalog") {
		t.Fatalf("wrong error semantics: %+v", e.Error)
	}
}

// TestAdminKeysDeleteReportsMissing guards that delete/toggle targets must actually exist.
//
// Previously DELETE /admin/api/keys discarded the bool returned by the Store: deleting a key
// already revoked (or mistyped) answered 200 {"ok":true} and even triggered a disk save. The
// console showed "operation succeeded" while the list did not change - the typical case is two
// tabs, one of which already deleted it.
func TestAdminKeysDeleteReportsMissing(t *testing.T) {
	s, _ := newTestServer(t, nil)
	keys := s.Store.Keys()
	if len(keys) == 0 {
		t.Fatal("the test environment should have at least one key")
	}
	live := keys[0].Key

	// Neither parameter present: the caller made a mistake, return 400 directly (do not treat
	// "nothing was done" as success).
	if rec := do(t, s, http.MethodDelete, "/admin/api/keys", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("with missing parameters = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	before, beforeBytes := s.Store.SaveCounters()
	for _, q := range []string{"key=sk-does-not-exist", "toggle=sk-does-not-exist"} {
		rec := do(t, s, http.MethodDelete, "/admin/api/keys?"+q, "", "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404: %s", q, rec.Code, rec.Body.String())
		}
		if body := rec.Body.String(); strings.Contains(body, `"ok":true`) {
			t.Fatalf("%s still returned a success body: %s", q, body)
		}
	}
	// Failed deletes must not persist: otherwise every "delete a non-existent key" triggers a
	// full disk write.
	if saves, savedBytes := s.Store.SaveCounters(); saves != before || savedBytes != beforeBytes {
		t.Fatalf("the 404 path should not persist: saves %d->%d, bytes %d->%d", before, saves, beforeBytes, savedBytes)
	}
	if got := len(s.Store.Keys()); got != len(keys) {
		t.Fatalf("failed deletes mutated the pool: %d -> %d", len(keys), got)
	}

	// The success path for a real target is unchanged, and reports what was done (a masked
	// reference works there too).
	rec := do(t, s, http.MethodDelete, "/admin/api/keys?toggle="+mask(live), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK      bool `json:"ok"`
		Deleted bool `json:"deleted"`
		Toggled bool `json:"toggled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if !out.OK || out.Deleted || !out.Toggled {
		t.Fatalf("wrong toggle report: %+v", out)
	}
	if rec := do(t, s, http.MethodDelete, "/admin/api/keys?key="+mask(live), "", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	for _, k := range s.Store.Keys() {
		if k.Key == live {
			t.Fatal("key still in the pool after delete")
		}
	}
}

// TestAdminSettingsValidation locks in "reject the whole batch on out-of-range settings, never persist half".
//
// Previously settingsPatch.apply applied a per-field `> 0` fallback, silently ignoring
// out-of-range values; the caller got 200 without knowing which item failed. Now the patch is
// merged onto a copy and validated first; on failure it answers 400 with a reason.
func TestAdminSettingsValidation(t *testing.T) {
	s, _ := newTestServer(t, nil)
	before := s.Store.Settings()

	rec := do(t, s, http.MethodPost, "/admin/api/settings", "", `{"max_retries":99}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range retry count should return 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "retry count") {
		t.Fatalf("the error message should name the offending item: %s", rec.Body.String())
	}
	if got := s.Store.Settings(); got.MaxRetries != before.MaxRetries {
		t.Fatalf("changes must not persist when validation fails: %d -> %d", before.MaxRetries, got.MaxRetries)
	}

	// Wildcard origins are rejected too (same criteria as guard.Origin).
	rec = do(t, s, http.MethodPost, "/admin/api/settings", "", `{"cors_origin":"*"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wildcard origin should return 400, got %d", rec.Code)
	}

	// A valid patch takes effect.
	rec = do(t, s, http.MethodPost, "/admin/api/settings", "", `{"request_timeout_sec":90,"max_retries":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid settings should return 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got := s.Store.Settings()
	if got.RequestTimeout != 90 || got.MaxRetries != 5 {
		t.Fatalf("settings did not take effect: timeout=%d retries=%d", got.RequestTimeout, got.MaxRetries)
	}
}
