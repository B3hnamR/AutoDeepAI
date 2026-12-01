package observe

import (
	"strings"
	"testing"
	"time"
)

// TestHistQuantile locks in bucket quantiles: returns the bucket upper bound, 0 with too few samples.
func TestHistQuantile(t *testing.T) {
	h := newHist([]float64{0.1, 0.5, 1, 5})
	if got := h.quantile(0.5); got != 0 {
		t.Fatalf("empty histogram quantile = %v, want 0", got)
	}
	h.observe(0.05)
	h.observe(0.3)
	h.observe(0.9)
	h.observe(9)
	// 4 samples, p50 rank = 2: the 1st in the <=0.1 bucket, the 2nd in the <=0.5 bucket,
	// cumulative 2 hits the 0.5 bucket and returns its upper bound.
	if got := h.quantile(0.5); got != 0.5 {
		t.Fatalf("p50 = %v, want 0.5", got)
	}
	// With few samples the rank truncates: 4*0.95=3.8 -> rank 3, in the <=1 bucket.
	// This is the "return bucket bound" stance: a known conservative value over fake precision.
	if got := h.quantile(0.95); got != 1 {
		t.Fatalf("p95 = %v, want 1", got)
	}
}

// TestMetricsRecordsExtras covers extended metric accumulation.
func TestMetricsRecordsExtras(t *testing.T) {
	m := NewMetrics()
	m.Observe("chat", 200, 100*time.Millisecond)
	m.Observe("responses", 502, 3*time.Second)
	m.ObserveUpstreamError("/chat/completions", "session_busy", 409)
	m.ObserveUpstreamError("/chat/completions", "session_busy", 409)
	m.AddFallback()
	m.ObserveAdmissionWait(250 * time.Millisecond)

	snap := m.Snapshot()
	if snap.Fallback != 1 {
		t.Fatalf("fallback = %d, want 1", snap.Fallback)
	}
	if len(snap.UpstreamErrs) != 1 || snap.UpstreamErrs[0].Code != "session_busy" || snap.UpstreamErrs[0].Count != 2 {
		t.Fatalf("upstream error aggregate = %+v", snap.UpstreamErrs)
	}
	if snap.Latency.Total != 2 {
		t.Fatalf("latency samples = %d, want 2", snap.Latency.Total)
	}
	if _, ok := snap.ByEndpoint["chat"]; !ok {
		t.Fatalf("missing chat endpoint distribution: %+v", snap.ByEndpoint)
	}
	if snap.Admission.Total != 1 {
		t.Fatalf("admission samples = %d, want 1", snap.Admission.Total)
	}
}

// TestMetricsStatefulAndCheckIn covers stateful field counts and check-in semantics.
func TestMetricsStatefulAndCheckIn(t *testing.T) {
	m := NewMetrics()
	m.AddStateful("previous_response_id", true)
	m.AddStateful("previous_response_id", false)
	m.AddStateful("conversation", false)
	m.AddStateful("item_reference", false)

	const slow = 2 * time.Second
	m.ObserveCheckIn(false, 0, slow, false)           // not attempted: record nothing
	m.ObserveCheckIn(true, 0, slow, false)            // attempt
	m.ObserveCheckIn(true, 3*time.Second, slow, true) // attempt + blocked + timeout

	snap := m.Snapshot()
	if got := snap.Stateful["previous_response_id"]; got != 2 {
		t.Fatalf("previous_response_id = %d, want 2", got)
	}
	if got := snap.Stateful["rejected"]; got != 1 {
		t.Fatalf("rejected = %d, want 1", got)
	}
	if got := snap.CheckInStats["attempts"]; got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if got := snap.CheckInStats["blocked"]; got != 1 {
		t.Fatalf("blocked = %d, want 1", got)
	}
	if got := snap.CheckInStats["timeouts"]; got != 1 {
		t.Fatalf("timeouts = %d, want 1", got)
	}
}

// TestWritePrometheusContract locks in the /metrics contract: names, labels and key values.
//
// These names feed dashboards / alerts; renaming breaks compatibility; fixed order aids diff.
func TestWritePrometheusContract(t *testing.T) {
	m := NewMetrics()
	m.Observe("chat", 200, 120*time.Millisecond)
	m.Observe("responses", 502, 3*time.Second)
	m.AddFallback()
	m.ObserveUpstreamError("/chat/completions", "lane_version_unsupported", 426)
	m.ObserveCheckIn(true, 0, 2*time.Second, false)
	m.ObserveCheckIn(true, 3*time.Second, 2*time.Second, true)

	var b strings.Builder
	m.WritePrometheus(&b, PromExtra{
		Pool:         PoolSnapshot{Total: 3, Ready: 2, Degraded: 1, Blocked: 0, QuotaFresh: 2, QuotaDue: 1},
		LogRequests:  10,
		LogFailed:    1,
		Keys:         2,
		Lane:         8,
		CompiledLane: 8,
		UpstreamLane: 9,
	})
	body := b.String()
	for _, needle := range []string{
		`gateway_requests_total{class="2xx"} 1`,
		`gateway_requests_total{class="5xx"} 1`,
		`gateway_accounts{state="total"} 3`,
		`gateway_accounts{state="quota_due"} 1`,
		`gateway_log_requests_total 10`,
		`gateway_keys 2`,
		`gateway_lane 8`,
		`gateway_lane{source="compiled"} 8`,
		`gateway_upstream_lane 9`,
		`gateway_request_duration_seconds_bucket{endpoint="chat",le="0.25"} 1`,
		"gateway_checkin_seconds_bucket",
		"gateway_admission_wait_seconds_bucket",
		`gateway_checkin_total{result="attempt"} 2`,
		`gateway_checkin_total{result="blocked"} 1`,
		`gateway_checkin_total{result="timeout"} 1`,
		`gateway_fallback_total{reason="body_shape"} 1`,
		`gateway_upstream_errors_total{code="lane_version_unsupported",status="426",path="/chat/completions"} 1`,
		"go_goroutines",
		"go_memstats_heap_alloc_bytes",
	} {
		if !strings.Contains(body, needle) {
			t.Fatalf("/metrics missing %q\n%s", needle, body)
		}
	}
	// Histograms must have a +Inf bucket and sum/count suffixes.
	for _, needle := range []string{`le="+Inf"`, "gateway_request_duration_seconds_sum", "gateway_request_duration_seconds_count"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("histogram missing %q", needle)
		}
	}
}

// TestEndpointLabel verifies low-cardinality labels.
func TestEndpointLabel(t *testing.T) {
	cases := map[string]string{
		"/v1/chat/completions": "chat",
		"/v1/responses":        "responses",
		"/v1/messages":         "messages",
		"/v1/models":           "other",
		"/ping":                "other",
	}
	for in, want := range cases {
		if got := EndpointLabel(in); got != want {
			t.Fatalf("EndpointLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestIsStaticAsset confirms icons are not access-logged.
//
// Browsers auto-request /favicon.ico (and Apple touch icons) on every page open;
// like /style.css and /js/* they are pure static assets: logging them spams access lines
// with "half icons" noise and inflates /metrics 2xx counts.
func TestIsStaticAsset(t *testing.T) {
	for _, p := range []string{"/favicon.ico", "/apple-touch-icon.png", "/style.css", "/js/app.js", "/ping"} {
		if !IsStaticAsset(p) {
			t.Errorf("%s should be a static asset (no access log)", p)
		}
	}
	for _, p := range []string{"/", "/login", "/admin/api/logs", "/v1/models"} {
		if IsStaticAsset(p) {
			t.Errorf("%s is not a static asset and should not be skipped", p)
		}
	}
}
