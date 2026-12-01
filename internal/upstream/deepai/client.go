package deepai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"autodeepai/internal/platform/configenv"
	"autodeepai/internal/platform/machine"
	"autodeepai/internal/upstream/proxy"
	"autodeepai/internal/upstream/proxychain"
)

// File layout (internal/deepai):
//   - client.go    Client construction, proxy transport, common headers, runtime config and do()
//   - lane.go      lane candidate sequence and /models probing (DetectLane)
//   - endpoints.go upstream business endpoints (FetchModels / OpenModel / Theos / Usage / Search / Transcribe)
//   - oauth.go     browser sign-in URL (SignInURL) and PKCE /exchange/v2/ redemption retries
//   - checkin.go   /theos check-in state machine and heartbeat header
//   - proof.go     X-DeepAI-Code-Proof self-proof header (off / random / helper)
//   - pkce.go      RFC 7636 PKCE verifier / S256 challenge

// maxJSONBytes caps upstream JSON response size (model catalog / quota / search).
const maxJSONBytes = 8 << 20

// RetryAfter parses the Retry-After header (seconds), defaulting to fallback (clamped to [1, 30]).
func RetryAfter(resp *http.Response, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if raw == "" {
		return fallback
	}
	var secs int
	if _, err := fmt.Sscanf(raw, "%d", &secs); err != nil {
		return fallback
	}
	if secs < 1 {
		secs = 1
	}
	if secs > 30 {
		secs = 30
	}
	return time.Duration(secs) * time.Second
}

// transientMarkers are known "egress/network hiccup" error signatures.
var transientMarkers = []string{
	"no exit node",
	"unexpected eof",
	"tls handshake timeout",
	"connection reset",
	"connection refused",
	"broken pipe",
	"i/o timeout",
	"timeout awaiting response",
	"temporary failure in name resolution",
}

// IsTransient reports whether an error is a transient fault where "trying again may succeed".
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var he *HTTPError
	if errors.As(err, &he) {
		switch he.Status {
		case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
			return true
		}
		return he.Status >= 500
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range transientMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// Client is the DeepAI upstream client.
//
// One Client can serve many accounts (reused bucketed by proxy); check-in state is
// isolated by API Key.
type Client struct {
	Origin    string
	HTTP      *http.Client
	Machine   string
	UserAgent string
	Proxy     string

	// ProxyInvalid non-nil means the Proxy string failed to parse and the transport has no dedicated egress.
	ProxyInvalid error

	// When Runtime is non-nil, lane and check-in budget are read live per request
	// (pull-based source of truth); nil falls back to instance fields (SetLane / CheckInBudget).
	Runtime RuntimeSource

	// lane is the currently used Theos lane version (atomic); zero value means the compile-time LaneVersion.
	lane atomic.Value

	// Instance is a process-level instance number (16 random bytes as hex), sent with every JSON request.
	Instance string

	// BrowserFingerprint decides whether to carry the account's browser fingerprint headers upstream.
	// The inference shape is always false (matching the desktop Node fetch).
	BrowserFingerprint bool

	// CheckInBudget is the wait budget for synchronous check-in before inference (0 = default 10s).
	CheckInBudget time.Duration

	// LaneHook is called when /theos successfully parses lane_version (may be nil),
	// to observe drift of "upstream lane > gateway compile-time lane".
	LaneHook func(int)

	// Proof decides whether / how to send X-DeepAI-Code-Proof (off / random / helper).
	Proof ProofConfig

	// checkIns caches each API Key's check-in challenge and heartbeat time.
	checkIns *checkInStore
}

// NewClient builds an upstream client (reads the environment proxy by default).
func NewClient() *Client { return inferClient(NewClientWithFingerprint("", "")) }

// NewClientWithProxy builds an upstream client through the given proxy.
func NewClientWithProxy(proxyRaw string) *Client {
	return inferClient(NewClientWithFingerprint(proxyRaw, ""))
}

func inferClient(c *Client) *Client {
	c.BrowserFingerprint = false
	return c
}

// NewClientWithFingerprint builds an upstream client with a proxy and User-Agent.
func NewClientWithFingerprint(proxyRaw, userAgent string) *Client {
	origin := strings.TrimRight(configenv.Or("DEEPAI_API_ORIGIN", DefaultOrigin), "/")
	if u, err := url.Parse(origin); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		origin = DefaultOrigin
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	proxyRaw = strings.TrimSpace(proxyRaw)
	proxyURL, proxyErr := proxy.Parse(proxyRaw)
	if proxyRaw == "" {
		proxyErr = nil
	}
	if proxyErr == nil && proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
		proxychain.Configure(transport, proxyURL)
	}
	var roundTripper http.RoundTripper = transport
	if proxyErr == nil && proxyURL != nil {
		roundTripper = proxychain.WithDirectFallback(transport, proxyURL)
	}
	return &Client{
		Origin:             origin,
		Machine:            machine.ID(),
		UserAgent:          strings.TrimSpace(userAgent),
		Proxy:              proxyRaw,
		ProxyInvalid:       proxyErr,
		Instance:           newInstanceID(),
		Proof:              ProofConfigFromEnv(),
		BrowserFingerprint: true,
		checkIns:           newCheckInStore(),
		HTTP: &http.Client{
			Transport: roundTripper,
			// Upstream 302-redirects to the login page; following it only hides the auth failure.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// ModelURL returns the full address under /deepai_code.
func (c *Client) ModelURL(path string) string { return c.Origin + ModelBasePath + path }

// RootURL returns the full address at the root path.
func (c *Client) RootURL(path string) string { return c.Origin + path }

// desktopInferenceHeaders replicates the desktop Node fetch (undici) default request headers.
var desktopInferenceHeaders = map[string]string{
	"User-Agent":      "node",
	"Accept":          "*/*",
	"Accept-Language": "*",
	"Sec-Fetch-Mode":  "cors",
}

// machineFingerprint returns the machine fingerprint the account should use (account-level first).
func (c *Client) machineFingerprint(acct *Account) string {
	fp := c.Machine
	if acct != nil && acct.MachineID != "" {
		if derived := machine.Fingerprint(acct.MachineID); derived != "" {
			fp = derived
		}
	}
	return fp
}

// commonHeaders writes the common headers for all upstream JSON requests.
func (c *Client) commonHeaders(req *http.Request, acct *Account) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderLane, c.laneVersion())
	if c.Instance != "" {
		req.Header.Set(HeaderInstance, c.Instance)
	}
	if machineFP := c.machineFingerprint(acct); machineFP != "" {
		req.Header.Set(HeaderMachine, machineFP)
	}

	if !c.BrowserFingerprint {
		for k, v := range desktopInferenceHeaders {
			req.Header.Set(k, v)
		}
	} else {
		req.Header.Set("Accept", "application/json")
		ua := c.UserAgent
		if acct != nil && acct.UserAgent != "" {
			ua = acct.UserAgent
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		if acct != nil {
			if acct.AcceptLanguage != "" {
				req.Header.Set("Accept-Language", acct.AcceptLanguage)
			}
			if acct.SecCHUA != "" {
				req.Header.Set("sec-ch-ua", acct.SecCHUA)
				req.Header.Set("sec-ch-ua-mobile", "?0")
			}
			if acct.Platform != "" {
				req.Header.Set("sec-ch-ua-platform", acct.Platform)
			}
		}
	}
	if acct != nil && acct.APIKey != "" {
		req.Header.Set(HeaderKeyName, acct.APIKey)
	}
}

// RuntimeConfig is the two upstream parameters tunable at runtime.
type RuntimeConfig struct {
	Lane          string
	CheckInBudget time.Duration
}

// RuntimeSource returns the current runtime config (called once per request, must be cheap).
type RuntimeSource func() RuntimeConfig

// SetLane sets the current lane (empty string = use the compile-time default).
func (c *Client) SetLane(lane string) {
	c.lane.Store(strings.TrimSpace(lane))
}

// laneVersion returns the lane version to send with this request (Runtime → SetLane → compile-time LaneVersion).
func (c *Client) laneVersion() string {
	if c.Runtime != nil {
		if v := strings.TrimSpace(c.Runtime().Lane); v != "" {
			return v
		}
	}
	if v, ok := c.lane.Load().(string); ok && v != "" {
		return v
	}
	return LaneVersion
}

// Lane returns the currently effective lane version.
func (c *Client) Lane() string { return c.laneVersion() }

// do sends the request and returns the response as-is (caller closes Body); all 3xx normalize to 401.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 3 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, &HTTPError{
			Op:     "upstream auth",
			Status: http.StatusUnauthorized,
			Body: fmt.Appendf(nil,
				`{"error":{"type":%q,"code":%q,"message":"upstream redirected the request to the login page (API key invalid or expired, status=%d)"}}`,
				CodeAuthRequired, CodeAuthRequired, resp.StatusCode),
		}
	}
	return resp, nil
}
