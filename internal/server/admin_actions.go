package server

// The 10 account-management actions each get one handler function.
//
// Before the refactor this was a 255-line switch sharing one 30-field "universal request body": `action=remove` needs only an id yet shared a struct with `action=enroll`,
// making required vs optional fields impossible to tell.
//
// Parsing is now two steps:
//  1. first decode only `action` (adminActionEnvelope);
//  2. then decode the action's own minimal struct.
//
// The benefit: each action's inputs are spelled out in its signature, and adding an action means one function
// plus one table row; no function grows.
//
// One behavioral difference: if an action's request body carries invalid fields that only **another** action uses,
// decoding used to fail entirely; now they are ignored. This only makes the API more forgiving.

import (
	"encoding/json"
	"net/http"
	"strings"

	"autodeepai/internal/core/credimport"
	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/platform/machine"
	"autodeepai/internal/upstream/deepai"
	"autodeepai/internal/upstream/proxy"
)

// adminActionEnvelope carries only the action itself, for the first decode pass.
type adminActionEnvelope struct {
	Action string `json:"action"`
}

// adminActionFunc handles one action: it writes the full response itself (including errors).
type adminActionFunc func(s *Server, w http.ResponseWriter, raw []byte)

// adminActions is the action -> handler table.
//
// To add an action: add a constant (admin_accounts.go), a function, and one table row;
// do not forget its own minimal request struct.
var adminActions = map[string]adminActionFunc{
	actionImport:        (*Server).adminImport,
	actionManual:        (*Server).adminManual,
	actionEnroll:        (*Server).adminEnroll,
	actionRemove:        (*Server).adminRemove,
	actionToggle:        (*Server).adminToggle,
	actionClearErrors:   (*Server).adminClearErrors,
	actionAssignMachine: (*Server).adminAssignMachine,
	actionAssignProxy:   (*Server).adminAssignProxy,
	actionMarkVerified:  (*Server).adminMarkVerified,
	actionSetGroup:      (*Server).adminSetGroup,
}

// decodeAction decodes the raw request body into an action's own struct.
func decodeAction[T any](w http.ResponseWriter, raw []byte) (T, bool) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		var zero T
		httpx.WriteErr(w, http.StatusBadRequest, "request body parse failed", "invalid_request_error")
		return zero, false
	}
	return v, true
}

// --- Per-action request structs (only fields that action actually uses) ---

type adminImportReq struct {
	Dir string `json:"dir"`
}

type adminManualReq struct {
	APIKey string `json:"api_key"`
	Name   string `json:"name"`
	Group  string `json:"group"`
}

// adminEnrollReq is the enroll request: the registration pipeline sends identity + fingerprint + pre-probe results.
type adminEnrollReq struct {
	Email          string `json:"email"`
	Password       string `json:"password"`
	Username       string `json:"username"`
	APIKey         string `json:"api_key"`
	SessionID      string `json:"session_id"`
	CSRFToken      string `json:"csrftoken"`
	UserPK         int64  `json:"user_pk"`
	Plan           string `json:"plan"`
	EmailVerified  bool   `json:"email_verified"`
	Group          string `json:"group"`
	Proxy          string `json:"proxy"`
	Fingerprint    string `json:"fingerprint"`
	MachineID      string `json:"machine_id"`
	UserAgent      string `json:"user_agent"`
	AcceptLanguage string `json:"accept_language"`
	SecCHUA        string `json:"sec_chua"`
	Platform       string `json:"platform"`

	//
	// SkipProbe lets the caller skip the /theos probe at enrollment: the registration pipeline just verified liveness and sent theos_balance / theos_granted along; probing again is slow (~2s) and adds a new failure point.
	SkipProbe    bool   `json:"skip_probe"`
	TheosBalance string `json:"theos_balance"`
	TheosGranted string `json:"theos_granted"`
}

// adminIDReq is the common shape for "operate on a single account by id".
type adminIDReq struct {
	ID string `json:"id"`
}

type adminAssignProxyReq struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	// Reassign=true overwrites an existing proxy; Clear=true empties it (for rollback).
	Reassign bool `json:"reassign"`
	Clear    bool `json:"clear"`
}

type adminMarkVerifiedReq struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

type adminSetGroupReq struct {
	ID        string `json:"id"`
	Group     string `json:"group"`
	FromGroup string `json:"from_group"`
}

// --- Action implementations ---

// adminImport imports credentials from the local desktop client.
func (s *Server) adminImport(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminImportReq](w, raw)
	if !ok {
		return
	}
	results, err := credimport.ImportAllFromDesktop(body.Dir)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "import failed: "+err.Error(), "invalid_request_error")
		return
	}
	imported := make([]map[string]any, 0, len(results))
	for _, res := range results {
		isNew := s.Store.UpsertAccount(res.Account)
		imported = append(imported, map[string]any{
			"id": res.Account.ID, "name": res.Account.Name,
			"username": res.Account.Username, "path": res.Path, "new": isNew,
		})
	}
	if !s.persistOrFail(w) {
		return
	}
	for _, res := range results {
		s.Pool.ProbeAndSaveAsync(res.Account)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(imported), "imported": imported})
}

// adminManual creates an account from a manually pasted API key.
func (s *Server) adminManual(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminManualReq](w, raw)
	if !ok {
		return
	}
	acct, err := credimport.AccountFromAPIKey(body.APIKey, body.Name, "manual", false)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if strings.TrimSpace(body.Group) != "" {
		acct.Group = strings.TrimSpace(body.Group)
	}
	isNew := s.Store.UpsertAccount(acct)
	if !s.persistOrFail(w) {
		return
	}
	s.Pool.ProbeAndSaveAsync(acct)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "new": isNew, "id": acct.ID})
}

// adminEnroll writes a liveness-verified account into the pool (the only write entry point).
func (s *Server) adminEnroll(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminEnrollReq](w, raw)
	if !ok {
		return
	}
	reg := deepai.Registration{
		Email: body.Email, Password: body.Password, Username: body.Username,
		APIKey: body.APIKey, SessionID: body.SessionID, CSRFToken: body.CSRFToken,
		UserPK: body.UserPK, Plan: body.Plan, EmailVerified: body.EmailVerified,
		Group: body.Group, Proxy: body.Proxy, Fingerprint: body.Fingerprint,
		MachineID: strings.TrimSpace(body.MachineID),
		UserAgent: strings.TrimSpace(body.UserAgent), AcceptLanguage: strings.TrimSpace(body.AcceptLanguage),
		SecCHUA: strings.TrimSpace(body.SecCHUA), Platform: strings.TrimSpace(body.Platform),
		Source: "register",
	}
	// Every account needs its own machine fingerprint; otherwise the upstream's daily free allowance becomes exclusive against other accounts.
	if reg.MachineID == "" {
		reg.MachineID = machine.NewUUID()
	}
	acct, err := credimport.AccountFromRegistration(reg)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}

	// When the caller already verified liveness and attached results, trust them; otherwise probe here (console manual enrollment takes this path).
	var al *deepai.Allowance
	balance, granted := strings.TrimSpace(body.TheosBalance), strings.TrimSpace(body.TheosGranted)
	if body.SkipProbe && balance != "" {
		al = poolsvc.AllowanceFromEnroll(balance, granted, "")
	} else {
		probed, err := s.Pool.ProbeAccountQuota(acct)
		if err != nil {
			if deepai.IsSocialLoginRequired(err) {
				httpx.WriteErr(w, http.StatusBadRequest, "the upstream now requires Google/Apple login (social_login_required); this key cannot run inference", "social_login_required")
				return
			}
			httpx.WriteErr(w, http.StatusBadRequest, "key liveness check failed: "+err.Error(), "invalid_request_error")
			return
		}
		al = probed
		if balance != "" {
			al.Balance = balance
		}
		if granted != "" {
			al.Granted = granted
		}
	}

	id, isNew, err := s.Pool.EnrollRegistration(reg, al)
	if err != nil {
		httpx.WriteErr(w, http.StatusInternalServerError, "enroll failed: "+err.Error(), "server_error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": id, "new": isNew,
		"email_verified": body.EmailVerified, "theos": al,
	})
}

func (s *Server) adminRemove(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminIDReq](w, raw)
	if !ok {
		return
	}
	removed := s.Store.RemoveAccount(body.ID)
	if removed && !s.persistOrFail(w) {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": removed})
}

func (s *Server) adminToggle(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminIDReq](w, raw)
	if !ok {
		return
	}
	if !s.Store.UpdateAccount(body.ID, func(a *deepai.Account) { a.Enabled = !a.Enabled }) {
		httpx.WriteErr(w, http.StatusNotFound, "account not found", "not_found_error")
		return
	}
	if !s.persistOrFail(w) {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) adminClearErrors(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminIDReq](w, raw)
	if !ok {
		return
	}
	if !s.Store.UpdateAccount(body.ID, func(a *deepai.Account) {
		a.Failures = 0
		a.Status = "unknown"
		a.LastErr = ""
	}) {
		httpx.WriteErr(w, http.StatusNotFound, "account not found", "not_found_error")
		return
	}
	if !s.persistOrFail(w) {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminAssignMachine fills in a distinct machine fingerprint for existing accounts.
//
// Only empty values are filled; existing fingerprints are never overwritten (overwriting would invalidate the allowance ownership the upstream already associated with the account).
func (s *Server) adminAssignMachine(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminIDReq](w, raw)
	if !ok {
		return
	}
	var targets []*deepai.Account
	assigned := s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		if body.ID != "" && a.ID != body.ID {
			return false
		}
		if strings.TrimSpace(a.MachineID) != "" {
			return false
		}
		a.MachineID = machine.NewUUID()
		targets = append(targets, a.Clone())
		return true
	})
	if !s.persistOrFail(w) {
		return
	}
	// Re-probe the allowance so scheduling immediately sees the quota under the new fingerprint.
	// Use the registered batch entry point: process shutdown waits for this persistence to complete.
	s.Pool.ProbeBatchAsync(targets)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "assigned": assigned})
}

// adminClearProxy is assign-proxy's clear branch: empty the matching accounts' proxies (for rollback).
func (s *Server) adminClearProxy(w http.ResponseWriter, match func(*deepai.Account) bool) {
	cleared := s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		if !match(a) || strings.TrimSpace(a.Proxy) == "" {
			return false
		}
		a.Proxy = ""
		return true
	})
	if !s.persistOrFail(w) {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

// adminAssignProxy round-robins the registration proxy pool (PROXY_POOL / PROXY_POOL_FILE) to pool accounts.
//
// By default only empty values are filled; reassign=true overwrites and clear=true empties (rollback).
func (s *Server) adminAssignProxy(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminAssignProxyReq](w, raw)
	if !ok {
		return
	}
	id := strings.TrimSpace(body.ID)
	group := strings.TrimSpace(body.Group)
	match := func(a *deepai.Account) bool {
		if id != "" {
			return a.ID == id
		}
		if group != "" {
			return strings.EqualFold(a.GroupName(), group)
		}
		return true
	}

	if body.Clear {
		s.adminClearProxy(w, match)
		return
	}

	pool, err := s.assignProxyPool()
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "proxy pool configuration error: "+err.Error(), "invalid_request_error")
		return
	}
	if pool == nil || pool.Len() == 0 {
		httpx.WriteErr(w, http.StatusBadRequest, "no proxy pool configured (PROXY_POOL / DEEPAI_REGISTER_PROXY_POOL / PROXY_POOL_FILE)", "invalid_request_error")
		return
	}

	// Pick an egress: prefer the entry with the fewest current accounts; on ties, rotate by cursor.
	//
	//
	// The old behavior built a fresh pool per call, so Next() always started at entry 0 and **every "assign proxy" landed on the same egress** (in production on 2026-11-22, 3 new accounts all crammed onto
	// one residential proxy, effectively sharing one egress IP's daily allowance). The cursor must persist across calls,
	// and occupied entries should be avoided.
	usage := map[string]int{}
	s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		if k := proxyEgressKey(a.Proxy); k != "" {
			usage[k]++
		}
		return false
	})
	leastUsed := func() string {
		best := ""
		bestN := 1 << 30
		for i := 0; i < pool.Len(); i++ {
			p := pool.Next()
			if p == "" {
				continue
			}
			if n := usage[proxyEgressKey(p)]; n < bestN {
				best, bestN = p, n
			}
		}
		return best
	}

	dist := map[string]int{}
	assigned := s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		if !match(a) {
			return false
		}
		if !body.Reassign && strings.TrimSpace(a.Proxy) != "" {
			return false
		}
		p := leastUsed()
		if p == "" {
			return false
		}
		old := proxyEgressKey(a.Proxy)
		a.Proxy = p
		if old != "" {
			usage[old]--
		}
		usage[proxyEgressKey(p)]++
		dist[proxy.ProxyLabel(p)]++
		return true
	})
	if !s.persistOrFail(w) {
		return
	}
	// distinct lets operators see at a glance whether the pool is big enough: 17 accounts over 11 egresses necessarily share.
	distinct := 0
	for _, n := range usage {
		if n > 0 {
			distinct++
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "assigned": assigned, "pool_size": pool.Len(),
		"in_use": distinct, "proxies": dist,
	})
}

// proxyEgressKey normalizes a proxy string into an "egress identifier" (host:port) for counting accounts.
//
// A stored proxy string may or may not carry a scheme (`https://host:port` / `host:port`);
// a plain string comparison would count the same egress as two.
func proxyEgressKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if u, err := proxy.Parse(raw); err == nil && u.Host != "" {
		return strings.ToLower(u.Host)
	}
	return strings.ToLower(raw)
}

// adminMarkVerified fills back email_verified from the background verification pipeline (it may still be false at enrollment).
func (s *Server) adminMarkVerified(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminMarkVerifiedReq](w, raw)
	if !ok {
		return
	}
	if err := s.Pool.MarkVerified(body.ID, body.Email); err != nil {
		httpx.WriteErr(w, http.StatusNotFound, err.Error(), "invalid_request_error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminSetGroup moves accounts to another group (e.g. merging a load-test batch into the daily pool).
//
// When id is empty, migrate in bulk by from_group, handy for relocating a whole batch.
func (s *Server) adminSetGroup(w http.ResponseWriter, raw []byte) {
	body, ok := decodeAction[adminSetGroupReq](w, raw)
	if !ok {
		return
	}
	target := strings.TrimSpace(body.Group)
	if target == "" {
		httpx.WriteErr(w, http.StatusBadRequest, "group must not be empty", "invalid_request_error")
		return
	}
	moved := s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		if body.ID != "" && a.ID != body.ID {
			return false
		}
		if body.FromGroup != "" && !strings.EqualFold(a.GroupName(), body.FromGroup) {
			return false
		}
		if a.GroupName() == target {
			return false
		}
		a.Group = target
		return true
	})
	if !s.persistOrFail(w) {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "moved": moved, "group": target})
}
