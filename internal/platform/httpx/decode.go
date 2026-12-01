package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// MaxRequestBody caps inbound request body size (32 MiB).
const MaxRequestBody = 32 << 20

// ReadBodyWithLimit reads the inbound request body (32 MiB cap).
func ReadBodyWithLimit(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBody))
}

// DecodeOptionalJSON decodes an "optional" JSON request body.
//
// An empty body is valid (typical: refresh all quotas with no filter), but **malformed JSON must error**:
// silently treating it as an empty request makes callers think params applied (historical: POST /admin/api/keys
// with a wrong field created an empty-name key and still returned 200).
func DecodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(dst)
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		WriteErr(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error")
		return false
	}
	WriteErr(w, http.StatusBadRequest, "request body is not valid JSON: "+err.Error(), "invalid_request_error")
	return false
}

// DecodeJSONRequest reads and decodes the inbound JSON request body.
//
// The three inference entries (chat / responses / anthropic) each wrote "read body -> check limit ->
// unmarshal -> write error", so one edit left two copies stale. Protocol differences (OpenAI / Anthropic
// error envelopes) are injected via the fail callback, leaving one implementation.
func DecodeJSONRequest[T any](w http.ResponseWriter, r *http.Request, fail func(code int, msg string)) (T, bool) {
	var v T
	raw, err := ReadBodyWithLimit(w, r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			fail(http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			fail(http.StatusBadRequest, "failed to read request body: "+err.Error())
		}
		return v, false
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		fail(http.StatusBadRequest, "failed to parse request body: "+err.Error())
		return v, false
	}
	return v, true
}
