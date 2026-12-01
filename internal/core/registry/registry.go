// Package registry maintains the externally exposed model list and alias resolution.
//
// The DeepAI Code model catalog is served dynamically by the upstream /deepai_code/models; this package only performs resolution and alias expansion over cached snapshots and makes no network requests.
package registry

import (
	"strings"

	"autodeepai/internal/core/model"
)

// Resolve maps a user-provided model name to a model in the catalog.
//
// Tries in order: strip the deepai/ prefix -> exact ID -> custom aliases -> built-in aliases ->
// substring match -> fall back to defaultID -> fall back to the first model.
//
// Unrecognized names do not error but fall back: this way any client (Claude Code / Cline /
// OpenAI SDK) works out of the box with its preferred model name.
func Resolve(catalog []model.Model, aliases map[string]string, name, defaultID string) model.Model {
	if m, ok := ResolveStrict(catalog, aliases, name, defaultID); ok {
		return m
	}
	n := normalize(name)
	if n != "" {
		// Loose match: the model ID contains the user input, or the user input contains the model ID.
		for _, m := range catalog {
			if strings.Contains(strings.ToLower(m.ID), n) {
				return m
			}
		}
	}

	if m, ok := lookup(catalog, normalize(defaultID)); ok {
		return m
	}
	if len(catalog) > 0 {
		return catalog[0]
	}
	return model.DefaultModelEntry()
}

// ResolveStrict matches the "evidence-based" resolution part of Resolve but performs no implicit fallback.
//
// Tries in order: strip prefix -> exact ID -> custom aliases -> built-in aliases -> model name match.
// If nothing matches, returns ok=false; it **never** falls back to the default model and **never** does substring matching.
//
// This backs strict mode (Settings.StrictModel): substring matching would resolve "gpt-6" to
// the first "gpt-6-*" in the catalog (possibly a different model), and default fallback would turn any typo
// into the default model - both make the caller believe it tested A while actually running B.
func ResolveStrict(catalog []model.Model, aliases map[string]string, name, defaultID string) (model.Model, bool) {
	n := normalize(name)
	if n == "" {
		return model.Model{}, false
	}
	if m, ok := lookup(catalog, n); ok {
		return m, true
	}
	if target, ok := lookupAlias(aliases, n); ok {
		if m, ok := lookup(catalog, target); ok {
			return m, true
		}
	}
	if target, ok := builtinAliases[n]; ok {
		if m, ok := lookup(catalog, target); ok {
			return m, true
		}
	}
	for _, m := range catalog {
		if n == strings.ToLower(strings.ReplaceAll(m.Name, " ", "-")) {
			return m, true
		}
	}
	return model.Model{}, false
}

// Suggest returns catalog IDs related to name, for actionable error hints in strict mode.
//
// Hint-only; not used in resolution. Similarity just means "close enough": a substring hit, or the same first 4 characters ignoring punctuation
// (`gpt-6-sol` ↔ `gpt-6.1-sol` / `gpt-6-luna`,
// `mimo-v2.6-flash` ↔ `mimo-2.6-flash`).
func Suggest(catalog []model.Model, name string, max int) []string {
	n := normalize(name)
	if n == "" || max <= 0 {
		return nil
	}
	key := similarityKey(n)
	out := make([]string, 0, max)
	for _, m := range catalog {
		id := strings.ToLower(m.ID)
		label := normalize(m.Name)
		near := strings.Contains(id, n) || strings.Contains(n, id) || strings.Contains(label, n)
		if !near {
			near = commonPrefix(key, similarityKey(m.ID)) >= 4
		}
		if !near {
			continue
		}
		out = append(out, m.ID)
		if len(out) >= max {
			break
		}
	}
	return out
}

// similarityKey strips separators, so `6.1` vs `6-1` and "v2.6" vs "2.6" compare equal.
func similarityKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func commonPrefix(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// List returns the external model list (including custom aliases).
func List(catalog []model.Model, aliases map[string]string) []model.Model {
	out := make([]model.Model, len(catalog))
	copy(out, catalog)
	for alias, target := range aliases {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			continue
		}
		if m, ok := lookup(catalog, normalize(target)); ok {
			m.ID = alias
			m.Name = alias + " → " + m.Name
			out = append(out, m)
		}
	}
	return out
}

// builtinAliases maps common client model names to DeepAI models.
// Only the default free model is included: users can override any target in the console.
var builtinAliases = map[string]string{
	"deepai":            model.DefaultModel,
	"deepai-code":       model.DefaultModel,
	"default":           model.DefaultModel,
	"gpt-3.5-turbo":     model.DefaultModel,
	"gpt-4":             model.DefaultModel,
	"gpt-4o":            model.DefaultModel,
	"gpt-4o-mini":       model.DefaultModel,
	"gpt-4.1":           model.DefaultModel,
	"claude-3-5-sonnet": model.DefaultModel,
	"claude-sonnet-4":   model.DefaultModel,
	"claude-3-haiku":    model.DefaultModel,
	"deepseek-chat":     model.DefaultModel,
	"glm-4-flash":       model.DefaultModel,
}

func normalize(name string) string {
	n := strings.TrimSpace(strings.ToLower(name))
	// Clients commonly use deepai/<id> or openai/<id> prefixes.
	for _, prefix := range []string{"deepai/", "deepai:", "openai/", "openai:"} {
		if strings.HasPrefix(n, prefix) {
			n = strings.TrimSpace(strings.TrimPrefix(n, prefix))
			break
		}
	}
	// Whitespace in model names acts as a separator: "Claude Opus 5.5" and "claude-opus-5.5" are equivalent.
	return strings.Join(strings.Fields(n), "-")
}

func lookup(catalog []model.Model, id string) (model.Model, bool) {
	if id == "" {
		return model.Model{}, false
	}
	for _, m := range catalog {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	return model.Model{}, false
}

func lookupAlias(aliases map[string]string, key string) (string, bool) {
	for k, v := range aliases {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			return normalize(v), true
		}
	}
	return "", false
}

// Find returns the model whose ID exactly matches.
func Find(catalog []model.Model, id string) (model.Model, bool) {
	return lookup(catalog, normalize(id))
}
