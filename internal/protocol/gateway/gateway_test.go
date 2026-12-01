package gateway

import (
	"encoding/json"
	"testing"

	"autodeepai/internal/platform/jsonx"
)

// This file fills in "edge branches of the conversion layer": normally covered indirectly by internal/server end-to-end cases,
// so when a helper is tested in only one shape, breaking the other branch raises
// no test alarm (`go tool cover` shows these functions at 0%~30% coverage).
//
// Convention: all table-driven + explicit "invalid input returns zero" assertions, since upstream field types
// are unstable; this layer contract is "missing means zero, never panic".

func TestConvertResponsesToolChoice(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want any
	}{
		{"string passes through", "auto", "auto"},
		{"empty string passes through", "", ""},
		{"function + name converts to chat shape", map[string]any{"type": "function", "name": "get_weather"},
			map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}},
		{"empty name returns nil", map[string]any{"type": "function", "name": ""}, nil},
		{"non-string name returns nil", map[string]any{"type": "function", "name": 42}, nil},
		{"type not function returns nil", map[string]any{"type": "tool", "name": "x"}, nil},
		{"empty object returns nil", map[string]any{}, nil},
		{"nil returns nil", nil, nil},
		{"number returns nil", 3, nil},
		{"array returns nil", []any{"auto"}, nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ConvertResponsesToolChoice(c.in)
			if !equalJSON(got, c.want) {
				t.Fatalf("ConvertResponsesToolChoice(%#v) = %#v, want %#v", c.in, got, c.want)
			}
		})
	}
}

func TestResponsesToolOutput(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"string as-is", "plain", "plain"},
		{"empty string", "", ""},
		{"nil returns empty", nil, ""},
		{"object serialized", map[string]any{"a": 1}, `{"a":1}`},
		{"array serialized", []any{"x", 2}, `["x",2]`},
		{"number serialized", 7, "7"},
		{"unserializable returns empty", make(chan int), ""},
		{"function unserializable returns empty", func() {}, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ResponsesToolOutput(c.in); got != c.want {
				t.Fatalf("ResponsesToolOutput(%#v) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestAnthropicImageURL(t *testing.T) {
	cases := []struct {
		name  string
		block map[string]any
		want  string
	}{
		{"no source", map[string]any{"type": "image"}, ""},
		{"source not an object", map[string]any{"source": "x"}, ""},
		{"base64 explicit media", map[string]any{"source": map[string]any{
			"type": "base64", "media_type": "image/jpeg", "data": "AAA"}},
			"data:image/jpeg;base64,AAA"},
		{"base64 missing media defaults png", map[string]any{"source": map[string]any{
			"type": "base64", "data": "AAA"}},
			"data:image/png;base64,AAA"},
		{"base64 missing data returns empty", map[string]any{"source": map[string]any{
			"type": "base64", "media_type": "image/png"}}, ""},
		{"url as-is", map[string]any{"source": map[string]any{
			"type": "url", "url": "https://x/y.png"}}, "https://x/y.png"},
		{"url missing value returns empty", map[string]any{"source": map[string]any{"type": "url"}}, ""},
		{"unknown type returns empty", map[string]any{"source": map[string]any{
			"type": "file", "data": "AAA"}}, ""},
		{"type not a string", map[string]any{"source": map[string]any{"type": 1}}, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnthropicImageURL(c.block); got != c.want {
				t.Fatalf("AnthropicImageURL = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAnthropicDocumentDataURL(t *testing.T) {
	cases := []struct {
		name  string
		block map[string]any
		want  string
	}{
		{"no source", map[string]any{}, ""},
		{"base64 image to data URL", map[string]any{"source": map[string]any{
			"type": "base64", "media_type": "image/webp", "data": "AAA"}},
			"data:image/webp;base64,AAA"},
		{"non-image media returns empty (PDF not forwarded)", map[string]any{"source": map[string]any{
			"type": "base64", "media_type": "application/pdf", "data": "AAA"}}, ""},
		{"missing media returns empty", map[string]any{"source": map[string]any{
			"type": "base64", "data": "AAA"}}, ""},
		{"url type returns empty (documents only accept base64)", map[string]any{"source": map[string]any{
			"type": "url", "url": "https://x/y.png"}}, ""},
		{"empty data returns empty", map[string]any{"source": map[string]any{
			"type": "base64", "media_type": "image/png"}}, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnthropicDocumentDataURL(c.block); got != c.want {
				t.Fatalf("AnthropicDocumentDataURL = %q, want %q", got, c.want)
			}
		})
	}
}

func TestNumericCoercion(t *testing.T) {
	if got := jsonx.IntOf(float64(3.9)); got != 3 {
		t.Fatalf("jsonx.IntOf(float64 3.9) = %d, want 3 (truncated)", got)
	}
	if got := jsonx.IntOf(7); got != 7 {
		t.Fatalf("jsonx.IntOf(int 7) = %d", got)
	}
	if got := jsonx.IntOf(json.Number("12")); got != 12 {
		t.Fatalf("jsonx.IntOf(json.Number 12) = %d", got)
	}
	if got := jsonx.IntOf("12"); got != 0 {
		t.Fatalf("jsonx.IntOf(string) should be 0, got %d", got)
	}
	if got := jsonx.IntOf(nil); got != 0 {
		t.Fatalf("jsonx.IntOf(nil) should be 0, got %d", got)
	}

	if got := jsonx.FloatOf(2); got != 2.0 {
		t.Fatalf("jsonx.FloatOf(int 2) = %v", got)
	}
	if got := jsonx.FloatOf(1.25); got != 1.25 {
		t.Fatalf("jsonx.FloatOf(1.25) = %v", got)
	}
	if got := jsonx.FloatOf(json.Number("0.5")); got != 0.5 {
		t.Fatalf("jsonx.FloatOf(json.Number 0.5) = %v", got)
	}
	if got := jsonx.FloatOf("0.5"); got != 0 {
		t.Fatalf("jsonx.FloatOf(string) should be 0, got %v", got)
	}

	// LenOfString counts runes: non-ASCII and emoji must not be counted by bytes,
	// otherwise input_tokens in usage diverges from upstream.
	if got := jsonx.LenOfString("ab"); got != 2 {
		t.Fatalf("jsonx.LenOfString(ab) = %d, want 2", got)
	}
	if got := jsonx.LenOfString("a😀b"); got != 3 {
		t.Fatalf("jsonx.LenOfString(a😀b) = %d, want 3", got)
	}
	if got := jsonx.LenOfString(42); got != 0 {
		t.Fatalf("jsonx.LenOfString(non-string) should be 0, got %d", got)
	}

	if !jsonx.BoolOf(true) || jsonx.BoolOf("true") {
		t.Fatal("BoolOf only accepts bool")
	}
	if got := jsonx.StrOf(1); got != "" {
		t.Fatalf("jsonx.StrOf(non-string) should be empty, got %q", got)
	}
}

// equalJSON compares via JSON round-trip to avoid map key-order noise.
func equalJSON(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(ja) == string(jb)
}
