package server

import (
	"fmt"

	"autodeepai/internal/core/store"
	"autodeepai/internal/protocol/respstate"
)

// bodyCapError means the request body hit the gateway-side safety limit and the console set the disposition to reject.
//
// It is a distinct error type (rather than a plain error) because it must be recognized as 400 in three places, not treated as an upstream failure:
//   - writeUpstreamErr / writeAnthropicUpstreamErr (the message returned to the client)
//   - StatusOf (the status code in request logs)
//
// Otherwise the console would log these as 502, mixing them with genuine proxy failures.
type bodyCapError struct {
	Bytes int
	Limit int
}

func (e *bodyCapError) Error() string {
	return fmt.Sprintf("request body of %d bytes exceeds the gateway safety limit of %d bytes and could not be compacted automatically: "+
		"the upstream silently drops the beginning of the history from about 196 KB (issue #7, usage.prompt_tokens pinned at about 40k). "+
		"Reduce the tools or a single oversized message, or set the console setting Body-cap policy to warn to send it anyway", e.Bytes, e.Limit)
}

// bodyCapReached decides whether this outbound body is over the limit and must be rejected.
//
// Mode semantics (settings.BodyCapMode):
//   - warn (default): do not block; at 90% reqlog adds the body_near_cap marker + alert;
//   - reject: over the limit returns 400 directly; never send a request known to be truncated upstream.
//
// limit <= 0 disables this gate (ContextBodyBytes supports explicit disabling).
func bodyCapReached(settings store.Settings, body []byte) error {
	if settings.BodyCapMode != store.BodyCapReject {
		return nil
	}
	limit := respstate.ContextBodyBytes()
	if limit <= 0 || len(body) <= limit {
		return nil
	}
	return &bodyCapError{Bytes: len(body), Limit: limit}
}
