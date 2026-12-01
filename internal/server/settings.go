package server

import (
	"context"
	"net/http"

	"autodeepai/internal/core/store"
	"autodeepai/internal/protocol/respstate"
)

// --- Per-request settings snapshot ---
//
//
// Settings is one RLock plus one deep copy of ModelAliases. It used to be read 3-5 times per request
// (CORS -> auth -> rate limit -> handler -> upstream), adding locks and allocations; worse, **a single request could see two different setting versions**
// (the console changed settings mid-request), e.g. rate limiting decided by the new RPS while the timeout budget used the old value.
//
// Now Handler() takes one snapshot at the outermost layer and puts it into context, so all reads within the request see the same copy.

type settingsCtxKey struct{}

// withSettingsSnapshot takes a settings snapshot for each request.
//
// It wraps at the outermost layer (outside CORS): origin validation, auth, rate limiting, the handler, and upstream calls must all see the same settings.
func (s *Server) withSettingsSnapshot(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snap := s.Store.Settings()
		//
		// The request-body limit lives in respstate (history replay must trim first), and that package does not depend on store
		// (to stay unit-testable without the HTTP layer), so this layer pushes the snapshot's value over. One atomic write means that after the console changes settings there is no restart and no periodic resync needed:
		// the next request carries the new value.
		respstate.SetBodyLimit(snap.ContextBodyBytes)
		ctx := context.WithValue(r.Context(), settingsCtxKey{}, snap)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// settingsOf returns this request's settings snapshot; without the middleware (tests calling the handler directly)
// it falls back to a live read.
func (s *Server) settingsOf(ctx context.Context) store.Settings {
	if ctx != nil {
		if v, ok := ctx.Value(settingsCtxKey{}).(store.Settings); ok {
			return v
		}
	}
	return s.Store.Settings()
}

// settings is the *http.Request convenience wrapper for settingsOf.
func (s *Server) settings(r *http.Request) store.Settings {
	if r == nil {
		return s.Store.Settings()
	}
	return s.settingsOf(r.Context())
}
