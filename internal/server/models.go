package server

import (
	"fmt"
	"strings"
	"time"

	"autodeepai/internal/core/registry"
	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/upstream/deepai"
)

// catalog returns the current model catalog; when empty it falls back to the built-in default models,
// so first start (before the upstream catalog is fetched) can still answer.
func (s *Server) catalog() []deepai.Model {
	catalog := s.Store.Models()
	if len(catalog) == 0 {
		return []deepai.Model{deepai.DefaultModelEntry()}
	}
	return catalog
}

// probeAccount returns an account usable for "catalog / lane probing".
//
// Since 2026-11-14 the upstream requires an Api-Key for /models as well (otherwise 401 auth_required),
// and neither probe consumes Theos or depends on account identity, so any account's key works.
// Selection order: ready with a machine fingerprint -> any enabled account with a key -> nil (no credentials).
func (s *Server) probeAccount() *deepai.Account {
	var fallback *deepai.Account
	now := time.Now()
	for _, a := range s.Store.Accounts() {
		if a == nil || !a.Enabled || strings.TrimSpace(a.APIKey) == "" {
			continue
		}
		if fallback == nil {
			fallback = a
		}
		if deepai.AccountReady(a, now) && a.MachineID != "" {
			return a
		}
	}
	return fallback
}

// resolveModel resolves the request model with the current catalog + aliases (loose: falls back when unresolvable, never fails).
func (s *Server) resolveModel(name string) deepai.Model {
	m, _ := s.resolveModelOK(name)
	return m
}

// resolveModelOK resolves the model name and reports whether it matched the catalog "justifiably".
//
// Order: exact ID -> custom alias -> builtin alias -> model name -> (non-strict mode) substring
// -> default model / first catalog entry. ok=false only occurs in strict mode.
//
// The point of strict mode (Settings.StrictModel): loose fallback silently turns typos
// into a completely different model (e.g. gpt-6-sol -> glm-5.3-flash),
// so callers think they tested A while actually running B.
func (s *Server) resolveModelOK(name string) (deepai.Model, bool) {
	catalog := s.catalog()
	settings := s.Store.Settings()
	def := s.defaultModelID()
	if m, ok := registry.ResolveStrict(catalog, settings.ModelAliases, name, def); ok {
		return m, true
	}
	if settings.StrictModel {
		return deepai.Model{}, false
	}
	return registry.Resolve(catalog, settings.ModelAliases, name, def), true
}

// requireQuotaFor reports whether the model must land on an account "with positive balance".
//
// Paid models (theosPerRequest > 0) consume account Theos; picking a negative-balance account only yields
// a 403 theos_exhausted to retry; free models have no such constraint, so quota does not gate them
// (2026-11-25 in production: 3 negative-balance accounts were still being selected for paid requests).
func (s *Server) requireQuotaFor(modelID string) bool {
	m, ok := s.resolveModelOK(modelID)
	return ok && !m.Free()
}

// defaultModelID returns the fallback target: the settings' fallback model first, otherwise the catalog default.
//
// When the catalog default is an empty string, take the first catalog entry one step further: otherwise "default model"
// would display as empty while inference actually fell back to the first catalog entry (line 37 of registry.Resolve) — inconsistent.
func (s *Server) defaultModelID() string {
	catalog := s.catalog()
	settings := s.Store.Settings()
	def := strings.TrimSpace(s.Store.DefaultModel())
	if def == "" && len(catalog) > 0 {
		def = catalog[0].ID
	}
	if settings.FallbackModel == "" {
		return def
	}
	if m, ok := registry.Find(catalog, settings.FallbackModel); ok {
		return m.ID
	}
	return settings.FallbackModel
}

// unknownModelMessage generates the actionable error message for strict mode.
//
// A bare "model does not exist" leaves callers clueless; near candidates (gpt-6.1-sol is near gpt-6-sol)
// make it obvious whether it is a typo or an unsupported channel.
func (s *Server) unknownModelMessage(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "(empty)"
	}
	msg := fmt.Sprintf("model %q is not in the upstream catalog (strict mode is on; no silent fallback)", name)
	if picks := registry.Suggest(s.catalog(), name, 6); len(picks) > 0 {
		msg += "; similar models: " + strings.Join(picks, ", ")
	}
	msg += ". See GET /v1/models for available models; or map this name to a catalog model under \"Model aliases\" in the console."
	return msg
}

// adminModelViews converts catalog entries into the console-facing view.
//
// Compared to a bare deepai.Model it only adds two things:
//   - free: shares the **same source** as Model.Free(). If the frontend computed its own criteria and
//     they disagreed, the console would say free while actually billing (or vice versa);
//   - theosPerSecond explicitly: its JSON tag is omitempty, so the frontend cannot get the key when empty.
func adminModelViews(models []deepai.Model) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"id":              m.ID,
			"name":            m.Name,
			"reasoning":       m.Reasoning,
			"input":           m.Input,
			"contextWindow":   m.ContextWindow,
			"maxTokens":       m.MaxTokens,
			"premier":         m.Premier,
			"api":             m.API,
			"theosPerRequest": m.TheosPerRequest,
			"theosPerSecond":  m.TheosPerSecond,
			"free":            m.Free(),
			// Effective cap (measured): contextWindow is the upstream nominal value; same source as /v1/models'
			// effective_context_window / context_body_bytes.
			"effectiveContextWindow": respstate.EffectiveContextWindow(m.ID, m.ContextWindow),
			"contextBodyBytes":       respstate.ContextBodyBytes(),
		})
	}
	return out
}
