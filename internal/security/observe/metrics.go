// Package observe is the observability layer: in-process metrics (counters + fixed-bucket histograms),
// Prometheus text output for /metrics, and request id / access log middleware.
//
// Boundary: depends only on the stdlib, internal/logx (one-line JSON logs) and internal/guard
// (for source IP). It knows no store / pool / protocol layer — the pool and lane numbers in /metrics
// are passed by the caller via PromExtra. So it can be tested and benchmarked without the gateway.
package observe

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// This file is the metrics **extension** layer (shared by /metrics and /admin/api/overview).
//
// Trade-offs:
//   - zero deps: maintain fixed-bucket histograms ourselves, no Prometheus client;
//   - low cardinality: endpoints split only into chat / responses / messages / other, upstream errors aggregated by
//     (path, code, status) with a cap, so anomalous traffic cannot blow up memory;
//   - coexist with old metrics: requests/2xx..5xx/durSum kept, console unbroken.

// defaultBuckets are latency buckets (seconds). From sub-second free models to minutes of deep thinking.
var defaultBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600}

// hist is a fixed-bucket histogram: per-bucket counts + sum/count, enough for p50/p95/p99.
type hist struct {
	bounds []float64
	counts []uint64 // len(bounds)+1, last bucket is +Inf
	sum    float64
	total  uint64
}

func newHist(bounds []float64) *hist {
	return &hist{bounds: bounds, counts: make([]uint64, len(bounds)+1)}
}

func (h *hist) observe(v float64) {
	idx := sort.SearchFloat64s(h.bounds, v)
	h.counts[idx]++
	h.sum += v
	h.total++
}

// quantile returns the upper bound of the q quantile bucket (q in 0~1).
//
// Returns the upper bound, not interpolation: callers want "p95 lands in the 2s bucket", interpolation gives
// a false precision with no sample support.
func (h *hist) quantile(q float64) float64 {
	if h == nil || h.total == 0 {
		return 0
	}
	if q <= 0 {
		return 0
	}
	if q > 1 {
		q = 1
	}
	target := uint64(float64(h.total) * q)
	if target == 0 {
		target = 1
	}
	var cum uint64
	for i, c := range h.counts {
		cum += c
		if cum >= target {
			if i < len(h.bounds) {
				return h.bounds[i]
			}
			return h.bounds[len(h.bounds)-1]
		}
	}
	return h.bounds[len(h.bounds)-1]
}

// HistogramView is the histogram JSON / Prometheus view.
type HistogramView struct {
	Bounds []float64 `json:"bounds"`
	Counts []uint64  `json:"counts"`
	Sum    float64   `json:"sum"`
	Total  uint64    `json:"total"`
}

func (h *hist) view() HistogramView {
	if h == nil {
		return HistogramView{}
	}
	bounds := append([]float64(nil), h.bounds...)
	counts := append([]uint64(nil), h.counts...)
	return HistogramView{Bounds: bounds, Counts: counts, Sum: h.sum, Total: h.total}
}

// EndpointLabel collapses URL paths into low-cardinality labels.
func EndpointLabel(path string) string {
	switch path {
	case "/v1/chat/completions":
		return "chat"
	case "/v1/responses":
		return "responses"
	case "/v1/messages":
		return "messages"
	}
	return "other"
}

// extraMetrics is the extended metrics (the part needing a mutex).
type extraMetrics struct {
	mu sync.Mutex
	// endpointDur buckets by endpoint to answer "which endpoint is slowing down".
	endpointDur map[string]*hist
	// upstreamErr aggregates upstream errors by (path, code, status).
	upstreamErr map[string]int64
	// upstreamErrCap caps entries; overflow all goes to the overflow key.
	upstreamErrCap int
	// checkinDur is the synchronous check-in wait distribution.
	checkinDur *hist
	// admissionDur is the queue wait distribution when all accounts are busy.
	admissionDur *hist
	// durHist is the all-request duration distribution (equals the sum of endpointDur).
	durHist *hist
}

func newExtraMetrics() *extraMetrics {
	return &extraMetrics{
		endpointDur:    map[string]*hist{},
		upstreamErr:    map[string]int64{},
		upstreamErrCap: 200,
		checkinDur:     newHist(defaultBuckets),
		admissionDur:   newHist(defaultBuckets),
		durHist:        newHist(defaultBuckets),
	}
}

// Metrics are lightweight in-process metric counters (not persisted, reset on restart).
type Metrics struct {
	requests atomic.Int64
	c2xx     atomic.Int64
	c3xx     atomic.Int64
	c4xx     atomic.Int64
	c5xx     atomic.Int64
	durSumNS atomic.Int64
	durCount atomic.Int64
	inflight atomic.Int64

	// Extended metrics: check-in / upstream errors / fallback / per-endpoint latency.
	checkinAttempts atomic.Int64
	checkinBlocked  atomic.Int64
	checkinTimeouts atomic.Int64
	fallbackTotal   atomic.Int64

	// stateful* counts requests depending on upstream response state (previous_response_id /
	// conversation / item_reference). rejected counts only gateway rejections.
	statefulPrevID  atomic.Int64
	statefulConv    atomic.Int64
	statefulItemRef atomic.Int64
	statefulReject  atomic.Int64

	extra *extraMetrics
}

// NewMetrics returns a zeroed metric set.
func NewMetrics() *Metrics { return &Metrics{extra: newExtraMetrics()} }

// Observe records a request (status + duration + endpoint distribution).
func (m *Metrics) Observe(endpoint string, status int, d time.Duration) {
	m.ObserveBasic(status, d)
	m.ObserveDuration(endpoint, d.Seconds())
}

// ObserveBasic records only status and total duration, without endpoint / quantile histograms.
//
// /admin/* uses it: if console requests entered the latency histogram, /admin/api/overview
// would change every time from "the last overview duration" and the ETag would never hit
// (as TestOverviewETag exposed). Admin endpoints are not a latency SLI.
func (m *Metrics) ObserveBasic(status int, d time.Duration) {
	m.requests.Add(1)
	switch {
	case status >= 500:
		m.c5xx.Add(1)
	case status >= 400:
		m.c4xx.Add(1)
	case status >= 300:
		m.c3xx.Add(1)
	default:
		m.c2xx.Add(1)
	}
	m.durSumNS.Add(int64(d))
	m.durCount.Add(1)
}

// ObserveDuration records a request duration (seconds).
func (m *Metrics) ObserveDuration(endpoint string, sec float64) {
	x := m.extra
	x.mu.Lock()
	defer x.mu.Unlock()
	x.durHist.observe(sec)
	h := x.endpointDur[endpoint]
	if h == nil {
		h = newHist(defaultBuckets)
		x.endpointDur[endpoint] = h
	}
	h.observe(sec)
}

// ObserveUpstreamError records an upstream rejection (with code).
func (m *Metrics) ObserveUpstreamError(path, code string, status int) {
	if code == "" {
		code = "unknown"
	}
	key := path + "\x00" + code + "\x00" + itoa64(int64(status))
	x := m.extra
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, ok := x.upstreamErr[key]; !ok && len(x.upstreamErr) >= x.upstreamErrCap {
		key = "overflow\x00overflow\x000"
	}
	x.upstreamErr[key]++
}

// ObserveCheckIn records a pre-inference check-in attempt.
//
// Params are raw values, not deepai result types: this package has no protocol dependency.
// slowAfter is the "check-in blocks inference" threshold (decided by caller policy).
func (m *Metrics) ObserveCheckIn(attempted bool, waited, slowAfter time.Duration, timedOut bool) {
	if !attempted {
		return
	}
	m.checkinAttempts.Add(1)
	if slowAfter > 0 && waited >= slowAfter {
		m.checkinBlocked.Add(1)
	}
	if timedOut {
		m.checkinTimeouts.Add(1)
	}
	sec := waited.Seconds()
	x := m.extra
	x.mu.Lock()
	x.checkinDur.observe(sec)
	x.mu.Unlock()
}

// ObserveAdmissionWait records a "all accounts busy" queue wait (seconds).
func (m *Metrics) ObserveAdmissionWait(d time.Duration) {
	if d <= 0 {
		return
	}
	x := m.extra
	x.mu.Lock()
	x.admissionDur.observe(d.Seconds())
	x.mu.Unlock()
}

// AddFallback records a "body-shape rejection -> shape-patch retry".
func (m *Metrics) AddFallback() { m.fallbackTotal.Add(1) }

// AddStateful records a request depending on upstream response state.
//
// rejected=true means the gateway did not forward but returned 400: the synthesis path (chat/completions)
// only has input, and silently ignoring continuation fields truncates context.
func (m *Metrics) AddStateful(param string, rejected bool) {
	switch param {
	case "previous_response_id":
		m.statefulPrevID.Add(1)
	case "conversation":
		m.statefulConv.Add(1)
	case "item_reference":
		m.statefulItemRef.Add(1)
	}
	if rejected {
		m.statefulReject.Add(1)
	}
}

// MetricsSnapshot is the aggregate view for the console overview.
type MetricsSnapshot struct {
	Latency      HistogramView            `json:"latency"`
	ByEndpoint   map[string]HistogramView `json:"by_endpoint"`
	CheckIn      HistogramView            `json:"checkin"`
	Admission    HistogramView            `json:"admission"`
	UpstreamErrs []UpstreamErrView        `json:"upstream_errors"`
	CheckInStats map[string]int64         `json:"checkin_stats"`
	Stateful     map[string]int64         `json:"stateful"`
	Fallback     int64                    `json:"fallback_total"`
}

// UpstreamErrView is one aggregated upstream error.
type UpstreamErrView struct {
	Path   string `json:"path"`
	Code   string `json:"code"`
	Status int    `json:"status"`
	Count  int64  `json:"count"`
}

// Snapshot takes a consistent snapshot (sorted by count, at most 8 upstream errors).
func (m *Metrics) Snapshot() MetricsSnapshot {
	x := m.extra
	x.mu.Lock()
	byEndpoint := make(map[string]HistogramView, len(x.endpointDur))
	for k, h := range x.endpointDur {
		byEndpoint[k] = h.view()
	}
	errs := make([]UpstreamErrView, 0, len(x.upstreamErr))
	for k, n := range x.upstreamErr {
		path, code, status := splitErrKey(k)
		errs = append(errs, UpstreamErrView{Path: path, Code: code, Status: status, Count: n})
	}
	latency := x.durHist.view()
	checkin := x.checkinDur.view()
	admission := x.admissionDur.view()
	x.mu.Unlock()

	sort.Slice(errs, func(i, j int) bool { return errs[i].Count > errs[j].Count })
	if len(errs) > 8 {
		errs = errs[:8]
	}
	return MetricsSnapshot{
		Latency:      latency,
		ByEndpoint:   byEndpoint,
		CheckIn:      checkin,
		Admission:    admission,
		UpstreamErrs: errs,
		CheckInStats: map[string]int64{
			"attempts": m.checkinAttempts.Load(),
			"blocked":  m.checkinBlocked.Load(),
			"timeouts": m.checkinTimeouts.Load(),
		},
		Stateful: map[string]int64{
			"previous_response_id": m.statefulPrevID.Load(),
			"conversation":         m.statefulConv.Load(),
			"item_reference":       m.statefulItemRef.Load(),
			"rejected":             m.statefulReject.Load(),
		},
		Fallback: m.fallbackTotal.Load(),
	}
}

func splitErrKey(key string) (string, string, int) {
	parts := splitNUL(key)
	if len(parts) < 2 {
		return key, "", 0
	}
	status := 0
	for _, r := range parts[2] {
		if r < '0' || r > '9' {
			status = 0
			break
		}
		status = status*10 + int(r-'0')
	}
	return parts[0], parts[1], status
}

// splitNUL avoids extra strings.Split semantics on the hot path (splits on \x00 only).
func splitNUL(s string) []string {
	out := make([]string, 0, 3)
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// QuantileMs returns the millisecond quantile (0 means no samples).
func QuantileMs(view HistogramView, q float64) float64 {
	h := &hist{bounds: view.Bounds, counts: view.Counts, sum: view.Sum, total: view.Total}
	return h.quantile(q) * 1000
}

// LatencySummary collapses the histogram into the three quantiles the console wants (ms).
func LatencySummary(v HistogramView) map[string]float64 {
	return map[string]float64{
		"p50_ms": QuantileMs(v, 0.50),
		"p95_ms": QuantileMs(v, 0.95),
		"p99_ms": QuantileMs(v, 0.99),
	}
}
