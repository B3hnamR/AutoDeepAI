package deepai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestNewClientIsInferenceShaped locks in "the inference client carries no browser fingerprint".
func TestNewClientIsInferenceShaped(t *testing.T) {
	t.Setenv("DEEPAI_API_ORIGIN", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")

	c := NewClient()
	if c.BrowserFingerprint {
		t.Fatal("NewClient must be inference-shaped (BrowserFingerprint=false)")
	}
	if c.Origin != DefaultOrigin {
		t.Fatalf("default Origin = %q, want %q", c.Origin, DefaultOrigin)
	}
	if c.Machine == "" {
		t.Fatal("TestMain set DEEPAI_MACHINE_ID, Machine must not be empty")
	}
	if len(c.Instance) != 32 || strings.Trim(c.Instance, "0123456789abcdef") != "" {
		t.Fatalf("Instance = %q, want 32 lowercase hex chars", c.Instance)
	}
	if c.HTTP == nil || c.HTTP.Transport == nil {
		t.Fatal("HTTP client / transport not initialized")
	}
	if c.checkIns == nil {
		t.Fatal("check-in store not initialized")
	}
	if NewClient().Instance == c.Instance {
		t.Fatal("each process/client should generate an independent instance number")
	}
}

// TestOriginOverrideValidation only accepts http/https overrides with a host.
func TestOriginOverrideValidation(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", DefaultOrigin},
		{"   ", DefaultOrigin},
		{"http://127.0.0.1:9999", "http://127.0.0.1:9999"},
		{"http://127.0.0.1:9999/", "http://127.0.0.1:9999"}, // strip trailing slash
		{"https://staging.example.com/", "https://staging.example.com"},
		{"ftp://example.com", DefaultOrigin}, // unsupported scheme
		{"https://", DefaultOrigin},          // no host
		{"://bad", DefaultOrigin},            // parse failure
		{"api.deepai.org", DefaultOrigin},    // no scheme
	}
	for _, c := range cases {
		t.Setenv("DEEPAI_API_ORIGIN", c.raw)
		if got := NewClientWithFingerprint("", "").Origin; got != c.want {
			t.Errorf("DEEPAI_API_ORIGIN=%q -> Origin=%q, want %q", c.raw, got, c.want)
		}
	}
}

func TestNewClientWithFingerprintKeepsBrowserShape(t *testing.T) {
	c := NewClientWithFingerprint("", "  Chrome/120  ")
	if !c.BrowserFingerprint {
		t.Fatal("registration-path client should carry a browser fingerprint")
	}
	if c.UserAgent != "Chrome/120" {
		t.Fatalf("UserAgent should be trimmed, got %q", c.UserAgent)
	}
	if NewClientWithProxy("").BrowserFingerprint {
		t.Fatal("NewClientWithProxy must also be inference-shaped")
	}
}

func TestProxyWiring(t *testing.T) {
	t.Setenv("DEEPAI_API_ORIGIN", "")

	// Valid proxy: written into the transport Proxy function.
	c := NewClientWithProxy("http://user:pw@10.0.0.9:8080")
	if c.Proxy != "http://user:pw@10.0.0.9:8080" {
		t.Fatalf("Proxy field = %q (kept as-is, local only)", c.Proxy)
	}
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T", c.HTTP.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("transport.Proxy not set")
	}
	got, err := tr.Proxy(httptest.NewRequest(http.MethodGet, "https://api.deepai.org/x", nil))
	if err != nil {
		t.Fatalf("Proxy func: %v", err)
	}
	if got == nil || got.Host != "10.0.0.9:8080" {
		t.Fatalf("Proxy routed to %v, want 10.0.0.9:8080", got)
	}
	if got.User != nil && got.User.String() != "user:pw" {
		t.Fatalf("Proxy credentials lost: %v", got.User)
	}

	// Invalid proxy: must not break the transport (falls back to the env proxy).
	bad := NewClientWithProxy("://nope")
	trBad := bad.HTTP.Transport.(*http.Transport)
	if trBad.Proxy == nil {
		t.Fatal("transport.Proxy should keep the default implementation on an invalid proxy")
	}
}

func TestSignInURL(t *testing.T) {
	c := NewClientWithFingerprint("", "")
	c.Origin = "https://gw.example.com"

	raw := c.SignInURL("st ate&1", 10087, "")
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("failed to parse SignInURL: %v", err)
	}
	if want := ModelBasePath + PathSignIn; u.Path != want {
		t.Fatalf("path = %q, want %q", u.Path, want)
	}
	q := u.Query()
	if q.Get("state") != "st ate&1" {
		t.Fatalf("state not escaped/restored correctly: %q", q.Get("state"))
	}
	if q.Get("port") != "10087" {
		t.Fatalf("port = %q", q.Get("port"))
	}
	if !strings.HasPrefix(raw, "https://gw.example.com"+ModelBasePath+PathSignIn+"?") {
		t.Fatalf("bad absolute address prefix: %q", raw)
	}
	if q.Has(PKCEParamChallenge) || q.Has(PKCEMethodParam) {
		t.Fatalf("empty challenge should mean no PKCE params: %q", raw)
	}
}

// TestSignInURLWithPKCE matches the desktop 0.3.45 sign-in shape: send both S256 params together.
func TestSignInURLWithPKCE(t *testing.T) {
	c := NewClientWithFingerprint("", "")
	c.Origin = "https://gw.example.com"

	verifier, challenge, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	if len(verifier) != 43 || len(challenge) != 43 {
		t.Fatalf("verifier / challenge length = %d / %d, want 43 / 43", len(verifier), len(challenge))
	}
	if want := PKCEChallenge(verifier); challenge != want {
		t.Fatalf("challenge = %q, want %q", challenge, want)
	}
	if !ValidPKCEVerifier(verifier) {
		t.Fatalf("generated verifier invalid: %q", verifier)
	}

	raw := c.SignInURL("state-hex", 10087, challenge)
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("failed to parse SignInURL: %v", err)
	}
	q := u.Query()
	if q.Get(PKCEParamChallenge) != challenge {
		t.Fatalf("%s = %q, want %q", PKCEParamChallenge, q.Get(PKCEParamChallenge), challenge)
	}
	if q.Get(PKCEMethodParam) != PKCEMethodS256 {
		t.Fatalf("%s = %q, want S256", PKCEMethodParam, q.Get(PKCEMethodParam))
	}
}

// TestSignInURLPinsProductionOrigin matches desktop 0.3.50–0.3.53:
// the browser sign-in page for both production domains (api.deepai.org / api2.deepai.org) is pinned to api.deepai.org,
// while non-production overrides (test stubs / self-hosted gateways) are kept as-is.
func TestSignInURLPinsProductionOrigin(t *testing.T) {
	cases := []struct {
		origin string
		want   string
	}{
		{DefaultOrigin, DefaultOrigin},
		{AlternateOrigin, DefaultOrigin},
		{"https://API2.DEEPAI.ORG/", DefaultOrigin},
		{"https://API.DEEPAI.ORG/", DefaultOrigin},
		{"http://127.0.0.1:9999", "http://127.0.0.1:9999"},
		{"https://gw.example.com/", "https://gw.example.com"},
	}
	for _, tc := range cases {
		c := NewClientWithFingerprint("", "")
		c.Origin = tc.origin
		got := c.SignInURL("st", 10087, "")
		wantPrefix := tc.want + ModelBasePath + PathSignIn + "?"
		if !strings.HasPrefix(got, wantPrefix) {
			t.Errorf("Origin=%q -> SignInURL=%q, want prefix %q", tc.origin, got, wantPrefix)
		}
	}
}

// TestValidPKCEVerifier covers format validation (upstream validates the challenge as 43-char base64url).
func TestValidPKCEVerifier(t *testing.T) {
	if ValidPKCEVerifier("xx") {
		t.Fatal("a too-short verifier should be invalid")
	}
	if ValidPKCEVerifier(strings.Repeat("!", 43)) {
		t.Fatal("a 43-char string with non-base64url chars should be invalid")
	}
	// 43 valid base64url chars decode to exactly 32 bytes, the same shape as a real verifier.
	if !ValidPKCEVerifier(strings.Repeat("a", 43)) {
		t.Fatal("43 base64url chars should be valid")
	}
	ok := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	if !ValidPKCEVerifier(ok) {
		t.Fatalf("base64url of 32 zero bytes (43 chars) should be valid: %q", ok)
	}
}

// TestPostJSONEndpoints covers both WebSearch / FindService pass-through paths.
func TestPostJSONEndpoints(t *testing.T) {
	type call struct {
		path string
		body string
		key  string
		lane string
	}
	var got call
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = call{
			path: r.URL.Path,
			body: string(b),
			key:  r.Header.Get(HeaderKeyName),
			lane: r.Header.Get(HeaderLane),
		}
		_, _ = io.WriteString(w, `{"results":[1,2]}`)
	})

	acct := &Account{APIKey: "sk-up"}
	payload := []byte(`{"query":"golang","num_results":3}`)

	out, err := c.WebSearch(context.Background(), acct, payload)
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if string(out) != `{"results":[1,2]}` {
		t.Fatalf("response should pass through as-is, got %s", out)
	}
	if got.path != ModelBasePath+PathWebSearch {
		t.Fatalf("path = %q", got.path)
	}
	if got.body != string(payload) {
		t.Fatalf("request body should pass through byte-for-byte, got %q", got.body)
	}
	if got.key != "sk-up" || got.lane != LaneVersion {
		t.Fatalf("auth/lane header missing: key=%q lane=%q", got.key, got.lane)
	}

	out, err = c.FindService(context.Background(), acct, []byte(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("FindService: %v", err)
	}
	if got.path != ModelBasePath+PathFindService {
		t.Fatalf("FindService path = %q", got.path)
	}
	if string(out) != `{"results":[1,2]}` {
		t.Fatalf("FindService response should pass through as-is, got %s", out)
	}
}

func TestPostJSONPropagatesHTTPError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"session_busy","message":"model busy"}}`)
	})

	_, err := c.WebSearch(context.Background(), &Account{APIKey: "k"}, []byte(`{}`))
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("want *HTTPError, got %T: %v", err, err)
	}
	if he.Op != "web search" || he.Status != http.StatusServiceUnavailable {
		t.Fatalf("error metadata = %+v", he)
	}
	if he.Code() != CodeSessionBusy || !strings.Contains(he.Error(), "model busy") {
		t.Fatalf("error code/text lost: %v", he)
	}

	if _, err := c.FindService(context.Background(), nil, []byte(`{}`)); !errors.As(err, &he) || he.Op != "service search" {
		t.Fatalf("FindService Op should be \"service search\", got %v", err)
	}
}

func TestTranscribe(t *testing.T) {
	var (
		gotPath   string
		gotKey    string
		gotField  string
		gotFile   string
		gotFileCT string
		gotFileB  string
	)
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("api-key")
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data; boundary=") {
			t.Errorf("Content-Type = %q", r.Header.Get("Content-Type"))
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
		}
		fhs := r.MultipartForm.File["voiceRecording"]
		if len(fhs) != 1 {
			t.Fatalf("voiceRecording file count = %d", len(fhs))
		}
		gotField = "voiceRecording"
		gotFile = fhs[0].Filename
		gotFileCT = fhs[0].Header.Get("Content-Type")
		f, err := fhs[0].Open()
		if err != nil {
			t.Fatalf("failed to open upload file: %v", err)
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		gotFileB = string(b)
		_, _ = io.WriteString(w, `{"text":"  hello world  "}`)
	})

	acct := &Account{APIKey: "sk-voice"}
	text, err := c.Transcribe(context.Background(), acct, `re"c.webm`, "audio/webm", []byte("RIFFdata"))
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "hello world" {
		t.Fatalf("transcription text should be trimmed, got %q", text)
	}
	if gotPath != PathSpeechToText {
		t.Fatalf("path = %q, want %q", gotPath, PathSpeechToText)
	}
	if gotKey != "sk-voice" {
		t.Fatalf("api-key header = %q", gotKey)
	}
	if gotField != "voiceRecording" || gotFile != `re"c.webm` {
		// The parser unescapes \" back to ", so this compares the original filename.
		t.Fatalf("field/filename = %q / %q", gotField, gotFile)
	}
	if gotFileCT != "audio/webm" || gotFileB != "RIFFdata" {
		t.Fatalf("file type/content = %q / %q", gotFileCT, gotFileB)
	}
}

func TestTranscribeDefaults(t *testing.T) {
	var filename, contentType string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("ParseMultipartForm: %v", err)
		}
		fh := r.MultipartForm.File["voiceRecording"][0]
		filename = fh.Filename
		contentType = fh.Header.Get("Content-Type")
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	})

	// Empty filename / type should fall back to webm defaults; no account should mean no api-key header.
	if _, err := c.Transcribe(context.Background(), nil, "", "", []byte("x")); err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if filename != "rec.webm" || contentType != "audio/webm" {
		t.Fatalf("defaults = %q / %q", filename, contentType)
	}
}

func TestTranscribeErrors(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})

	if _, err := c.Transcribe(context.Background(), nil, "", "", nil); err == nil ||
		!strings.Contains(err.Error(), "audio content is empty") {
		t.Fatalf("empty audio should error, got %v", err)
	}
	if _, err := c.Transcribe(context.Background(), nil, "", "", make([]byte, 8<<20+1)); err == nil ||
		!strings.Contains(err.Error(), "8 MB") {
		t.Fatalf("oversized audio should error, got %v", err)
	}

	_, err := c.Transcribe(context.Background(), nil, "a.webm", "audio/webm", []byte("x"))
	var he *HTTPError
	if !errors.As(err, &he) || he.Op != "speech-to-text" || he.Status != http.StatusInternalServerError {
		t.Fatalf("want speech-to-text HTTPError, got %v", err)
	}
}

func TestTranscribeBadResponses(t *testing.T) {
	body := ""
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	})

	body = `not json`
	if _, err := c.Transcribe(context.Background(), nil, "a.webm", "audio/webm", []byte("x")); err == nil ||
		!strings.Contains(err.Error(), "failed to parse") {
		t.Fatalf("invalid JSON should report a parse failure, got %v", err)
	}

	body = `{"text":"   "}`
	if _, err := c.Transcribe(context.Background(), nil, "a.webm", "audio/webm", []byte("x")); err == nil ||
		!strings.Contains(err.Error(), "returned no transcription text") {
		t.Fatalf("empty transcription should error, got %v", err)
	}
}

func TestExchangeCode(t *testing.T) {
	var gotPath, gotBody, gotKey, gotCT string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.URL.Path, string(b)
		gotKey = r.Header.Get(HeaderKeyName)
		gotCT = r.Header.Get("Content-Type")
		_, _ = io.WriteString(w, `{"api_key":"sk-new","username":"alice","is_pro":true}`)
	})

	cred, err := c.ExchangeCode(context.Background(), "auth-code-1", "")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if cred.APIKey != "sk-new" || cred.Username != "alice" || !cred.IsPro {
		t.Fatalf("credential parse error: %+v", cred)
	}
	if gotPath != ModelBasePath+PathExchange {
		t.Fatalf("path = %q", gotPath)
	}
	if gotBody != `{"code":"auth-code-1"}` {
		t.Fatalf("request body = %q", gotBody)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type = %q", gotCT)
	}
	if gotKey != "" {
		t.Fatalf("key exchange should carry no Api-Key (none yet), got %q", gotKey)
	}
}

// TestExchangeCodeWithPKCE matches desktop 0.3.53: PKCE redemption prefers exchange/v2/ with the paired code_verifier.
func TestExchangeCodeWithPKCE(t *testing.T) {
	var (
		gotPath string
		gotBody map[string]string
	)
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = nil
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Errorf("request body is not a JSON object: %s", b)
		}
		_, _ = io.WriteString(w, `{"api_key":"sk-new","username":"alice","is_pro":true}`)
	})

	verifier, challenge, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	if _, err := c.ExchangeCode(context.Background(), "auth-code-2", verifier); err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if gotPath != ModelBasePath+PathExchangeV2 {
		t.Fatalf("PKCE redemption should prefer %q, got %q", ModelBasePath+PathExchangeV2, gotPath)
	}
	if gotBody["code"] != "auth-code-2" {
		t.Fatalf("code = %q", gotBody["code"])
	}
	if gotBody[PKCEParamVerifier] != verifier {
		t.Fatalf("%s = %q, want %q", PKCEParamVerifier, gotBody[PKCEParamVerifier], verifier)
	}
	if PKCEChallenge(gotBody[PKCEParamVerifier]) != challenge {
		t.Fatal("the returned verifier does not pair with the challenge issued earlier")
	}
}

// TestExchangeCodePKCEFallbackOn404 verifies a first-round 404 on v2/ immediately falls back to the old /exchange/ path.
func TestExchangeCodePKCEFallbackOn404(t *testing.T) {
	var paths []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == ModelBasePath+PathExchangeV2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"api_key":"sk-v1","username":"bob","is_pro":false}`)
	})

	cred, err := c.ExchangeCode(context.Background(), "auth-code-404", "verifier-123")
	if err != nil {
		t.Fatalf("404 fallback to the old path should succeed, got err=%v", err)
	}
	if cred.APIKey != "sk-v1" {
		t.Fatalf("APIKey = %q", cred.APIKey)
	}
	wantPaths := []string{ModelBasePath + PathExchangeV2, ModelBasePath + PathExchange}
	if len(paths) != len(wantPaths) || paths[0] != wantPaths[0] || paths[1] != wantPaths[1] {
		t.Fatalf("request path sequence = %v, want %v", paths, wantPaths)
	}
}

// TestExchangeCodePKCERetries409And5xx verifies PKCE v2 redemption retries 409/5xx at most 2 times (3 attempts total),
// while 400 or the no-PKCE old path do not retry.
func TestExchangeCodePKCERetries409And5xx(t *testing.T) {
	oldBase := exchangeRetryBase
	exchangeRetryBase = time.Millisecond
	t.Cleanup(func() { exchangeRetryBase = oldBase })

	t.Run("v2 409->503->200 succeeds after retries", func(t *testing.T) {
		var calls int
		statuses := []int{http.StatusConflict, http.StatusServiceUnavailable, http.StatusOK}
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != ModelBasePath+PathExchangeV2 {
				t.Errorf("retries should always hit v2/, got %q", r.URL.Path)
			}
			st := statuses[calls]
			calls++
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = io.WriteString(w, `{"api_key":"sk-ok","username":"u","is_pro":false}`)
			}
		})
		cred, err := c.ExchangeCode(context.Background(), "code-retry", "verifier-abc")
		if err != nil {
			t.Fatalf("the 3rd attempt should return credentials, got err=%v", err)
		}
		if cred.APIKey != "sk-ok" || calls != 3 {
			t.Fatalf("APIKey=%q calls=%d, want sk-ok / 3", cred.APIKey, calls)
		}
	})

	t.Run("v2 repeated 502 errors after at most 3 attempts", func(t *testing.T) {
		var calls int
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":{"message":"bad gateway"}}`)
		})
		_, err := c.ExchangeCode(context.Background(), "code-502", "verifier-abc")
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadGateway {
			t.Fatalf("want 502 HTTPError, got %v", err)
		}
		if calls != 3 {
			t.Fatalf("want 3 attempts total (first + 2 retries), got %d", calls)
		}
	})

	t.Run("v2 400 does not retry", func(t *testing.T) {
		var calls int
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusBadRequest)
		})
		_, err := c.ExchangeCode(context.Background(), "code-400", "verifier-abc")
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadRequest || calls != 1 {
			t.Fatalf("400 should not retry: err=%v calls=%d", err, calls)
		}
	})

	t.Run("no-PKCE old path 503 does not retry", func(t *testing.T) {
		var calls int
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path != ModelBasePath+PathExchange {
				t.Errorf("no PKCE should hit the old path directly, got %q", r.URL.Path)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		_, err := c.ExchangeCode(context.Background(), "code-legacy", "")
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable || calls != 1 {
			t.Fatalf("old path 503 should not retry: err=%v calls=%d", err, calls)
		}
	})

	t.Run("ctx cancel during backoff aborts immediately", func(t *testing.T) {
		exchangeRetryBase = 5 * time.Second
		t.Cleanup(func() { exchangeRetryBase = time.Millisecond })
		ctx, cancel := context.WithCancel(context.Background())
		var calls int
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusServiceUnavailable)
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancel()
			}()
		})
		_, err := c.ExchangeCode(ctx, "code-cancel", "verifier-abc")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("no retries after cancel, got calls=%d", calls)
		}
	})
}

func TestExchangeCodeRejectsBadKey(t *testing.T) {
	body := ""
	status := http.StatusOK
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})

	cases := []struct {
		name string
		body string
		want string
	}{
		{"missing api_key", `{"username":"x"}`, "missing a valid API Key"},
		{"api_key has newline", "{\"api_key\":\"sk-a\\nb\"}", "missing a valid API Key"},
		{"invalid JSON", `{`, "failed to parse"},
	}
	for _, cs := range cases {
		body = cs.body
		_, err := c.ExchangeCode(context.Background(), "code", "")
		if err == nil || !strings.Contains(err.Error(), cs.want) {
			t.Errorf("%s: err=%v, want to contain %q", cs.name, err, cs.want)
		}
	}

	status = http.StatusForbidden
	body = `{"error":{"code":"auth_required","message":"bad code"}}`
	_, err := c.ExchangeCode(context.Background(), "code", "")
	var he *HTTPError
	if !errors.As(err, &he) || he.Op != "login key exchange" || he.Status != http.StatusForbidden {
		t.Fatalf("want login key exchange HTTPError, got %v", err)
	}
}

func TestEscapeQuotes(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"plain", "plain"},
		{`a"b`, `a\"b`},
		{`a\b`, `a\\b`},
		{`a\"b`, `a\\\"b`},
	}
	for _, c := range cases {
		if got := escapeQuotes(c.in); got != c.want {
			t.Errorf("escapeQuotes(%q)=%q, want %q", c.in, got, c.want)
		}
	}
}

// TestErrorClassificationHelpers covers two previously untested predicates.
func TestErrorClassificationHelpers(t *testing.T) {
	if !mustErr(t, 403, `{"error":{"code":"email_unverified"}}`).EmailUnverified() {
		t.Fatal("email_unverified should classify as email unverified")
	}
	for _, body := range []string{`{}`, `{"error":{"code":"auth_required"}}`, `not-json`} {
		if mustErr(t, 403, body).EmailUnverified() {
			t.Fatalf("body=%s should not classify as email unverified", body)
		}
	}
	if (*HTTPError)(nil) == nil {
		_ = 0 // only to make the nil check explicit
	}

	social := mustErr(t, 403, `{"error":{"code":"social_login_required"}}`)
	if !social.SocialLoginRequired() || !IsSocialLoginRequired(social) {
		t.Fatal("social_login_required should be recognized")
	}
	if !IsSocialLoginRequired(fmt.Errorf("wrapped: %w", social)) {
		t.Fatal("IsSocialLoginRequired should see through error wrapping")
	}
	if IsSocialLoginRequired(errors.New("plain error")) {
		t.Fatal("a plain error should not classify as social_login_required")
	}
	if IsSocialLoginRequired(nil) {
		t.Fatal("nil should not classify as social_login_required")
	}
	if social.EmailUnverified() {
		t.Fatal("social_login_required is not email_unverified")
	}
}

func TestUsageSummaryErrors(t *testing.T) {
	status := http.StatusOK
	body := ""
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		if r.Header.Get("User-Agent") != "node" {
			t.Errorf("the usage endpoint should keep the Node fetch UA, got %q", r.Header.Get("User-Agent"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	// The usage endpoint is on the inference path: after switching to inference shape the UA should be node (registration shape carries a Chrome UA).
	c.BrowserFingerprint = false

	body = `{"is_pro":true,"plan":"pro","credits_remaining":12.5}`
	got, err := c.UsageSummary(context.Background(), &Account{APIKey: "k"})
	if err != nil {
		t.Fatalf("UsageSummary: %v", err)
	}
	if !got.IsPro || got.Plan != "pro" || got.CreditsRemaining != 12.5 {
		t.Fatalf("usage parse error: %+v", got)
	}

	status = http.StatusUnauthorized
	body = `{"error":{"code":"auth_required"}}`
	_, err = c.UsageSummary(context.Background(), &Account{APIKey: "k"})
	var he *HTTPError
	if !errors.As(err, &he) || he.Op != "usage query" {
		t.Fatalf("want usage query HTTPError, got %v", err)
	}

	status = http.StatusOK
	body = `{`
	if _, err := c.UsageSummary(context.Background(), nil); err == nil ||
		!strings.Contains(err.Error(), "failed to parse usage response") {
		t.Fatalf("invalid JSON should report a parse failure, got %v", err)
	}

	// Readable JSON is success; missing fields are not an error.
	body = `{}`
	if got, err := c.UsageSummary(context.Background(), nil); err != nil || got == nil {
		t.Fatalf("an empty object should also succeed: %+v / %v", got, err)
	}
}
