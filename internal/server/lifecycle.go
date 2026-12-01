package server

import (
	"context"
	"net/http"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/upstream/deepai"
)

// --- Process lifecycle ---

// Close stops background tasks and waits for already-scheduled persistence work to finish.
//
// Why it is needed: quota re-probes / pool liveness checks / on-demand re-probes are all goroutines that "write memory first, then Save()". In the old implementation, main called Save and exited right after closing the HTTP listener; a background task could persist after that final Save
// (or be killed with the process), showing up as "the allowance just probed is gone after restart".
//
// Semantics:
//   - close stopCh, interrupting backoff sleeps of up to 12 minutes inside background tasks;
//   - wait for quotaWG (bounded by ctx; on timeout log only, do not block exit);
//   - close each egress's idle connections, avoiding half-open connections at process exit.
func (s *Server) Close(ctx context.Context) {
	// Close any temporary OAuth loopback listeners still waiting for a browser callback.
	s.Login.closeAll()

	// Stop background tasks and wait for scheduled persistence to finish (interrupt re-probe backoff + wait quotaWG).
	s.Pool.Close(ctx)

	// Sticky bindings batch their writes; one final flush before exit is mandatory (otherwise every session is re-learned after restart).
	s.Pool.FlushSticky()

	s.closeIdleConnections()
	deepai.CloseProofHelpers()
}

// closeIdleConnections closes idle connections of all upstream clients (including per-egress proxy clients).
func (s *Server) closeIdleConnections() {
	closeIdle := func(c *deepai.Client) {
		if c == nil || c.HTTP == nil {
			return
		}
		c.HTTP.CloseIdleConnections()
	}
	closeIdle(s.Up)

	for _, c := range s.proxyClients.snapshot() {
		closeIdle(c)
	}
}

// --- State persistence ---
//
//
// Returning {"ok":true} after mutating memory is not enough for admin actions: with a full disk, a locked file (common on
// Windows), or a read-only directory, the change disappears on restart while the caller still saw success. These two entry points unify that, making save failures observable and (for user actions) returnable.

// persist writes to disk and logs failures without changing the API response.
//
// Used where "the result already exists and saving is best-effort": background probe results, login-enrollment finalization,
// extension endpoints' real-time usage. A failure leaves one warn log line but must not fail the current request.
func (s *Server) persist() {
	if err := s.Store.Save(); err != nil {
		logx.Warn("state file save failed (changes exist only in memory)", "err", err, "path", s.Store.Path())
	}
}

// persistOrFail writes to disk; on failure it responds 500 and returns false, and the caller should return immediately.
//
// For user-initiated changes (adding/removing keys, changing settings, account governance): the semantics of such operations are "persisted", and silently swallowing a failure is lying to the caller.
func (s *Server) persistOrFail(w http.ResponseWriter) bool {
	if err := s.Store.Save(); err != nil {
		logx.Warn("state file save failed", "err", err, "path", s.Store.Path())
		httpx.WriteErr(w, http.StatusInternalServerError,
			"failed to save state (change not persisted): "+err.Error(), "server_error")
		return false
	}
	return true
}
