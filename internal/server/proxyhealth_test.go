package server

import (
	"net/http"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

// TestProxyHealthTracksTransportFailures locks the egress ledger wiring:
// transport failures cool down, a response resets, and direct connections (no proxy) are not recorded.
func TestProxyHealthTracksTransportFailures(t *testing.T) {
	s, _ := newTestServer(t, nil)
	viaProxy := &deepai.Account{ID: "a1", Proxy: "http://peer:1"}
	direct := &deepai.Account{ID: "a2"}

	if s.proxyCooling(viaProxy) || s.ProxyCoolingCount() != 0 {
		t.Fatal("initially no egress should be cooling")
	}
	s.noteProxyResult(viaProxy, false)
	if !s.proxyCooling(viaProxy) {
		t.Fatal("after a transport failure the egress should cool down")
	}
	if s.ProxyCoolingCount() != 1 {
		t.Fatalf("cooling egress count = %d, want 1", s.ProxyCoolingCount())
	}
	if !s.avoidCoolingProxy(viaProxy) {
		t.Fatal("a cooling egress should be excluded by the scheduling predicate")
	}

	s.noteProxyResult(viaProxy, true)
	if s.proxyCooling(viaProxy) || s.ProxyCoolingCount() != 0 {
		t.Fatal("one success should clear the cooldown immediately")
	}

	// Direct connections are not recorded: an empty proxy is not "an egress".
	s.noteProxyResult(direct, false)
	if s.ProxyCoolingCount() != 0 {
		t.Fatal("direct connections must not enter the egress ledger")
	}
	// nil safety: no panic when the account is nil / the server is uninitialized.
	s.noteProxyResult(nil, false)
	var nilServer *Server
	nilServer.noteProxyResult(viaProxy, false)
	if nilServer.ProxyCoolingCount() != 0 {
		t.Fatal("a nil server should return 0")
	}
}

// TestLooksLikeHTML locks the "HTML error page = egress-side block" criterion:
// only the first non-whitespace byte is inspected, avoiding misreading upstream JSON errors as egress problems.
func TestLooksLikeHTML(t *testing.T) {
	cases := map[string]bool{
		"<html><head><title>403 Forbidden</title>": true,
		"\n  <!DOCTYPE html>":                      true,
		`{"error":{"code":"rate_limit_exceeded"}}`: false,
		"":        false,
		"   \n\t": false,
	}
	for body, want := range cases {
		if got := looksLikeHTML([]byte(body)); got != want {
			t.Fatalf("looksLikeHTML(%q) = %v, want %v", body, got, want)
		}
	}
}

// TestWAF403CoolsExitWithoutBlankingAccount locks the 2026-11-22 tradeoff:
// when the upstream rejects with an HTML 403 (WAF / proxy gateway) and the account has a dedicated egress,
// that is an **egress-level** failure — cool the egress only, do not mark the account error (otherwise pool capacity is wasted).
func TestWAF403CoolsExitWithoutBlankingAccount(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html><head><title>403 Forbidden</title></head><body>nginx/1.24.0</body></html>"))
	})
	s, key := newTestServer(t, u)
	if !s.Store.UpdateAccount("acc-1", func(a *deepai.Account) { a.Proxy = "http://127.0.0.1:9" }) {
		t.Fatal("failed to set the proxy")
	}
	acct := s.Store.Account("acc-1")

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (egress blocked; the error is passed through as-is)", rec.Code)
	}
	if got := s.Store.Account("acc-1").Status; got != "ok" {
		t.Fatalf("account status = %q; an egress-level failure must not mark the account error", got)
	}
	if !s.proxyCooling(acct) {
		t.Fatal("an egress blocked by WAF should cool down")
	}
	if s.ProxyCoolingCount() != 1 {
		t.Fatalf("cooling egress count = %d, want 1", s.ProxyCoolingCount())
	}
}

// TestClassifyProbeResponse locks the egress pre-check criteria:
// only "HTML error pages" count as blocked; JSON 4xx/5xx are upstream business responses (426 lane /
// 401 missing key / 429 rate limit), meaning tunnel and egress are fine and must not be misjudged as bad.
func TestClassifyProbeResponse(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"426 wrong lane (JSON)", http.StatusUpgradeRequired, `{"error":{"code":"lane_version_unsupported"}}`, true},
		{"401 missing key (JSON)", http.StatusUnauthorized, `{"error":{"code":"auth_required"}}`, true},
		{"200 normal", http.StatusOK, `{"enabled":true}`, true},
		{"403 HTML (WAF)", http.StatusForbidden, "<html><head><title>403 Forbidden</title></head></html>", false},
		{"502 HTML (proxy gateway)", http.StatusBadGateway, "<html>nginx</html>", false},
		{"403 but JSON (business refusal)", http.StatusForbidden, `{"error":{"code":"check_in_refused"}}`, true},
	}
	for _, c := range cases {
		err := classifyProbeResponse(c.status, []byte(c.body))
		if c.ok && err != nil {
			t.Fatalf("%s: want usable, got %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%s: want blocked, but it passed", c.name)
		}
	}
}
