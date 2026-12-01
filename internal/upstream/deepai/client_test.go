package deepai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain fixes the machine fingerprint so each test need not read SMBIOS (which starts powershell on Windows).
// MachineID uses sync.Once and must be set before any Client construction.
func TestMain(m *testing.M) {
	os.Setenv("DEEPAI_MACHINE_ID", "11111111-2222-3333-4444-555555555555")
	code := m.Run()
	cleanupProofTestHelpers()
	os.Exit(code)
}

func mustErr(t *testing.T, status int, body string) *HTTPError {
	t.Helper()
	return &HTTPError{Op: "upstream inference", Status: status, Body: []byte(body)}
}

func TestRetryAfter(t *testing.T) {
	resp := func(v string) *http.Response {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		return &http.Response{Header: h}
	}
	fallback := 7 * time.Second

	cases := []struct {
		header string
		want   time.Duration
	}{
		{"", fallback},
		{"3", 3 * time.Second},
		{"1", time.Second},
		{"999", 30 * time.Second}, // cap at 30s, avoiding being dragged down by upstream
		{"0", time.Second},        // matching the desktop: clamp to the 1s lower bound
		{"-5", time.Second},       // negatives also clamp to 1s
		{"abc", fallback},         // non-numeric falls back
		{"Wed, 21 Oct", fallback}, // HTTP-date unsupported, fallback
	}
	for _, c := range cases {
		if got := RetryAfter(resp(c.header), fallback); got != c.want {
			t.Errorf("Retry-After=%q -> %v, want %v", c.header, got, c.want)
		}
	}
}

// newTestClient builds a client pointed at a local fake upstream.
func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClientWithFingerprint("", "test-ua/1.0")
	c.Origin = srv.URL
	c.Machine = "machine-fingerprint"
	return c, srv
}

func TestClientSendsRequiredHeaders(t *testing.T) {
	var got http.Header
	var gotPath string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	acct := &Account{APIKey: "sk-upstream-key"}
	_, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), "affinity-1")
	if err != nil {
		t.Fatalf("OpenModel: %v", err)
	}

	if gotPath != ModelBasePath+PathChat {
		t.Fatalf("request path = %q, want %q", gotPath, ModelBasePath+PathChat)
	}
	if v := got.Get(HeaderKeyName); v != "sk-upstream-key" {
		t.Fatalf("%s = %q", HeaderKeyName, v)
	}
	if v := got.Get(HeaderLane); v != LaneVersion {
		t.Fatalf("%s = %q, want %q", HeaderLane, v, LaneVersion)
	}
	if LaneVersion != "8" {
		t.Fatalf("lane version = %q, the 0.3.52 client uses 8 (7 for 0.3.41–0.3.50)", LaneVersion)
	}
	if inst := got.Get(HeaderInstance); len(inst) != 32 || strings.Trim(inst, "0123456789abcdef") != "" {
		t.Fatalf("%s = %q, want 32 lowercase hex chars", HeaderInstance, inst)
	}
	if v := got.Get(HeaderMachine); v != "machine-fingerprint" {
		t.Fatalf("%s = %q", HeaderMachine, v)
	}
	if v := got.Get(HeaderAffinity); v != "affinity-1" {
		t.Fatalf("%s = %q", HeaderAffinity, v)
	}
	if v := got.Get("User-Agent"); v != "test-ua/1.0" {
		t.Fatalf("User-Agent = %q", v)
	}
	if v := got.Get("Content-Type"); v != "application/json" {
		t.Fatalf("Content-Type = %q", v)
	}
}

func TestClientEmptyAffinityOmitsHeader(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := c.OpenModel(context.Background(), &Account{APIKey: "k"}, PathChat, []byte(`{}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if v, ok := got[HeaderAffinity]; ok {
		t.Fatalf("empty affinity should not send %s, got %v", HeaderAffinity, v)
	}
}

// Upstream 302s an invalid Key to the login page: neither follow it (would disguise auth failure as 200),
// nor pass through a bare 3xx (API clients cannot handle a 302 without Location),
// but normalize to 401 auth_required — only then can the caller mark the account failed and switch.
func TestClientDoesNotFollowRedirects(t *testing.T) {
	var finalHits int
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			finalHits++
			_, _ = io.WriteString(w, "login page")
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	})

	_, err := c.OpenModel(context.Background(), &Account{APIKey: "bad"}, PathChat, []byte(`{}`), "")
	if err == nil {
		t.Fatal("302 should normalize to an auth error")
	}
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("error type = %T, want *HTTPError", err)
	}
	if he.Status != http.StatusUnauthorized || !he.AuthFailed() || he.Code() != CodeAuthRequired {
		t.Fatalf("should normalize to 401 auth_required, got %+v", he)
	}
	if finalHits != 0 {
		t.Fatal("should not follow the redirect to the login page")
	}
}

func TestFetchModels(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ModelBasePath+PathModels {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"id":"m1","name":"M1"},{"id":"m2","name":"M2"}],"default":"m2"}`)
	})

	models, def, err := c.FetchModels(context.Background(), nil)
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "m1" {
		t.Fatalf("model catalog parse error: %#v", models)
	}
	if def != "m2" {
		t.Fatalf("default = %q, want m2", def)
	}
	if len(models[0].Input) != 1 || models[0].Input[0] != "text" {
		t.Fatalf("missing input should be filled with [text], got %#v", models[0].Input)
	}
}

// The credential contract for /models and lane probing (reversed since 2026-11-14).
//
// The old contract was "deliberately send no credentials", reasoning that the upstream catalog does not vary by account and returns the same
// with or without a Key. **Measured broken on 2026-11-14**: no Api-Key always gets 401 auth_required.
// Now: given an account, its Key must be sent (otherwise catalog / lane probes are all 401),
// but "inference session" headers like check-in or beacon still must not be sent — they are unrelated to fetching the catalog,
// and sending them only makes upstream treat it as a suspicious check-in call.
func TestModelsAndLaneProbeCarryAccountKeyOnly(t *testing.T) {
	var mu sync.Mutex
	var headers []http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Clone())
		mu.Unlock()
		_, _ = io.WriteString(w, `{"models":[{"id":"m1","name":"M1"}],"default":"m1"}`)
	})

	acct := &Account{APIKey: "sk-catalog", MachineID: "11111111-1111-1111-1111-111111111111"}
	if _, _, err := c.FetchModels(context.Background(), acct); err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if _, err := c.DetectLane(context.Background(), acct); err != nil {
		t.Fatalf("DetectLane: %v", err)
	}
	// Anonymous calls are still allowed (for warmup / connectivity probes): just no Api-Key.
	if _, _, err := c.FetchModels(context.Background(), nil); err != nil {
		t.Fatalf("FetchModels(nil): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(headers) < 3 {
		t.Fatalf("request count = %d, want at least 3", len(headers))
	}
	last := headers[len(headers)-1]
	if got := last.Get(HeaderKeyName); got != "" {
		t.Fatalf("acct=nil should not send Api-Key, got %q", got)
	}
	for _, h := range headers[:len(headers)-1] {
		if got := h.Get(HeaderKeyName); got != "sk-catalog" {
			t.Fatalf("with an account Api-Key = %q, want sk-catalog", got)
		}
	}
	for _, h := range headers {
		for _, name := range []string{HeaderCheckIn, HeaderBeacon} {
			if v := h.Get(name); v != "" {
				t.Fatalf("%s should not appear on catalog / lane probe requests, got %q", name, v)
			}
		}
	}
}

func TestFetchModelsNormalizes(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// No default, duplicate IDs, empty ID.
		_, _ = io.WriteString(w, `{"models":[{"id":"a"},{"id":"a"},{"id":""},{"id":"b","input":["text","image"]}]}`)
	})
	models, def, err := c.FetchModels(context.Background(), nil)
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("after dedup there should be 2 models, got %d: %#v", len(models), models)
	}
	if def != "a" {
		t.Fatalf("no default should fall back to the first model, got %q", def)
	}
	if len(models[1].Input) != 2 {
		t.Fatalf("declared input should not be overwritten: %#v", models[1].Input)
	}
}

func TestFetchModelsEmptyIsError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"models":[]}`)
	})
	if _, _, err := c.FetchModels(context.Background(), nil); err == nil {
		t.Fatal("an empty model catalog should error")
	}
}

func TestTheosParsesAllowance(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.50000","granted":"0.00000","lane_version":2}`)
	})
	al, err := c.Theos(context.Background(), &Account{APIKey: "k"})
	if err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if !al.Enabled || al.Balance != "1.50000" || al.Granted != "0.00000" {
		t.Fatalf("quota parse error: %#v", al)
	}
	if al.CheckedAt == 0 {
		t.Fatal("CheckedAt should be populated")
	}
}

func TestTheosReturnsHTTPError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_api_key"}}`)
	})
	_, err := c.Theos(context.Background(), &Account{APIKey: "bad"})
	if err == nil {
		t.Fatal("401 should return an error")
	}
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) {
		t.Fatalf("error type = %T, want *HTTPError", err)
	}
	if !httpErr.AuthFailed() {
		t.Fatal("should classify as auth failure")
	}
}

// asHTTPError is a thin wrapper over errors.As, avoiding duplicate errors imports in tests.
func asHTTPError(err error, target **HTTPError) bool {
	e, ok := err.(*HTTPError)
	if ok {
		*target = e
	}
	return ok
}

func TestJSONBodyIsVerbatim(t *testing.T) {
	var got []byte
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{}`)
	})
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"hello"}]}`)
	if _, err := c.OpenModel(context.Background(), &Account{APIKey: "k"}, PathChat, body, ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("request body rewritten:\n got=%s\nwant=%s", got, body)
	}
	var probe map[string]any
	if err := json.Unmarshal(got, &probe); err != nil {
		t.Fatalf("request body is not valid JSON: %v", err)
	}
}

// IsTransient decides whether the critical path backs off and retries; a misjudgment wastes a retry
// or kills an account that should have been saved.
func TestIsTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"400 bad params", mustErr(t, 400, `{"error":{"code":"invalid"}}`), false},
		{"401 auth failure", mustErr(t, 401, `{}`), false},
		{"403", mustErr(t, 403, `{}`), false},
		{"404", mustErr(t, 404, `{}`), false},
		{"429 rate limited", mustErr(t, 429, `{}`), true},
		{"408", mustErr(t, 408, `{}`), true},
		{"500", mustErr(t, 500, `{}`), true},
		{"503", mustErr(t, 503, `{}`), true},
		{"unexpected eof", errors.New(`Get "https://x": unexpected EOF`), true},
		{"no exit node", errors.New(`Get "https://x": No exit node`), true},
		{"tls handshake", errors.New("net/http: TLS handshake timeout"), true},
		{"connection reset", errors.New("read tcp: connection reset by peer"), true},
		{"caller canceled", context.Canceled, false},
		{"timeout", context.DeadlineExceeded, true},
		{"unknown error", errors.New("something else"), false},
	}
	for _, c := range cases {
		if got := IsTransient(c.err); got != c.want {
			t.Errorf("%s: IsTransient=%v, want %v", c.name, got, c.want)
		}
	}
}

// Lane 4 check-in handshake: /theos issues check_in, the next request echoes the nonce and heartbeat.
func TestTheosCheckInHandshake(t *testing.T) {
	var (
		mu     sync.Mutex
		header []http.Header
	)
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		header = append(header, r.Header.Clone())
		n := len(header)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"1","granted":"0","lane_version":4,`+
				`"check_in":{"nonce":"0123456789abcdef0123456789abcdef","seconds":600}}`)
			return
		}
		_, _ = io.WriteString(w, `{"enabled":true,"lane_version":4}`)
	})

	acct := &Account{APIKey: "k-handshake"}
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	ci := c.CheckIn(acct)
	if ci == nil || ci.Nonce != "0123456789abcdef0123456789abcdef" || ci.Seconds != 600 {
		t.Fatalf("check-in challenge parse error: %#v", ci)
	}
	if got := header[0].Get(HeaderCheckIn); got != "" {
		t.Fatalf("the first request should carry no check-in nonce, got %q", got)
	}
	if b := header[0].Get(HeaderBeacon); !strings.HasPrefix(b, "v="+AppVersion+";up=") || !strings.Contains(b, "pi=") {
		t.Fatalf("bad heartbeat format: %q", b)
	}

	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("second Theos: %v", err)
	}
	if got := header[1].Get(HeaderCheckIn); got != ci.Nonce {
		t.Fatalf("the second request should echo the nonce, got %q", got)
	}
}

// A 403 refusal also carries check_in and must still be consumed, otherwise check-in never completes.
func TestTheosCapturesCheckInFromRefusal(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"social","code":"social_login_required"},`+
			`"check_in":{"nonce":"ffffffffffffffffffffffffffffffff","seconds":600}}`)
	})
	acct := &Account{APIKey: "k-blocked"}
	_, err := c.Theos(context.Background(), acct)
	var he *HTTPError
	if !asHTTPError(err, &he) || !he.SocialLoginRequired() {
		t.Fatalf("should return social_login_required, got %v", err)
	}
	if got := c.CheckIn(acct); got == nil || got.Seconds != 600 {
		t.Fatalf("check_in from the refusal response was not saved: %#v", got)
	}
}

// Policy errors are terminal: no account switch, and not a retryable 403.
func TestHTTPErrorPolicyClassification(t *testing.T) {
	social := mustErr(t, http.StatusForbidden, `{"error":{"code":"social_login_required"}}`)
	if !social.SocialLoginRequired() || social.Retryable() {
		t.Fatalf("social_login_required should be a policy block and non-retryable: %+v", social)
	}
	machine := mustErr(t, http.StatusBadRequest, `{"error":{"code":"machine_required"}}`)
	if !machine.MachineRequired() || machine.Retryable() {
		t.Fatalf("machine_required should be non-retryable: %+v", machine)
	}
	lane := mustErr(t, http.StatusUpgradeRequired, `{"error":{"code":"lane_version_unsupported"}}`)
	if !lane.LaneUnsupported() || lane.Retryable() {
		t.Fatalf("lane_version_unsupported should be a lane error and non-retryable: %+v", lane)
	}
	// A plain 403 is still switchable.
	if !mustErr(t, http.StatusForbidden, `{}`).Retryable() {
		t.Fatal("a plain 403 should stay retryable")
	}
}

// If the wording changes again, 400 + code=invalid_request_error must still be handled as a shape rejection;
// other 400s (context overflow, auth, etc.) must not be misjudged, or a modified body gets retried for nothing.
func TestBodyRejectedFallsBackToInvalidRequestCode(t *testing.T) {
	unknown := mustErr(t, http.StatusBadRequest,
		`{"error":{"message":"Something new entirely.","type":"invalid_request_error",`+
			`"code":"invalid_request_error"}}`)
	if !unknown.BodyRejected() {
		t.Fatal("400 + invalid_request_error should be handled as a body-shape rejection")
	}

	context := mustErr(t, http.StatusBadRequest,
		`{"error":{"message":"maximum context length exceeded","code":"context_length_exceeded"}}`)
	if context.BodyRejected() {
		t.Fatal("context overflow should not trigger a shape retry")
	}

	invalidKey := mustErr(t, http.StatusBadRequest, `{"error":{"code":"invalid_api_key"}}`)
	if invalidKey.BodyRejected() {
		t.Fatal("a non-shape error should not trigger a shape retry")
	}

	if mustErr(t, http.StatusUnprocessableEntity, `{"error":{"code":"invalid_request_error"}}`).BodyRejected() {
		t.Fatal("a non-400 should not be handled as a shape rejection")
	}
}

// The inference client must match the desktop: Node fetch sends no User-Agent / sec-ch-ua /
// Accept-Language; carrying them makes the gateway announce "I am not the client" on the inference endpoint.
func TestInferenceClientOmitsBrowserFingerprint(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	c.BrowserFingerprint = false

	acct := &Account{
		APIKey:         "k1",
		UserAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/156.0.0.0",
		AcceptLanguage: "en-US,en;q=0.9",
		SecCHUA:        `"Chromium";v="156"`,
		Platform:       `"Windows"`,
	}
	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	// The desktop uses Node fetch: UA is node, with no sec-ch-ua / Accept-Language fingerprint.
	if v := got.Get("User-Agent"); v != "node" {
		t.Errorf("the inference request UA should be node, got %q", v)
	}
	if v := got.Get("Accept-Language"); v != "*" {
		t.Errorf("Accept-Language should be *, got %q", v)
	}
	for _, h := range []string{"sec-ch-ua", "sec-ch-ua-platform", "sec-ch-ua-mobile"} {
		if v := got.Get(h); v != "" {
			t.Errorf("the inference request should not carry %s: %q", h, v)
		}
	}
}

// The registration path keeps the browser fingerprint (consistent with web registration traits).
func TestRegisterClientKeepsBrowserFingerprint(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)

	c := NewClientWithFingerprint("", "agent-ua/1.0")
	c.Origin = srv.URL
	c.Machine = "machine-fingerprint"

	acct := &Account{APIKey: "k2", SecCHUA: `"Chromium";v="156"`, Platform: `"Windows"`, AcceptLanguage: "en-US"}
	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if v := got.Get("User-Agent"); v != "agent-ua/1.0" {
		t.Fatalf("the registration client should carry a UA, got %q", v)
	}
	if got.Get("sec-ch-ua") == "" || got.Get("sec-ch-ua-platform") == "" || got.Get("Accept-Language") == "" {
		t.Fatalf("the registration client should carry all fingerprint headers: %#v", got)
	}
}

// GET requests must also match the desktop: requestDeepAIJson header literals send Content-Type: application/json on bodyless
// /models, /theos, /get_usage_summary too,
// and /get_usage_summary does not override the UA (only /gravity-display-proxy uses DeepAI-Code).
func TestGetRequestsMatchDesktopHeaders(t *testing.T) {
	type seen struct {
		path        string
		contentType string
		userAgent   string
	}
	var got []seen
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, seen{r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("User-Agent")})
		if r.URL.Path == ModelBasePath+PathModels {
			_, _ = io.WriteString(w, `{"models":[{"id":"glm-5.3-flash","name":"GLM","reasoning":true,"input":["text"],"contextWindow":1000,"maxTokens":100}],"default":"glm-5.3-flash"}`)
			return
		}
		_, _ = io.WriteString(w, `{"enabled":true}`)
	})
	c.BrowserFingerprint = false // inference shape: UA should be node
	acct := &Account{APIKey: "k"}

	if _, _, err := c.FetchModels(context.Background(), nil); err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if _, err := c.UsageSummary(context.Background(), acct); err != nil {
		t.Fatalf("UsageSummary: %v", err)
	}

	for _, s := range got {
		if s.contentType != "application/json" {
			t.Errorf("GET %s Content-Type = %q, want application/json", s.path, s.contentType)
		}
		if s.userAgent != "node" {
			t.Errorf("GET %s User-Agent = %q, want node", s.path, s.userAgent)
		}
	}
}

// A nonce must be echoed ASAP: upstream treats "completed check-in" as the admission condition for the real model branch,
// fetching without echoing equals no check-in (docs/recon.md §5.1).
//
// Without ackedNonce EnsureCheckIn returns immediately within seconds/2 (300s),
// so inference in the first 5 minutes after cold start is not checked in.
func TestEnsureCheckInAcksPromptly(t *testing.T) {
	var (
		mu     sync.Mutex
		header []http.Header
	)
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		header = append(header, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1","granted":"0","lane_version":4,`+
			`"check_in":{"nonce":"0123456789abcdef0123456789abcdef","seconds":600}}`)
	})
	acct := &Account{APIKey: "k-ack"}
	ctx := context.Background()

	// Simulate a startup probe: got the challenge, not echoed yet.
	if _, err := c.Theos(ctx, acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if got := header[0].Get(HeaderCheckIn); got != "" {
		t.Fatalf("the first request should carry no nonce, got %q", got)
	}

	// Supplement before inference: echo immediately, not wait the half-life.
	c.EnsureCheckIn(ctx, acct)
	if len(header) != 2 {
		t.Fatalf("should supplement /theos immediately, request count %d", len(header))
	}
	if got := header[1].Get(HeaderCheckIn); got != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("supplement must echo the nonce, got %q", got)
	}
	if b := header[1].Get(HeaderBeacon); !strings.Contains(b, "pi=") {
		t.Fatalf("supplement should carry a heartbeat, got %q", b)
	}

	// Already echoed and within the half-life -> leave upstream alone.
	c.EnsureCheckIn(ctx, acct)
	if len(header) != 2 {
		t.Fatalf("no repeat request after check-in, got %d", len(header))
	}
}

// Check-in rate limiting (check_in_refused) is not a bad account: inference is still 200, just on the stand-in branch.
// It must be distinguishable from social_login_required, or good accounts get marked error.
func TestCheckInRefusedDetection(t *testing.T) {
	e := mustErr(t, http.StatusForbidden, `{"error":{"type":"check_in_refused","code":"check_in_refused"}}`)
	if !IsCheckInRefused(e) {
		t.Fatal("should be recognized as check_in_refused")
	}
	if e.SocialLoginRequired() {
		t.Fatal("should not be treated as social_login_required")
	}
	if e.AuthFailed() {
		t.Fatal("should not be treated as auth failure")
	}
	// Other 403s must not be misjudged.
	if IsCheckInRefused(mustErr(t, http.StatusForbidden, `{"error":{"code":"social_login_required"}}`)) {
		t.Fatal("social_login_required should not be recognized as check_in_refused")
	}
}

// After check_in_refused the check-in must be silently locked: the 403 still issues a new check_in,
// and without locking needAck makes EnsureCheckIn hit
// /theos again every 30s (checkInMinInterval) — a self-made check-in storm (docs/recon.md §5.1).
func TestEnsureCheckInHonorsRefusalLock(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"type":"check_in_refused","code":"check_in_refused"},`+
			`"check_in":{"nonce":"0123456789abcdef0123456789abcdef","seconds":600}}`)
	})
	acct := &Account{APIKey: "k-refused"}
	ctx := context.Background()
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return hits
	}
	// Bypass the checkInMinInterval (30s) throttle: this case only verifies the lock itself.
	resetAttempt := func() {
		st := c.stateFor(acct)
		c.checkIns.mu.Lock()
		st.attemptAt = time.Time{}
		c.checkIns.mu.Unlock()
	}

	c.EnsureCheckIn(ctx, acct)
	if got := count(); got != 1 {
		t.Fatalf("the first call should trigger /theos, got %d", got)
	}
	until := c.CheckInRefusedUntil(acct)
	if until.IsZero() || time.Until(until) < 5*time.Hour {
		t.Fatalf("should lock for about 6h, remaining %v", time.Until(until))
	}

	resetAttempt()
	c.EnsureCheckIn(ctx, acct)
	if got := count(); got != 1 {
		t.Fatalf("no /theos during the lock, got %d", got)
	}

	// After the lock expires one retry is allowed (if still refused the lock is renewed).
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	st.refusedUntil = time.Now().Add(-time.Second)
	c.checkIns.mu.Unlock()
	resetAttempt()
	c.EnsureCheckIn(ctx, acct)
	if got := count(); got != 2 {
		t.Fatalf("a retry should be allowed after lock expiry, got %d", got)
	}
}

// Lane probing: only a lane accepted by /models counts as a hit, after which all requests carry it automatically.
func TestDetectLanePicksAcceptedLane(t *testing.T) {
	var mu sync.Mutex
	var lanes []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		lane := r.Header.Get(HeaderLane)
		mu.Lock()
		lanes = append(lanes, lane)
		mu.Unlock()
		if lane != LaneVersion {
			w.WriteHeader(http.StatusUpgradeRequired)
			_, _ = io.WriteString(w, `{"error":{"code":"lane_version_unsupported"}}`)
			return
		}
		if r.URL.Path == ModelBasePath+PathModels {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"id":"glm-5.3-flash","name":"GLM","reasoning":true,`+
				`"input":["text"],"contextWindow":1000,"maxTokens":100}],"default":"glm-5.3-flash"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true}`)
	})

	lane, err := c.DetectLane(context.Background(), nil)
	if err != nil {
		t.Fatalf("DetectLane: %v", err)
	}
	if lane != LaneVersion || c.Lane() != LaneVersion {
		t.Fatalf("hit lane = %q / Lane() = %q, want %q", lane, c.Lane(), LaneVersion)
	}

	// Subsequent requests carry the new lane directly.
	if _, err := c.Theos(context.Background(), &Account{APIKey: "k"}); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	mu.Lock()
	last := lanes[len(lanes)-1]
	mu.Unlock()
	if last != LaneVersion {
		t.Fatalf("subsequent request lane = %q, want %q", last, LaneVersion)
	}
}

// Probing must start from the compile-time lane, not try old lanes first.
//
// `/models` was once lenient on old lanes (5 / 6 both 200 in the 0.3.37 era; from 0.3.41, 6 and below
// are always 426); if the candidate sequence started with old values, DetectLane would hit an old lane and the gateway would
// keep impersonating an old client.
func TestDetectLaneStartsAtCompiledLane(t *testing.T) {
	want := laneCandidates()
	if len(want) == 0 || want[0] != LaneVersion {
		t.Fatalf("candidate sequence = %v, first item should be the compile-time lane %q", want, LaneVersion)
	}

	var mu sync.Mutex
	var probed []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		probed = append(probed, r.Header.Get(HeaderLane))
		mu.Unlock()
		// All lanes accepted: probing should stop at the compile-time lane on the first try.
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[]}`)
	})

	lane, err := c.DetectLane(context.Background(), nil)
	if err != nil {
		t.Fatalf("DetectLane: %v", err)
	}
	if lane != LaneVersion {
		t.Fatalf("hit lane = %q, want compile-time lane %q", lane, LaneVersion)
	}
	mu.Lock()
	got := append([]string(nil), probed...)
	mu.Unlock()
	if len(got) != 1 || got[0] != LaneVersion {
		t.Fatalf("probe sequence = %v, should only try the compile-time lane %q", got, LaneVersion)
	}
}

// When all candidate lanes are rejected, return an error and do not change the current lane.
func TestDetectLaneAllRejected(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = io.WriteString(w, `{"error":{"code":"lane_version_unsupported"}}`)
	})
	if _, err := c.DetectLane(context.Background(), nil); err == nil {
		t.Fatal("all candidates rejected should return an error")
	}
	if c.Lane() != LaneVersion {
		t.Fatalf("failure should not change the lane, got %q", c.Lane())
	}
}
