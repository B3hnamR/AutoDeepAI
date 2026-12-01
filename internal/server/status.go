package server

import (
	"context"
	"errors"
	"net/http"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// Why this lives in server rather than internal/httpx: the mapping must know about "domain errors" (upstream
// HTTPError / client disconnects), which is wiring-layer knowledge. Putting it in httpx would make that
// self-described "pure leaf" HTTP toolkit depend back on deepai and store (the persistence layer).

// StatusOf maps a request's error to the status code recorded in logs.
//
// The real status in HTTPError must take priority: the upstream's 400 (body/model rejected),
// 426 (lane), and 429 (capacity) are all passed to the client as-is by writeUpstreamErr; recording them uniformly as 502 here
// would corrupt the console's "status >= 400" filter, error rates, and attribution.
func StatusOf(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var he *deepai.HTTPError
	if errors.As(err, &he) && he.Status >= 400 && he.Status < 600 {
		return he.Status
	}
	// issue #7 body over-limit under reject mode: it is a caller request problem and must be logged as 400;
	// otherwise it falls into the 502 branch below and gets mixed with genuine proxy / upstream failures.
	var bce *bodyCapError
	if errors.As(err, &bce) {
		return http.StatusBadRequest
	}
	// These two must match writeUpstreamErr's actual responses, otherwise the logged status codes lie:
	//   - client disconnect: writeUpstreamErr writes nothing (the connection is gone) and the log records 499,
	//     not counting as a failure (see store.Record);
	//   - our own timeout: the response code is 504 but logging 502 would mix "upstream 5xx"
	//     with "request timeout".
	if errors.Is(err, context.Canceled) {
		return store.StatusClientGone
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}
