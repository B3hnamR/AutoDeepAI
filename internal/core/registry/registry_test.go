package registry

import (
	"testing"

	"autodeepai/internal/core/model"
)

func catalog() []model.Model {
	return []model.Model{
		{ID: "glm-5.3-flash", Name: "GLM 5.3 Flash"},
		{ID: "gpt-6-luna", Name: "GPT 6 Luna"},
		{ID: "claude-opus-5-5", Name: "Claude Opus 5.5"},
	}
}

func TestResolveExact(t *testing.T) {
	got := Resolve(catalog(), nil, "gpt-6-luna", "")
	if got.ID != "gpt-6-luna" {
		t.Fatalf("exact match failed: %q", got.ID)
	}
	// Case-insensitive.
	if got := Resolve(catalog(), nil, "GPT-6-LUNA", ""); got.ID != "gpt-6-luna" {
		t.Fatalf("should be case-insensitive: %q", got.ID)
	}
}

func TestResolvePrefixAndWhitespace(t *testing.T) {
	for _, name := range []string{"deepai/gpt-6-luna", "openai/gpt-6-luna", "  gpt-6-luna  ", "deepai:gpt-6-luna"} {
		if got := Resolve(catalog(), nil, name, ""); got.ID != "gpt-6-luna" {
			t.Errorf("%q -> %q, want gpt-6-luna", name, got.ID)
		}
	}
}

func TestResolveCustomAlias(t *testing.T) {
	aliases := map[string]string{"my-model": "claude-opus-5-5", "MiXeD": "gpt-6-luna"}
	if got := Resolve(catalog(), aliases, "my-model", ""); got.ID != "claude-opus-5-5" {
		t.Fatalf("custom alias not applied: %q", got.ID)
	}
	if got := Resolve(catalog(), aliases, "mixed", ""); got.ID != "gpt-6-luna" {
		t.Fatalf("alias key should be case-insensitive: %q", got.ID)
	}
}

func TestResolveBuiltinAlias(t *testing.T) {
	// Common model names from Claude Code / Cline / OpenAI SDK should all land on the default free model.
	for _, name := range []string{"gpt-4o", "claude-3-5-sonnet", "deepseek-chat", "default", "deepai"} {
		got := Resolve(catalog(), nil, name, "")
		if got.ID != model.DefaultModel {
			t.Errorf("%q -> %q, want fallback %q", name, got.ID, model.DefaultModel)
		}
	}
}

func TestResolveLooseMatch(t *testing.T) {
	// The catalog has no "opus", but an ID contains it.
	if got := Resolve(catalog(), nil, "opus", ""); got.ID != "claude-opus-5-5" {
		t.Fatalf("substring match failed: %q", got.ID)
	}
	// Name match (spaces converted to hyphens).
	if got := Resolve(catalog(), nil, "gpt-6-luna", ""); got.ID != "gpt-6-luna" {
		t.Fatalf("match failed: %q", got.ID)
	}
	if got := Resolve(catalog(), nil, "glm-5.3-flash", ""); got.ID != "glm-5.3-flash" {
		t.Fatalf("match failed: %q", got.ID)
	}
}

func TestResolveFallbackToDefaultThenFirst(t *testing.T) {
	c := catalog()
	if got := Resolve(c, nil, "no-such-model-xyz", "gpt-6-luna"); got.ID != "gpt-6-luna" {
		t.Fatalf("should fall back to defaultID when unrecognized, got %q", got.ID)
	}
	if got := Resolve(c, nil, "no-such-model-xyz", "also-missing"); got.ID != "glm-5.3-flash" {
		t.Fatalf("should fall back to the first model when defaultID is also invalid, got %q", got.ID)
	}
	if got := Resolve(c, nil, "", ""); got.ID != "glm-5.3-flash" {
		t.Fatalf("an empty model name should fall back to the first model, got %q", got.ID)
	}
}

func TestResolveAlwaysReturnsSomething(t *testing.T) {
	// An empty catalog must still return a usable entry, otherwise downstream gets an empty ID.
	got := Resolve(nil, nil, "anything", "")
	if got.ID == "" {
		t.Fatal("with an empty catalog, return the fallback model instead of an empty ID")
	}
	if got.ID != model.DefaultModel {
		t.Fatalf("fallback model = %q, want %q", got.ID, model.DefaultModel)
	}
}

func TestListIncludesAliases(t *testing.T) {
	aliases := map[string]string{"fast": "glm-5.3-flash", "broken": "not-in-catalog", "": "glm-5.3-flash"}
	list := List(catalog(), aliases)

	if len(list) != len(catalog())+1 {
		t.Fatalf("aliases should append 1 entry (empty keys and missing targets skipped), got %d: %#v", len(list), list)
	}
	var found bool
	for _, m := range list {
		if m.ID == "fast" {
			found = true
			if m.Name == "" {
				t.Fatal("alias entries should have a readable name")
			}
		}
	}
	if !found {
		t.Fatalf("missing alias entry: %#v", list)
	}

	// The original catalog must not be modified.
	if catalog()[0].ID != "glm-5.3-flash" {
		t.Fatal("List must not modify its input")
	}
}

func TestFind(t *testing.T) {
	if m, ok := Find(catalog(), "deepai/gpt-6-luna"); !ok || m.ID != "gpt-6-luna" {
		t.Fatalf("Find failed: %#v %v", m, ok)
	}
	if _, ok := Find(catalog(), "nope"); ok {
		t.Fatal("a nonexistent model should return false")
	}
}

// Strict mode: no fallback, no substring matching, but aliases and clear intent like "model names" still work.
func TestResolveStrictNoImplicitFallback(t *testing.T) {
	for _, name := range []string{"gpt-6-sol", "gpt-5.6-sol", "mimo-v2.6-flash", "nope"} {
		if m, ok := ResolveStrict(catalog(), nil, name, "glm-5.3-flash"); ok {
			t.Errorf("%q must not resolve, got %q", name, m.ID)
		}
		// Loose mode keeps the original behavior (fallback) for out-of-the-box usability.
		if got := Resolve(catalog(), nil, name, "glm-5.3-flash"); got.ID != "glm-5.3-flash" {
			t.Errorf("%q loose mode should fall back to the default model, got %q", name, got.ID)
		}
	}

	// Substring matching does not count as "justified": gpt-6 must not silently become the first gpt-6-* in the catalog.
	if _, ok := ResolveStrict(catalog(), nil, "gpt-6", "glm-5.3-flash"); ok {
		t.Error("strict mode must not do substring matching")
	}
	if _, ok := ResolveStrict(catalog(), nil, "opus", ""); ok {
		t.Error("strict mode must not match the opus substring to claude-opus-5-5")
	}

	// A model name (with spaces) is clear intent.
	if m, ok := ResolveStrict(catalog(), nil, "  Claude Opus 5.5 ", ""); !ok || m.ID != "claude-opus-5-5" {
		t.Errorf("name match failed: %#v %v", m, ok)
	}
	// Aliases still work.
	if m, ok := ResolveStrict(catalog(), map[string]string{"mine": "gpt-6-luna"}, "mine", ""); !ok || m.ID != "gpt-6-luna" {
		t.Errorf("custom alias failed: %#v %v", m, ok)
	}
	if m, ok := ResolveStrict(catalog(), nil, "gpt-4o", "glm-5.3-flash"); !ok || m.ID != "glm-5.3-flash" {
		t.Errorf("builtin alias failed: %#v %v", m, ok)
	}
}

func TestSuggest(t *testing.T) {
	picks := Suggest(catalog(), "gpt-6-sol", 5)
	found := false
	for _, id := range picks {
		if id == "gpt-6-luna" {
			found = true
		}
		if id == "glm-5.3-flash" {
			t.Errorf("unrelated models must not be suggested: %v", picks)
		}
	}
	if !found {
		t.Fatalf("gpt-6-sol should suggest models near gpt-6-luna, got %v", picks)
	}
	if got := Suggest(catalog(), "gpt-6-sol", 0); got != nil {
		t.Fatalf("max<=0 should return nil, got %v", got)
	}
}
