package observe

import (
	"fmt"
	"io"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// itoa64 / ftoa are mandatory conversions for the Prometheus text format.
func itoa64(v int64) string { return strconv.FormatInt(v, 10) }
func ftoa(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// PoolSnapshot is a snapshot of pool health (shared by console / /health / /metrics).
//
// Numbers are computed by the caller: this package knows no accounts or quota policy.
type PoolSnapshot struct {
	Total, Ready, Degraded, Blocked int
	QuotaFresh, QuotaDue            int
}

// PromExtra are numbers in /metrics unrelated to request counts that the caller must provide.
type PromExtra struct {
	Pool         PoolSnapshot
	LogRequests  int64 // cumulative request log entries
	LogFailed    int64 // cumulative failed requests
	Keys         int   // valid API key count
	Lane         int   // Theos lane the gateway currently sends
	CompiledLane int   // compile-time lane
	UpstreamLane int64 // lane reported by upstream /theos (0 = not observed)
}

// WritePrometheus writes Prometheus text-format metrics.
//
// Names / labels / order are external contracts (dashboards and alerts read by name); changing them breaks compatibility.
func (m *Metrics) WritePrometheus(w io.Writer, extra PromExtra) {
	var b strings.Builder
	metric := func(name, typ, help string, samples ...[2]string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
		for _, s := range samples {
			fmt.Fprintf(&b, "%s %s\n", s[0], s[1])
		}
	}
	counter := func(name, help string, samples ...[2]string) { metric(name, "counter", help, samples...) }
	gauge := func(name, help string, samples ...[2]string) { metric(name, "gauge", help, samples...) }

	counter("gateway_requests_total", "total gateway requests (by status class)",
		[2]string{`gateway_requests_total{class="2xx"}`, itoa64(m.c2xx.Load())},
		[2]string{`gateway_requests_total{class="3xx"}`, itoa64(m.c3xx.Load())},
		[2]string{`gateway_requests_total{class="4xx"}`, itoa64(m.c4xx.Load())},
		[2]string{`gateway_requests_total{class="5xx"}`, itoa64(m.c5xx.Load())},
	)
	// Duration as sum + count: no quantiles kept, avoiding in-process histogram cost.
	counter("gateway_request_duration_seconds_sum", "total request duration (seconds)",
		[2]string{"gateway_request_duration_seconds_sum", ftoa(float64(m.durSumNS.Load()) / float64(time.Second))})
	counter("gateway_request_duration_seconds_count", "request duration sample count",
		[2]string{"gateway_request_duration_seconds_count", itoa64(m.durCount.Load())})
	gauge("gateway_inflight_requests", "current in-flight requests",
		[2]string{"gateway_inflight_requests", itoa64(m.inflight.Load())})
	gauge("gateway_accounts", "pool account count (by state)",
		[2]string{`gateway_accounts{state="total"}`, itoa64(int64(extra.Pool.Total))},
		[2]string{`gateway_accounts{state="ready"}`, itoa64(int64(extra.Pool.Ready))},
		[2]string{`gateway_accounts{state="degraded"}`, itoa64(int64(extra.Pool.Degraded))},
		[2]string{`gateway_accounts{state="blocked"}`, itoa64(int64(extra.Pool.Blocked))},
		[2]string{`gateway_accounts{state="quota_fresh"}`, itoa64(int64(extra.Pool.QuotaFresh))},
		[2]string{`gateway_accounts{state="quota_due"}`, itoa64(int64(extra.Pool.QuotaDue))},
	)
	gauge("gateway_log_requests_total", "cumulative request log entries (stats)",
		[2]string{"gateway_log_requests_total", itoa64(extra.LogRequests)})
	gauge("gateway_log_failed_total", "cumulative failed requests (stats)",
		[2]string{"gateway_log_failed_total", itoa64(extra.LogFailed)})
	gauge("gateway_keys", "valid API key count",
		[2]string{"gateway_keys", itoa64(int64(extra.Keys))})
	// Upstream lane: comparing with gateway_lane reveals protocol drift (upstream > gateway = time to upgrade).
	gauge("gateway_lane", "Theos lane the gateway currently sends",
		[2]string{"gateway_lane", itoa64(int64(extra.Lane))},
		[2]string{`gateway_lane{source="compiled"}`, itoa64(int64(extra.CompiledLane))},
	)
	gauge("gateway_upstream_lane", "lane reported by upstream /theos (0 = not observed)",
		[2]string{"gateway_upstream_lane", itoa64(extra.UpstreamLane)})
	gauge("go_goroutines", "current goroutine count",
		[2]string{"go_goroutines", itoa64(int64(runtime.NumGoroutine()))})
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	gauge("go_memstats_heap_alloc_bytes", "allocated heap bytes",
		[2]string{"go_memstats_heap_alloc_bytes", itoa64(int64(ms.HeapAlloc))})

	// Extended metrics: per-endpoint latency, check-in, fallback, upstream error codes.
	snap := m.Snapshot()
	endpoints := make([]string, 0, len(snap.ByEndpoint))
	for k := range snap.ByEndpoint {
		endpoints = append(endpoints, k)
	}
	sort.Strings(endpoints)
	for _, ep := range endpoints {
		appendHistogram(&b, "gateway_request_duration_seconds",
			"HTTP request duration (per endpoint)", "endpoint", ep, snap.ByEndpoint[ep])
	}
	appendHistogram(&b, "gateway_checkin_seconds", "synchronous pre-inference check-in wait", "", "", snap.CheckIn)
	appendHistogram(&b, "gateway_admission_wait_seconds", "queue wait when all accounts are busy", "", "", snap.Admission)

	counter("gateway_checkin_total", "pre-inference check-in attempts (attempt / slow block / over budget)",
		[2]string{`gateway_checkin_total{result="attempt"}`, itoa64(m.checkinAttempts.Load())},
		[2]string{`gateway_checkin_total{result="blocked"}`, itoa64(m.checkinBlocked.Load())},
		[2]string{`gateway_checkin_total{result="timeout"}`, itoa64(m.checkinTimeouts.Load())},
	)
	counter("gateway_fallback_total", "retries with desktop shape after a body-shape rejection",
		[2]string{`gateway_fallback_total{reason="body_shape"}`, itoa64(m.fallbackTotal.Load())},
	)
	// Requests depending on upstream response state: the first place "context looks lost".
	// The synthesis path (chat) rejects outright; the pass-through path defers to upstream (continuation unverified).
	counter("gateway_stateful_requests_total", "requests depending on upstream-saved response state (by field)",
		[2]string{`gateway_stateful_requests_total{param="previous_response_id"}`, itoa64(m.statefulPrevID.Load())},
		[2]string{`gateway_stateful_requests_total{param="conversation"}`, itoa64(m.statefulConv.Load())},
		[2]string{`gateway_stateful_requests_total{param="item_reference"}`, itoa64(m.statefulItemRef.Load())},
	)
	counter("gateway_stateful_rejected_total", "continuation requests rejected because the synthesis path is stateless",
		[2]string{`gateway_stateful_rejected_total{reason="stateless_translation"}`, itoa64(m.statefulReject.Load())},
	)
	errSamples := make([][2]string, 0, len(snap.UpstreamErrs))
	for _, e := range snap.UpstreamErrs {
		labels := fmt.Sprintf(`code=%q,status="%d",path=%q`, e.Code, e.Status, e.Path)
		errSamples = append(errSamples, [2]string{"gateway_upstream_errors_total{" + labels + "}", itoa64(e.Count)})
	}
	if len(errSamples) > 0 {
		counter("gateway_upstream_errors_total", "upstream rejections (by path / code / status)", errSamples...)
	}

	_, _ = io.WriteString(w, b.String())
}

// appendHistogram writes a Prometheus histogram (with +Inf bucket and sum/count).
//
// Empty labelName means no label; otherwise output as labelName="labelValue".
// Output order is fixed (ascending buckets), aiding diff and scrape stability checks.
func appendHistogram(b *strings.Builder, name, help, labelName, labelValue string, v HistogramView) {
	label := ""
	if labelName != "" {
		label = labelName + "=" + strconv.Quote(labelValue) + ","
	}
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	var cum uint64
	for i, bound := range v.Bounds {
		cum += v.Counts[i]
		le := strconv.Quote(strconv.FormatFloat(bound, 'f', -1, 64))
		fmt.Fprintf(b, "%s_bucket{%sle=%s} %d\n", name, label, le, cum)
	}
	cum += v.Counts[len(v.Bounds)]
	fmt.Fprintf(b, "%s_bucket{%sle=\"+Inf\"} %d\n", name, label, cum)
	fmt.Fprintf(b, "%s_sum %s\n", name, ftoa(v.Sum))
	fmt.Fprintf(b, "%s_count %d\n", name, v.Total)
}
