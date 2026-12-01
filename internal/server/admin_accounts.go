package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/upstream/deepai"
)

// --- Account management endpoints and quota probing ---

// Action values for the account management endpoints.
const (
	actionImport        = "import"
	actionManual        = "manual"
	actionEnroll        = "enroll"
	actionRemove        = "remove"
	actionToggle        = "toggle"
	actionClearErrors   = "clear-errors"
	actionAssignMachine = "assign-machine"
	actionAssignProxy   = "assign-proxy"
	actionSetGroup      = "set-group"
	actionMarkVerified  = "mark-verified"
)

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	// Same path dispatches by method: GET is the paginated query, POST performs mutations.
	if r.Method == http.MethodGet {
		s.handleAdminAccountsPage(w, r)
		return
	}
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only / POST", "invalid_request_error")
		return
	}
	// Two-step parsing: read the action first, then let the specific action parse its own fields (see admin_actions.go).
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "request body parse failed", "invalid_request_error")
		return
	}
	var env adminActionEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "request body parse failed", "invalid_request_error")
		return
	}
	if fn, ok := adminActions[env.Action]; ok {
		fn(s, w, raw)
		return
	}
	httpx.WriteErr(w, http.StatusBadRequest, "unknown action: "+env.Action, "invalid_request_error")
}

// handleAdminCheckin queries Theos quotas for a batch of accounts.
//
// Optional parameters:
//   - id: probe only this account;
//   - group: probe only accounts in this group;
//   - stale_only: probe only accounts whose quota is stale (refresh_at passed / never probed / older than 15 minutes);
//   - limit: at most how many to probe in this batch (default and cap are both poolsvc.MaxCheckinBatch).
//
// The response carries total / probed / remaining: probing the full pool of issue #653 takes 11 minutes,
// so a single request handles one batch only; the console continues with the next batch based on
// remaining (probed accounts get their checked_at pushed to now, so the next batch naturally picks
// unprobed ones and does not burn quota twice).
func (s *Server) handleAdminCheckin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	var body struct {
		ID        string `json:"id"`
		Group     string `json:"group"`
		Limit     int    `json:"limit"`
		StaleOnly bool   `json:"stale_only"`
	}
	// Parameters may be omitted (equivalent to "probe a batch of all accounts"), but malformed JSON must error.
	if !httpx.DecodeOptionalJSON(w, r, &body) {
		return
	}

	now := time.Now()
	var targets []*deepai.Account
	switch {
	case strings.TrimSpace(body.ID) != "":
		if a := s.Store.Account(body.ID); a != nil {
			targets = append(targets, a)
		}
	default:
		group := strings.TrimSpace(body.Group)
		for _, a := range s.Store.Accounts() {
			if group != "" && !strings.EqualFold(a.GroupName(), group) {
				continue
			}
			if body.StaleOnly && !poolsvc.NeedsRefresh(a, now, 0) {
				continue
			}
			targets = append(targets, a)
		}
	}
	total := len(targets)

	// Probe "quota just refreshed / never probed" accounts first, so batching is meaningful.
	poolsvc.SortByDue(targets, now)
	limit := body.Limit
	if limit <= 0 || limit > poolsvc.MaxCheckinBatch {
		limit = poolsvc.MaxCheckinBatch
	}
	batch := targets
	if len(batch) > limit {
		batch = batch[:limit]
	}

	// Finish probing this batch even if the page closes: results are persisted and visible after reopen.
	// Without WithoutCancel, the browser switching tabs (fetch aborted) would leave half the batch
	// stuck in its old state, which looks like a "refresh failure" in the console.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
	defer cancel()
	out := s.Pool.ProbeBatch(ctx, batch, 30*time.Second, true)

	results := make([]map[string]any, 0, len(out))
	settled := make(map[string]bool, len(out))
	probed := 0
	for _, o := range out {
		if o.Account == nil {
			continue
		}
		item := map[string]any{"id": o.Account.ID, "name": o.Account.Name}
		switch {
		case o.Skipped:
			// A probe is already running: neither a failure nor probed this round, so it does NOT go into settled.
			// Putting it into settled would make remaining treat it as "already probed" and converge, while its
			// state is actually still unknown; leaving it out lets the next batch count it into remaining again,
			// and it resolves naturally once the other probe finishes.
			item["ok"] = true
			item["skipped"] = true
			item["note"] = "probe already in progress"
		default:
			settled[o.Account.ID] = true
			probed++
			if o.Allowance == nil && o.Err == nil {
				item["ok"] = false
				item["err"] = "probe canceled"
			} else {
				item["ok"] = o.Err == nil
				item["theos"] = o.Allowance
				if o.Err != nil {
					item["err"] = o.Err.Error()
				}
			}
		}
		results = append(results, item)
	}

	// remaining is the number of accounts in the filtered set that are still stale and not in this batch,
	// not total - probed: otherwise every batch would leave the same in-flight/failed accounts behind
	// and the console would retry them endlessly.
	remaining := 0
	for _, a := range targets {
		if settled[a.ID] {
			continue
		}
		if poolsvc.NeedsRefresh(a, now, 0) {
			remaining++
		}
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"total":     total,
		"probed":    probed,              // accounts a probe was actually started for (skipped not counted)
		"skipped":   len(batch) - probed, // skipped this round because a probe was already running
		"remaining": remaining,
		"results":   results,
	})
}
