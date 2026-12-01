package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/upstream/deepai"
	"autodeepai/internal/upstream/proxy"
)

// openModel opens one upstream inference request over the account pool.
//
// Semantics:
//   - 2xx: returns the response immediately; the caller closes the Body;
//   - request errors such as 400/404/422: no retry, returns *deepai.HTTPError directly;
//   - 401/403/429/5xx: records the account failure and retries with another account;
//   - 409 session_busy: switches accounts immediately if a free one exists; waits once per
//     Retry-After only when the whole pool is busy;
//   - not enough slots: brief queuing (admissionWait), 429 only after the timeout.
//
// When requireQuota is true (paid models), account selection rejects accounts whose quota is
// confirmed non-positive, and never pins a paid request to a negative-balance account via
// session stickiness.
func (s *Server) openModel(ctx context.Context, path string, body []byte, affinity, group, apiKey string, stream, requireQuota bool) (*http.Response, *deepai.Account, error) {
	// Only the pool size is needed: AccountCounts does not unwrap the snapshot, avoiding a
	// deep copy of the whole pool for a single len().
	acctTotal, _ := s.Store.AccountCounts()
	if acctTotal == 0 {
		return nil, nil, errors.New("no account available; import desktop credentials or add an API key in the console first")
	}
	settings := s.settingsOf(ctx)
	rt := settings.RuntimeView()
	// Preset the desktop shape: applies only to callers previously rejected by the upstream
	// shape check (shape.go), and only inserts a system message without trimming fields,
	// so it never alters sampling parameters the caller set explicitly.
	if path == deepai.PathChat && settings.PresetDesktopShape && apiKey != "" && s.shapeNeeded(apiKey) {
		if alt, inserted := gateway.EnsureSystemMessage(body, ""); inserted {
			body = alt
		}
	}
	// issue #7: the upstream silently drops the beginning of an oversized body, so the transcript
	// is compacted here (system prompt + first task + newest turns), after any preset insertion and
	// before the cap below, which is only a last-resort guard for bodies compaction cannot shrink.
	body, _ = compactBeforeSend(body, path)
	if err := bodyCapReached(settings, body); err != nil {
		return nil, nil, err
	}
	maxTries := rt.MaxRetries // already normalized (>=1), no fallback needed
	if maxTries > acctTotal+2 {
		maxTries = acctTotal + 2
	}

	var (
		lastErr error
		used    *deepai.Account
	)
	// Session stickiness: the same session prefers the account used last time (prefix cache
	// / upstream session context live there). The first attempt uses the sticky account;
	// later retries switch accounts by default, and only "transient failures" retry on the
	// same account.
	prefer := s.Pool.StickyAccount(affinity)
	// A non-empty retrySame means the next round retries this account first.
	//
	// Why it is worth one extra retry: the upstream prefix cache is partitioned **by account
	// (egress)**, so switching accounts means a full cold restart of the context. Production
	// logs from 2026-11-27 show the cost directly - the same conversation of 130+ messages
	// held a stable 98~100% hit rate, with exactly the two account switches at 0%.
	// It only applies to errors where "the account itself is fine but the link broke
	// transiently" (see sameAccountRetryable); 429 / 403 / 400 are account-level or
	// request-level semantics and retrying on the same account would just idle.
	retrySame := ""
	sameRetried := make(map[string]bool, 1)
	deadline := time.Now().Add(s.admissionWait)
	for i := 0; i < maxTries; i++ {
		avoid := s.avoidCoolingProxy
		if retrySame != "" {
			prefer = retrySame
			// Same-account retries no longer exclude "egress cooling": what was just cooled
			// is that residential egress, not the account itself; clientFor automatically
			// switches to the global egress due to cooling, i.e. "change the route, not the account".
			avoid = nil
		}
		acct, ok, candidates := s.Pool.PickAvoidingFor(group, prefer, avoid, requireQuota)
		prefer = ""
		retrySame = ""
		if !candidates {
			// No schedulable account in the pool (all blocked / empty group): let noAccountError explain why.
			break
		}
		if !ok {
			// All busy: queue briefly instead of returning 429 immediately; waiting for a slot
			// does not consume the retry budget.
			lastErr = errAllAccountsBusy()
			if !time.Now().Before(deadline) {
				break
			}
			waitStart := time.Now()
			select {
			case <-time.After(admissionPoll):
			case <-ctx.Done():
				return nil, used, ctx.Err()
			}
			s.metrics.ObserveAdmissionWait(time.Since(waitStart))
			i--
			continue
		}
		// Refresh stale quota snapshots opportunistically and asynchronously: refresh only
		// accounts "already probed but with expired results", and do not add upstream requests
		// on the hot path for never-probed accounts (those go to enrollment reprobe / the
		// background guard).
		if acct.Theos != nil && poolsvc.NeedsRefresh(acct, time.Now(), quotaStaleAfter) {
			s.Pool.ProbeAsync(acct)
		}
		used = acct

		client := s.clientFor(acct)
		// Same as the desktop client: ensure check-in before inference (a request is actually
		// sent only when the challenge expired / was never sent back).
		//
		// This is a **synchronous** call: in the worst case it adds checkInAttemptTimeout
		// (10s) to inference latency. It cannot be made async: sending the nonce back is how
		// the upstream judges a "real client"; chatting first and checking in afterwards would
		// land that request on the decoy branch (see docs/recon.md §5.1). Failure does not
		// affect this inference, but the "slowness" is user-visible, so a log is left above a
		// threshold (this wait used to be invisible in any log).
		if path == deepai.PathChat || path == deepai.PathResponses {
			outcome := client.EnsureCheckIn(ctx, acct)
			s.metrics.ObserveCheckIn(outcome.Attempted, outcome.Waited, checkInSlowWarn, outcome.TimedOut)
			if outcome.Attempted && outcome.Waited >= checkInSlowWarn {
				logx.Warn("check-in blocked the inference request", "account", acctLabel(acct), "ms", outcome.Waited.Milliseconds(), "timed_out", outcome.TimedOut)
			}
		}
		resp, err := client.OpenModel(ctx, acct, path, body, affinity)
		if err != nil {
			s.Pool.Release(acct.ID)
			lastErr = err
			s.metrics.ObserveUpstreamError(path, "transport", 0)
			// No response: the egress is the most likely culprit (production 2026-11-22 was
			// all proxy-side 504/EOF). Count one egress failure; later scheduling prefers
			// switching egresses. Clear it once a response arrives.
			s.noteProxyResult(acct, false)
			s.Pool.MarkFailure(acct.ID, err)
			if ctx.Err() != nil {
				break
			}
			// A transport failure (cannot connect / stream cut) does not mean the account is
			// broken: retry once on the same account; the cost is one round trip and the
			// benefit is not rebuilding the whole prefix cache. At most once per account per run.
			if !sameRetried[acct.ID] {
				sameRetried[acct.ID] = true
				retrySame = acct.ID
			}
			continue
		}

		if resp.StatusCode/100 == 2 {
			s.noteProxyResult(acct, true)
			s.Pool.MarkResult(acct.ID, true, "")
			s.Pool.BindSticky(affinity, acct.ID)
			resp.Body = s.holdResponseBody(resp.Body, acct.ID, stream, rt)
			return resp, acct, nil
		}

		payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			s.Pool.Release(acct.ID)
			lastErr = readErr
			s.Pool.MarkFailure(acct.ID, readErr)
			continue
		}
		httpErr := &deepai.HTTPError{Op: "upstream inference", Status: resp.StatusCode, Body: payload}
		// A response means the egress works (DNS/TCP/TLS/CONNECT all passed) - but an HTML
		// error page was blocked by a WAF / proxy gateway (production 403
		// `<title>403 Forbidden</title>`, `nginx/1.24.0 (Ubuntu)`), not an upstream JSON
		// semantic error: count an egress failure so this account's egress cools down and
		// falls back to the global egress (clientFor checks proxyCooling).
		s.noteProxyResult(acct, !looksLikeHTML(payload))

		// Egress blocked by the upstream WAF (HTML error page) + the account has a dedicated
		// egress: this is an **egress-level** failure, not a broken account. Do not
		// MarkFailure / Block (otherwise a few of the 17 accounts would get flagged error
		// for nothing and lose capacity); only cool the egress and move to the next candidate.
		// The account automatically switches to the global egress next round (clientFor sees
		// proxyCooling), and its status recovers naturally after success.
		if proxyKey(acct) != "" && looksLikeHTML(payload) {
			s.Pool.Release(acct.ID)
			s.Pool.DropSticky(affinity, acct.ID)
			s.metrics.ObserveUpstreamError(path, httpErr.Code(), httpErr.Status)
			logx.Warn("egress blocked by the upstream WAF, egress cooled down", "account", acctLabel(acct), "proxy", proxy.ProxyLabel(acct.Proxy))
			lastErr = httpErr
			continue
		}

		// Upstream 0.3.19 added request body shape validation (400 + "This request is not one
		// DeepAI Code sends."). Retry once on the same account with a desktop field whitelist
		// plus an inserted system message.
		if httpErr.BodyRejected() && path == deepai.PathChat {
			s.markShapeNeeded(apiKey)
			if alt, ok := gateway.ChatBodyFallback(body, ""); ok {
				s.metrics.AddFallback()
				log.Printf("[upstream] request body rejected, retrying with the desktop shape: account=%s", acctLabel(acct))
				if retry, err2 := client.OpenModel(ctx, acct, path, alt, affinity); err2 == nil {
					if retry.StatusCode/100 == 2 {
						s.Pool.MarkResult(acct.ID, true, "")
						s.Pool.BindSticky(affinity, acct.ID)
						retry.Body = s.holdResponseBody(retry.Body, acct.ID, stream, rt)
						return retry, acct, nil
					}
					payload2, _ := io.ReadAll(io.LimitReader(retry.Body, 4<<20))
					_ = retry.Body.Close()
					if len(payload2) > 0 {
						payload = payload2
						httpErr = &deepai.HTTPError{Op: httpErr.Op, Status: retry.StatusCode, Body: payload2}
					}
				} else {
					log.Printf("[upstream] shape fallback retry failed: account=%s err=%v", acctLabel(acct), err2)
				}
			}
		}
		s.Pool.Release(acct.ID)
		s.metrics.ObserveUpstreamError(path, httpErr.Code(), httpErr.Status)

		action := classifyUpstreamError(httpErr)
		// Upstream 5xx (502 unexpected EOF / 503 / 504) is mostly a single jitter between the
		// edge and the upstream, and the account is still usable: retry once on the same
		// account to keep the prefix cache before considering a switch.
		if action == actRetryOther && sameAccountRetryable(httpErr) && !sameRetried[acct.ID] {
			sameRetried[acct.ID] = true
			s.Pool.MarkFailure(acct.ID, httpErr)
			lastErr = httpErr
			if ctx.Err() != nil {
				break
			}
			retrySame = acct.ID
			continue
		}

		switch action {
		// Email unverified: the account's login state is invalid; switching accounts cannot save it.
		// Mark it and try the next account (a later successful /theos unblocks it automatically);
		// do not treat it as a plain 403 and retry endlessly.
		case actBlockAndRetry:
			s.Pool.DropSticky(affinity, acct.ID)
			s.Pool.Block(acct.ID, blockedReason(httpErr))
			lastErr = httpErr
			continue
		// Account-level policy block: mark blocked and return directly (the next scheduling skips it).
		case actBlockAndReturn:
			s.Pool.DropSticky(affinity, acct.ID)
			s.Pool.Block(acct.ID, blockedReason(httpErr))
			return nil, acct, httpErr
		// Missing machine fingerprint / a problem with the request itself: switching accounts is useless; return directly.
		case actReturn:
			return nil, acct, httpErr
		// Shape rejected: the shape fallback above already retried once (still failing means it will not help).
		case actShapeFallback:
			return nil, acct, httpErr
		// Wrong lane: first probe /models with the account's credentials; on a new lane hit,
		// switch lanes and retry; still cooling / probe failed, hand the 426 back to the
		// caller as-is (prompting a gateway upgrade).
		case actProbeLane:
			before := s.CurrentLane()
			if lane, lerr := s.RefreshLane(ctx); lerr == nil && lane != "" && lane != before {
				lastErr = httpErr
				continue
			}
			return nil, acct, httpErr
		// Daily quota exhausted: mark until refresh_at and switch accounts; the same account
		// will not hit 403 for nothing again.
		case actQuotaExhausted:
			until := httpErr.QuotaResetAt(quotaExhaustedFallback, time.Now())
			s.Pool.DropSticky(affinity, acct.ID)
			s.Pool.MarkQuotaExhausted(acct.ID, until)
			logx.Warn("account daily quota exhausted", "account", acctLabel(acct), "until", until.Format(time.RFC3339))
			lastErr = httpErr
			continue
		// Capacity rejection: switch accounts immediately while a free slot exists (stickiness
		// is guaranteed by X-Session-Affinity, no need to wait on the same account); wait once
		// per Retry-After only when the whole pool is full.
		case actWaitCapacity:
			lastErr = httpErr
			if s.Pool.HasFree() {
				continue
			}
			wait := deepai.RetryAfter(resp, 2*time.Second)
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return nil, acct, ctx.Err()
			}
			continue
		}

		lastErr = httpErr
		s.Pool.MarkFailure(acct.ID, httpErr)
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = s.noAccountError()
	}
	return nil, used, lastErr
}

// checkInSlowWarn is the alert threshold for "check-in blocking inference".
//
// A normal check-in takes 1~2 RTTs (hundreds of ms); exceeding this means the upstream slowed
// down or is retrying, and the user can perceive the first-byte latency, so it must be recorded.
const checkInSlowWarn = 2 * time.Second

// holdResponseBody wraps the upstream response body in two layers: the outer one applies idle
// timeouts, the inner one returns the account slot.
//
// Both "return 2xx" paths (the normal response and the body-shape fallback retry) must be
// exactly identical: missing either layer means that when the upstream hangs after the first
// frame, the connection and the account slot hang together until the client disconnects.
// The fallback path historically missed the outer layer; that is the point the regression
// test locks in.
func (s *Server) holdResponseBody(body io.ReadCloser, acctID string, stream bool, rt store.Runtime) io.ReadCloser {
	firstByte := rt.StreamIdle
	if !stream {
		// Non-streaming: the first byte may take a long time (long thinking); only after that
		// is liveness judged by inter-frame idle time.
		firstByte = rt.FirstByte
	}
	return newIdleTimeoutBody(
		s.Pool.WrapBody(body, acctID),
		rt.StreamIdle,
		firstByte,
	)
}

// callJSON issues one non-streaming upstream request and parses the JSON.
//
// The third and fourth return values are the serialized body byte size actually sent upstream and
// whether compaction shrank it, so callers record accurate outbound telemetry.
func (s *Server) callJSON(ctx context.Context, path string, payload map[string]any, affinity, group, apiKey string, requireQuota bool) (map[string]any, *deepai.Account, int, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, s.nonStreamBudgetOf(ctx))
	defer cancel()

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, 0, false, fmt.Errorf("request serialization failed: %w", err)
	}
	body, fit := compactBeforeSend(body, path)
	outBytes := len(body)
	resp, acct, err := s.openModel(ctx, path, body, affinity, group, apiKey, false, requireQuota)
	if err != nil {
		return nil, acct, outBytes, fit.Changed, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, acct, outBytes, fit.Changed, fmt.Errorf("failed to read upstream response: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, acct, outBytes, fit.Changed, fmt.Errorf("failed to parse upstream response: %w", err)
	}
	return out, acct, outBytes, fit.Changed, nil
}

// writeUpstreamErr returns the upstream error to the client as-is (or wrapped).
func writeUpstreamErr(w http.ResponseWriter, err error) {
	var bce *bodyCapError
	if errors.As(err, &bce) {
		// The reject mode of issue #7: this is a request-shape problem of the caller, not an
		// upstream failure; answer 400 invalid_request_error (not 502 upstream_error).
		httpx.WriteErr(w, http.StatusBadRequest, bce.Error(), "invalid_request_error")
		return
	}
	var he *deepai.HTTPError
	if errors.As(err, &he) {
		if json.Valid(he.Body) && len(he.Body) > 0 {
			// Use the unified raw-JSON writer: Content-Type and status are maintained in one
			// place (writeRawJSON), avoiding each error branch reassembling response headers.
			// What is written is JSON, not HTML.
			httpx.WriteRawJSON(w, he.Status, he.Body)
			return
		}
		httpx.WriteErr(w, he.Status, he.Error(), "upstream_error")
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		httpx.WriteErr(w, http.StatusGatewayTimeout, "upstream request timed out", "upstream_error")
		return
	}
	httpx.WriteErr(w, http.StatusBadGateway, err.Error(), "upstream_error")
}

// writeAnthropicUpstreamErr returns the upstream error in the Anthropic error structure.
func writeAnthropicUpstreamErr(w http.ResponseWriter, err error) {
	var bce *bodyCapError
	if errors.As(err, &bce) {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", bce.Error())
		return
	}
	var he *deepai.HTTPError
	if errors.As(err, &he) {
		typ := "api_error"
		switch he.Status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
			typ = "invalid_request_error"
		case http.StatusUnauthorized, http.StatusForbidden:
			typ = "authentication_error"
		case http.StatusTooManyRequests:
			typ = "rate_limit_error"
		}
		writeAnthropicErr(w, he.Status, typ, he.Error())
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeAnthropicErr(w, http.StatusGatewayTimeout, "api_error", "upstream request timed out")
		return
	}
	writeAnthropicErr(w, http.StatusBadGateway, "api_error", err.Error())
}

// admissionWait / admissionPoll are the queuing cap and poll interval when the pool has no free slot.
//
// Previously a missing slot returned 429 immediately (see docs/performance.md §14: with 14
// accounts / 28 concurrency, success was only 48~70%). Brief queuing flattens burst traffic
// without hanging the caller indefinitely.
const (
	admissionWait = 2 * time.Second
	admissionPoll = 50 * time.Millisecond
)
