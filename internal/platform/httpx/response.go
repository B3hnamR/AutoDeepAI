// Package httpx gathers business-agnostic HTTP utilities in the gateway: JSON responses, error envelopes,
// request body decoding, gzip middleware and error status mapping.
//
// These functions lived in internal/server among 83 files and 14.6k lines of routing/protocol/
// admin console code. They are pure leaves: depending only on the stdlib, deepai HTTPError and
// store status constants, touching no *Server, so they can be extracted and tested alone.
package httpx

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"
)

// WriteJSON writes a JSON response.
func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("failed to write response: %v", err)
	}
}

// WriteErr writes the gateway unified error envelope.
//
// The code field holds the HTTP status (historical; the frontend classifies by error.type and
// does not rely on code semantics).
func WriteErr(w http.ResponseWriter, code int, msg, typ string) {
	WriteJSON(w, code, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": code},
	})
}

// WriteRawJSON writes already-produced JSON bytes, avoiding re-serialization.
func WriteRawJSON(w http.ResponseWriter, code int, raw []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

// ContextWithTimeout adds a timeout to the request context.
func ContextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}
