package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/security/guard"
	"autodeepai/internal/upstream/deepai"
)

// record logs the metadata of one request.
// reqLog is the logging context for a single request.
//
// The old record() took 11 positional arguments (key/acct/model/endpoint/stream/status/
// start/inLen/outLen/usage/err), with twenty-plus call sites relying purely on memorized
// argument order; a mistake did not even fail compilation. Invariants are now fixed at
// construction, and call sites only supply the varying parts.
type reqLog struct {
	s        *Server
	key      string
	acct     *deepai.Account
	model    string
	endpoint string
	stream   bool
	start    time.Time
	inLen    int
	// inMsgs / hasSys describe the size of the replayed history (message count / whether a
	// system prompt is present), excluding message bodies.
	inMsgs int
	hasSys bool
	// outBytes is the actual request-body byte size sent to the upstream (0 = not measured).
	//
	// Together with inMsgs it answers the three questions of issues #5 / #7: the client sent
	// no history, the gateway lost the history, or the body was too long and got silently
	// truncated upstream (measured from ~196 KB on).
	outBytes int
	// compacted means the gateway trimmed the history itself (see fit.go). Tracked so the
	// near-cap warning below only fires for bodies the caller actually sent that big.
	compacted bool

	// ua / ip identify the caller (see withClient). Kept so logs can answer "who is sending".
	ua string
	ip string
	// affinity / prefix are the session and prefix fingerprints (see withAffinity / withHistory).
	affinity string
	prefix   string

	// state is the shared "already recorded" marker. reqLog is a value type (handlers pass it
	// by value), so the marker must live behind a pointer: done may be called from different
	// branches, and only the first call taking effect prevents logging the same request twice.
	state *reqLogState
}

// reqLogState is the state shared across reqLog copies.
type reqLogState struct {
	recorded atomic.Bool
}

// newReqLog fixes the common fields of one request. acct may be nil (no account picked yet).
func (s *Server) newReqLog(key string, acct *deepai.Account, model, endpoint string, stream bool, start time.Time, inLen int) reqLog {
	return reqLog{
		s: s, key: key, acct: acct, model: model,
		endpoint: endpoint, stream: stream, start: start, inLen: inLen,
		state: &reqLogState{},
	}
}

// withHistory records the size of the replayed history (message count / whether a system prompt is present).
//
// It includes no message bodies: used only to distinguish "client sent no history" from
// "the gateway lost the history" in logs.
func (l reqLog) withHistory(payload map[string]any) reqLog {
	l.inMsgs, l.hasSys = historyStats(payload)
	// Also record the prefix fingerprint: paired with the session fingerprint recorded by
	// withAffinity, it distinguishes "the client rewrites the prefix every turn" from
	// "account switch / TTL expiry" - both of which show zero hits.
	l.prefix = prefixFingerprint(payload)
	return l
}

// withAffinity records the session stickiness identifier (caller-supplied, or the gateway-derived `aa1-…`).
//
// Truncated to 64 chars: affinity comes from headers / the request body and may be stuffed
// with arbitrarily long strings, while stickiness matching itself has charset and length
// limits (affinityPattern).
func (l reqLog) withAffinity(a string) reqLog {
	l.affinity = truncateRunes(strings.TrimSpace(a), 64)
	return l
}

// withOutboundBytes records the actual request-body byte size sent to the upstream.
//
// Pass len(body) on paths where the body is already serialized; never log the body itself.
func (l reqLog) withCompacted() reqLog {
	l.compacted = true
	return l
}

func (l reqLog) withOutboundBytes(n int) reqLog {
	l.outBytes = n
	return l
}

// withClient records caller identification (UA and real source IP).
//
// The production chain is Cloudflare -> nginx -> gateway, so RemoteAddr is always a loopback
// or edge address; only forwarded headers reveal the true caller. Prefer the first segment of
// CF-Connecting-IP / X-Forwarded-For and fall back to RemoteAddr only when neither exists.
// UA is truncated to the first 120 chars: it contains client-built overly long strings and
// whole-payload-stuffed-into-header anomalies, so it cannot be persisted as an unbounded field.
func (l reqLog) withClient(r *http.Request) reqLog {
	if r == nil {
		return l
	}
	l.ua = truncateRunes(strings.TrimSpace(r.Header.Get("User-Agent")), 120)
	l.ip = clientAddr(r)
	return l
}

// clientAddr returns the real client address (falling back by decreasing trustworthiness).
func clientAddr(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
		return truncateRunes(v, 64)
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		if first := strings.TrimSpace(strings.Split(v, ",")[0]); first != "" {
			return truncateRunes(first, 64)
		}
	}
	return truncateRunes(guard.ClientIP(r.RemoteAddr), 64)
}

// truncateRunes truncates by characters (not bytes) to avoid mangling UTF-8.
func truncateRunes(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n])
}

// done writes one request log entry; a nil err is treated as success (HTTP 200), otherwise the status code derives from the error.
//
// Idempotent: each request is logged exactly once. That way "a branch that returns early forgot to
// log / an added defer safety net" never causes double counting, and callers need not check
// whether it was already logged.
func (l reqLog) done(outLen int, usage gateway.Usage, err error) {
	l.doneStatus(StatusOf(err), outLen, usage, err)
}

// doneStatus is identical to done, but the status code is supplied by the caller.
//
// Used when "the response was already written to the client with some code and the log must
// additionally explain why": typically the upstream returned non-JSON and we passed it through
// as 200 - the log keeps both the 200 (what the client actually received) and the failure reason
// (Record counts e.Err != "" as a failure, so nothing falls out of the stats).
func (l reqLog) doneStatus(status int, outLen int, usage gateway.Usage, err error) {
	if l.s == nil || l.state == nil {
		return
	}
	if !l.state.recorded.CompareAndSwap(false, true) {
		return
	}
	e := store.LogEntry{
		Time:             time.Now().Unix(),
		Key:              mask(l.key),
		Model:            l.model,
		Endpoint:         l.endpoint,
		Stream:           l.stream,
		Status:           status,
		LatencyMS:        time.Since(l.start).Milliseconds(),
		PromptLen:        l.inLen,
		OutputLen:        outLen,
		Messages:         l.inMsgs,
		Sys:              l.hasSys,
		TokensIn:         usage.PromptTokens,
		TokensOut:        usage.CompletionTokens,
		CachedTokens:     usage.CachedTokens,
		CacheWriteTokens: usage.CacheWriteTokens,
		Cost:             usage.Cost,
	}
	if l.acct != nil {
		e.Account = l.acct.ID
	}
	if l.ua != "" {
		e.UA = l.ua
	}
	if l.ip != "" {
		e.IP = l.ip
	}
	if l.affinity != "" {
		e.Affinity = l.affinity
	}
	if l.prefix != "" {
		e.Prefix = l.prefix
	}
	if l.outBytes > 0 {
		e.BodyBytes = l.outBytes
		e.Compacted = l.compacted
		// 90% threshold: leave a little headroom for the system message added on retry / retries before an error.
		// A body the gateway compacted sits at the limit by construction, so warning about it would
		// flag every long conversation as a problem when it is the fix.
		if limit := respstate.ContextBodyBytes(); !l.compacted && limit > 0 && l.outBytes >= limit*9/10 {
			e.BodyNearCap = true
			logx.Warn("upstream request body near the silent truncation threshold (issue #7)",
				"endpoint", l.endpoint, "model", l.model,
				"bytes", l.outBytes, "limit", limit)
		}
	}
	if err != nil {
		e.Err = err.Error()
	}
	l.s.Store.Record(e, outLen)
}

// apiKey returns the calling key of this request.
//
// For in-process logic such as shape memory / metrics only; logs and persisted stats use the
// masked view of the key - never write the full key into logs.
func (l reqLog) apiKey() string { return l.key }
