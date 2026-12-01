package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"autodeepai/internal/core/registry"
	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/httpx"
)

// --- Console admin endpoints ---

// sanitizedSettings returns settings safe to send to the frontend (admin password never leaks).
func sanitizedSettings(st store.Settings) map[string]any {
	return map[string]any{
		"model_aliases":        st.ModelAliases,
		"request_timeout_sec":  st.RequestTimeout,
		"max_retries":          st.MaxRetries,
		"log_keep":             st.LogKeep,
		"cors_origin":          st.CORSOrigin,
		"fallback_model":       st.FallbackModel,
		"strict_model":         st.StrictModel,
		"lane":                 st.Lane,
		"rate_limit_rps":       st.RateLimitRPS,
		"rate_limit_burst":     st.RateLimitBurst,
		"key_concurrency":      st.KeyConcurrency,
		"checkin_block_ms":     st.CheckinBlockMS,
		"preset_desktop_shape": st.PresetDesktopShape,
		// issue #7 / long-tail budgets (added 2026-11-25, all adjustable in the console).
		"context_body_bytes":   st.ContextBodyBytes,
		"body_cap_mode":        st.BodyCapMode,
		"nonstream_budget_sec": st.NonStreamBudget,
		"stream_idle_sec":      st.StreamIdleSec,
		"first_byte_sec":       st.FirstByteSec,
		"show_in_tray":         st.ShowInTray,
		"close_to_tray":        st.CloseToTray,
		"admin_password_set":   st.AdminPassword != "",
	}
}

// --- Console API ---

func (s *Server) handleAdminKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"keys": safeKeyList(s.Store.Keys())})
	case http.MethodPost:
		var body struct {
			Action string `json:"action"`
			Name   string `json:"name"`
			Group  string `json:"group"`
			Key    string `json:"key"`
		}
		// Malformed JSON errors out; an empty body is still legal (equivalent to "create one default key").
		if !httpx.DecodeOptionalJSON(w, r, &body) {
			return
		}
		// action=reveal: returns a single full key on demand for console copy / expand (the list stays masked by default).
		if body.Action == "reveal" {
			ref := strings.TrimSpace(body.Key)
			if ref == "" {
				httpx.WriteErr(w, http.StatusBadRequest, "missing key", "invalid_request_error")
				return
			}
			key := s.resolveKeyRef(ref)
			if !s.keyExists(key) {
				httpx.WriteErr(w, http.StatusNotFound, "key not found (may have been deleted or revoked)", "not_found_error")
				return
			}
			// Full credentials must not enter any proxy or browser cache.
			w.Header().Set("Cache-Control", "no-store")
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
			return
		}
		// action=set-group: only changes the bound group (key value unchanged); other / empty values still create a new key.
		if body.Action == "set-group" {
			ref := strings.TrimSpace(body.Key)
			if ref == "" {
				httpx.WriteErr(w, http.StatusBadRequest, "missing key", "invalid_request_error")
				return
			}
			key := s.resolveKeyRef(ref)
			if !s.keyExists(key) {
				httpx.WriteErr(w, http.StatusNotFound, "key not found (may have been deleted or revoked)", "not_found_error")
				return
			}
			ok := s.Store.SetKeyGroup(key, body.Group)
			if !s.persistOrFail(w) {
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": ok, "group": s.Store.KeyGroup(key)})
			return
		}
		k := s.Store.AddKey(body.Name, body.Group)
		if !s.persistOrFail(w) {
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": k.Key})
	case http.MethodDelete:
		q := r.URL.Query()
		delRef := strings.TrimSpace(q.Get("key"))
		togRef := strings.TrimSpace(q.Get("toggle"))
		if delRef == "" && togRef == "" {
			httpx.WriteErr(w, http.StatusBadRequest, "missing key or toggle parameter", "invalid_request_error")
			return
		}
		// Validate before mutating: resolveKeyRef returns its input unchanged when not found, so existence must be checked explicitly.
		// Otherwise "deleting a nonexistent key" would return 200 {"ok":true} and persist, the console would see success,
		// while the list would not change (typical case: another tab already deleted that key).
		// Validating both refs together serves the same goal: no "delete succeeded, toggle failed" half-done state followed by a 404.
		delKey, togKey := s.resolveKeyRef(delRef), s.resolveKeyRef(togRef)
		if delRef != "" && !s.keyExists(delKey) {
			httpx.WriteErr(w, http.StatusNotFound, "key not found (may have been deleted or revoked)", "not_found_error")
			return
		}
		if togRef != "" && !s.keyExists(togKey) {
			httpx.WriteErr(w, http.StatusNotFound, "key not found (may have been deleted or revoked)", "not_found_error")
			return
		}
		deleted, toggled := false, false
		if delRef != "" {
			deleted = s.Store.DeleteKey(delKey)
		}
		if togRef != "" {
			toggled = s.Store.ToggleKey(togKey)
		}
		if !s.persistOrFail(w) {
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "toggled": toggled})
	default:
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "method not supported", "invalid_request_error")
	}
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		s.Store.ClearLogs()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	case http.MethodGet:
	default:
		// Previously only DELETE was blocked; POST / PUT would return logs as a query result, easily read as "write succeeded".
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only / DELETE", "invalid_request_error")
		return
	}
	// Supports limit / since / endpoint / account / min_status / q.
	// Without parameters, behavior matches the old version (the latest limit entries, default 200).
	f := logFilterFromQuery(r)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"logs":  s.Store.QueryLogs(f),
		"limit": f.Limit,
		"filter": map[string]any{
			"since": f.Since, "endpoint": f.Endpoint, "account": f.Account,
			"min_status": f.MinStatus, "q": f.Keyword,
		},
	})
}

func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.Store.ClearStats()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, s.Store.Stats())
}

// settingsPatch is the settings delta submitted by the console.
//
// All fields are pointers: nil means "not changed this time", distinct from "explicitly set to 0 / empty string".
// This matters most for rate limit settings: 0 is a legal "disable rate limiting" value.
type settingsPatch struct {
	ModelAliases       map[string]string `json:"model_aliases"`
	RequestTimeout     *int              `json:"request_timeout_sec"`
	MaxRetries         *int              `json:"max_retries"`
	LogKeep            *int              `json:"log_keep"`
	CORSOrigin         *string           `json:"cors_origin"`
	AdminPassword      *string           `json:"admin_password"`
	FallbackModel      *string           `json:"fallback_model"`
	StrictModel        *bool             `json:"strict_model"`
	RateLimitRPS       *float64          `json:"rate_limit_rps"`
	RateLimitBurst     *int              `json:"rate_limit_burst"`
	KeyConcurrency     *int              `json:"key_concurrency"`
	CheckinBlockMS     *int              `json:"checkin_block_ms"`
	PresetDesktopShape *bool             `json:"preset_desktop_shape"`
	// issue #7 / long-tail budgets: nil pointer = unchanged this time; 0 = back to default (Normalize handles it).
	ContextBodyBytes   *int    `json:"context_body_bytes"`
	BodyCapMode        *string `json:"body_cap_mode"`
	NonStreamBudgetSec *int    `json:"nonstream_budget_sec"`
	StreamIdleSec      *int    `json:"stream_idle_sec"`
	FirstByteSec       *int    `json:"first_byte_sec"`
	ShowInTray         *bool   `json:"show_in_tray"`
	CloseToTray        *bool   `json:"close_to_tray"`
}

// apply merges the delta into settings (the caller holds the write lock).
func (p settingsPatch) apply(st *store.Settings) {
	if p.ModelAliases != nil {
		st.ModelAliases = p.ModelAliases
	}
	if p.RequestTimeout != nil && *p.RequestTimeout > 0 {
		st.RequestTimeout = *p.RequestTimeout
	}
	if p.MaxRetries != nil && *p.MaxRetries > 0 {
		st.MaxRetries = *p.MaxRetries
	}
	if p.LogKeep != nil && *p.LogKeep > 0 {
		st.LogKeep = *p.LogKeep
	}
	if p.CORSOrigin != nil {
		st.CORSOrigin = *p.CORSOrigin
	}
	if p.AdminPassword != nil {
		st.AdminPassword = strings.TrimSpace(*p.AdminPassword)
	}
	if p.FallbackModel != nil {
		st.FallbackModel = strings.TrimSpace(*p.FallbackModel)
	}
	if p.StrictModel != nil {
		st.StrictModel = *p.StrictModel
	}
	// Rate limit settings allow explicit 0 (disable rate limiting), so the check is nil rather than > 0.
	if p.RateLimitRPS != nil && *p.RateLimitRPS >= 0 {
		st.RateLimitRPS = *p.RateLimitRPS
	}
	if p.RateLimitBurst != nil && *p.RateLimitBurst >= 0 {
		st.RateLimitBurst = *p.RateLimitBurst
	}
	if p.KeyConcurrency != nil && *p.KeyConcurrency >= 0 {
		st.KeyConcurrency = *p.KeyConcurrency
	}
	// The check-in budget allows explicit 0 (= default), so the check is nil rather than > 0.
	if p.CheckinBlockMS != nil && *p.CheckinBlockMS >= 0 {
		st.CheckinBlockMS = *p.CheckinBlockMS
	}
	if p.PresetDesktopShape != nil {
		st.PresetDesktopShape = *p.PresetDesktopShape
	}
	if p.ShowInTray != nil {
		st.ShowInTray = *p.ShowInTray
	}
	if p.CloseToTray != nil {
		st.CloseToTray = *p.CloseToTray
	}
	p.applyBudgets(st)
}

// applyBudgets merges the "issue #7 / long-tail budget" field group.
//
// Split into a separate method to keep apply's complexity from growing: every field here follows the same pattern
// (nil = unchanged this time, 0 = back to default, with the concrete default from store.Normalize).
func (p settingsPatch) applyBudgets(st *store.Settings) {
	if p.ContextBodyBytes != nil && *p.ContextBodyBytes >= 0 {
		st.ContextBodyBytes = *p.ContextBodyBytes
	}
	if p.BodyCapMode != nil {
		st.BodyCapMode = *p.BodyCapMode
	}
	if p.NonStreamBudgetSec != nil && *p.NonStreamBudgetSec >= 0 {
		st.NonStreamBudget = *p.NonStreamBudgetSec
	}
	if p.StreamIdleSec != nil && *p.StreamIdleSec >= 0 {
		st.StreamIdleSec = *p.StreamIdleSec
	}
	if p.FirstByteSec != nil && *p.FirstByteSec >= 0 {
		st.FirstByteSec = *p.FirstByteSec
	}
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteJSON(w, http.StatusOK, sanitizedSettings(s.Store.Settings()))
		return
	}
	var body settingsPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "request body parse failed", "invalid_request_error")
		return
	}
	// Merge into a copy first, then validate; on failure nothing lands: a half-changed state is harder to debug than no change.
	// Validation rules and defaults live on store.Settings (Normalize / Validate),
	// sharing one source of truth with runtime reads.
	next := s.Store.Settings()
	body.apply(&next)
	next = next.Normalize()
	if err := next.Validate(); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	s.Store.UpdateSettings(func(st *store.Settings) { *st = next })
	if !s.persistOrFail(w) {
		return
	}
	saved := s.Store.Settings()
	if s.OnSettingsSaved != nil {
		s.OnSettingsSaved(saved)
	}
	// Budget settings are pull-based on the client side; the next request applies them, no push needed.
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": sanitizedSettings(saved)})
}

// handleAdminModels refreshes the model catalog; GET returns the cache.
func (s *Server) handleAdminModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// Uses s.catalog() / s.defaultModelID() instead of raw Store values:
		// when the catalog is empty (fresh install, upstream unreachable) they supply fallback models, consistent with /v1/models.
		// Otherwise the console model page would be blank while the API still uses the default model.
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"models":         adminModelViews(registry.List(s.catalog(), s.Store.Settings().ModelAliases)),
			"default_model":  s.defaultModelID(),
			"models_updated": s.Store.ModelsUpdated(),
		})
		return
	}
	models, err := s.RefreshModels(r.Context())
	if err != nil {
		httpx.WriteErr(w, http.StatusBadGateway, "failed to refresh model catalog: "+err.Error(), "upstream_error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "count": len(models), "default_model": s.Store.DefaultModel(),
	})
}

// safeKeyList converts the key list into the console-facing view (no full keys).
func safeKeyList(keys []*store.APIKey) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{
			"key": mask(k.Key), "name": k.Name, "group": k.Group, "enabled": k.Enabled,
			"created_at": k.CreatedAt, "last_used": k.LastUsed, "requests": k.Requests,
		})
	}
	return out
}

// mask redacts a sensitive string, keeping only head and tail fragments.
func mask(s string) string {
	if len(s) <= 10 {
		if s == "" {
			return ""
		}
		return s[:1] + "***"
	}
	return s[:6] + "..." + s[len(s)-4:]
}

// shortMachine shows only the first 12 characters of the machine fingerprint.
func shortMachine(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

// maskMachine returns a readable summary of the machine fingerprint.
//
// Account-level machine is the raw UUID; the full value never reaches the console (it decides how the upstream grants quota).
func maskMachine(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) <= 8 {
		return raw
	}
	return raw[:8] + "…"
}
