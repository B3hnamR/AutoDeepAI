package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"autodeepai/internal/platform/logx"
	"autodeepai/internal/upstream/deepai"
	"autodeepai/internal/upstream/proxy"
)

// Egress proxy health tracking and availability probing.
//
//
// Production shape (2026-11-22, 16 accounts each bound to one residential proxy): nearly all failures happen on the proxy side - `Gateway Timeout` (504), `unexpected EOF`, `context deadline
// exceeded` - while the accounts themselves are fine. The right handling is "switch egress", not "discard the account",
// so only consecutive proxy failures are tracked here, with no account-level penalties.

// noteProxyResult records one egress result: ok=true means an upstream response was actually obtained
// (even 4xx/5xx - that already proves DNS/TCP/TLS/CONNECT all work).
func (s *Server) noteProxyResult(acct *deepai.Account, ok bool) {
	if s == nil || s.proxyHealth == nil || acct == nil {
		return
	}
	key := proxyKey(acct)
	if key == "" {
		return // direct connections have no observable egress
	}
	s.proxyHealth.Report(key, ok)
}

// proxyCooling reports whether the account's bound egress is in a cooling window.
func (s *Server) proxyCooling(acct *deepai.Account) bool {
	if s == nil || s.proxyHealth == nil || acct == nil {
		return false
	}
	return s.proxyHealth.Cooling(proxyKey(acct))
}

// avoidCoolingProxy is the predicate passed to PickAvoiding: accounts with cooling egress go to the end of the candidate list.
func (s *Server) avoidCoolingProxy(a *deepai.Account) bool { return s.proxyCooling(a) }

// ProxyCoolingCount returns the number of egress nodes currently cooling (for overview / diagnostics).
func (s *Server) ProxyCoolingCount() int {
	if s == nil || s.proxyHealth == nil {
		return 0
	}
	return s.proxyHealth.CoolingCount()
}

// proxyKey is the egress ledger key: the raw proxy string (different credentials must not be mixed in stats).
func proxyKey(acct *deepai.Account) string {
	if acct == nil {
		return ""
	}
	return strings.TrimSpace(acct.Proxy)
}

// Egress availability probing.
//
//
// Why it exists: when a proxy string lacked a scheme, the old implementation silently fell back to the global proxy (see
// the comment on deepai.NewClientWithFingerprint). After the parsing fix, a batch of residential proxies "never actually used" would suddenly take effect - production cannot gamble on them, so a CONNECT probe
// confirms the path to the upstream first, and **a dedicated egress is enabled only after a passing probe**; unknown / failed proxies keep the
// global egress (same as before the fix), so one bad proxy cannot break requests.

const (
	// proxyProbeTTL is how long a probe verdict is cached: proxy health is a minute-scale fact.
	proxyProbeTTL = 10 * time.Minute
	// proxyProbeTimeout is the budget for one egress pre-check (shared by CONNECT + one real GET).
	//
	// 6s is too short: residential proxy cold starts measured 6-8s (bundle-5 timed out entirely on first use, re-probed at 1.1-4.4s;
	// bundle-7's two usable ones took 6.1s / 7.7s), which would be misjudged as unusable. The pre-check runs entirely in the background,
	// and being a bit generous only costs one extra wait, affecting no requests.
	proxyProbeTimeout = 14 * time.Second
)

type probeEntry struct {
	ok bool
	at time.Time
}

// exitProber caches egress availability pre-check verdicts and deduplicates in-flight probes (zero value usable).
type exitProber struct {
	mu       sync.Mutex
	entries  map[string]probeEntry
	inflight map[string]bool
}

// check returns whether the egress is known usable, and whether the caller should start a background pre-check.
func (p *exitProber) check(key string) (usable, startProbe bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, seen := p.entries[key]
	fresh := seen && time.Since(e.at) < proxyProbeTTL
	if !fresh && !p.inflight[key] {
		if p.inflight == nil {
			p.inflight = map[string]bool{}
		}
		p.inflight[key] = true
		return false, true
	}
	return fresh && e.ok, false
}

func (p *exitProber) record(key string, ok bool) {
	p.mu.Lock()
	if p.entries == nil {
		p.entries = map[string]probeEntry{}
	}
	p.entries[key] = probeEntry{ok: ok, at: time.Now()}
	delete(p.inflight, key)
	p.mu.Unlock()
}

// proxyUsable reports whether the account's dedicated egress is currently usable (with caching and background probing).
func (s *Server) proxyUsable(acct *deepai.Account) bool {
	key := proxyKey(acct)
	if key == "" {
		return false
	}
	usable, start := s.proxyProbe.check(key)
	if start {
		go s.probeProxy(key)
	}
	// Not yet probed / never succeeded: keep the global egress so requests are not pushed onto an unverified proxy.
	return usable
}

// probeProxy runs one egress pre-check in the background and caches the result.
//
//  1. CONNECT to the upstream host:443 - proves the TCP/TLS/proxy tunnel works;
//  2. actually send one `GET /deepai_code/theos` through the egress (no Api-Key) - proves this egress IP
//     is not blocked by the upstream WAF. Learned 2026-11-22: all 6 new egress nodes passed CONNECT, but 3 of them
//     returned `403 <html>nginx/1.24.0` on the first request; only a real request can tell them apart.
func (s *Server) probeProxy(key string) {
	target := s.upstreamTarget()
	ctx, cancel := context.WithTimeout(context.Background(), proxyProbeTimeout)
	defer cancel()
	err := s.probeExit(ctx, key)

	s.proxyProbe.record(key, err == nil)

	if err != nil {
		logx.Warn("egress proxy probe failed (keeping the global egress)", "proxy", proxy.ProxyLabel(key), "target", target, "err", err.Error())
		return
	}
	logx.Info("egress proxy usable, dedicated egress enabled", "proxy", proxy.ProxyLabel(key))
}

// probeExit combines the two pre-check steps: a CONNECT tunnel + one real GET.
func (s *Server) probeExit(ctx context.Context, raw string) error {
	if err := proxy.Probe(ctx, raw, s.upstreamTarget()); err != nil {
		return err
	}
	u, err := proxy.Parse(raw)
	if err != nil {
		return err
	}
	tr := &http.Transport{
		Proxy:               http.ProxyURL(u),
		TLSHandshakeTimeout: 8 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: proxyProbeTimeout}

	origin := deepai.DefaultOrigin
	if s.Up != nil && strings.TrimSpace(s.Up.Origin) != "" {
		origin = s.Up.Origin
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(origin, "/")+"/deepai_code/theos", nil)
	if err != nil {
		return err
	}
	// Same shape as the desktop client/gateway: no Api-Key (consumes no allowance), just to see whether the upstream accepts the egress.
	req.Header.Set("accept", "*/*")
	req.Header.Set("user-agent", "node")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return classifyProbeResponse(resp.StatusCode, body)
}

// classifyProbeResponse sorts one egress pre-check result into "usable / blocked".
//
// There is exactly one criterion: **an HTML error page = egress blocked/WAF**; JSON 4xx/5xx are the upstream's normal business-layer
// responses (426 wrong lane, 401 missing key, 429 rate limit...), meaning the tunnel and egress are fine.
func classifyProbeResponse(status int, body []byte) error {
	if status == 0 {
		return errors.New("egress pre-check returned no response")
	}
	if looksLikeHTML(body) && status >= 400 {
		return fmt.Errorf("egress blocked by the upstream (HTTP %d, HTML error page)", status)
	}
	return nil
}

// upstreamTarget is the CONNECT target used for probing (upstream host:port).
func (s *Server) upstreamTarget() string {
	origin := deepai.DefaultOrigin
	if s != nil && s.Up != nil && strings.TrimSpace(s.Up.Origin) != "" {
		origin = s.Up.Origin
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return "api.deepai.org:443"
	}
	if u.Port() != "" {
		return u.Host
	}
	if u.Scheme == "http" {
		return net.JoinHostPort(u.Hostname(), "80")
	}
	return net.JoinHostPort(u.Hostname(), "443")
}

// looksLikeHTML reports whether the body is an HTML error page (blocked by a WAF / proxy gateway,
// rather than the upstream's JSON error). It checks only the first non-whitespace byte to avoid a full scan.
func looksLikeHTML(body []byte) bool {
	for _, b := range body {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '<':
			return true
		default:
			return false
		}
	}
	return false
}
