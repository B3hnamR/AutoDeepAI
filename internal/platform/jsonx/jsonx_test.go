package jsonx

import (
	"encoding/json"
	"testing"
)

// This group locks in "semantic edges of loose value-taking".
//
// They were previously in two internal/gateway cases (TestNumericCoercion /
// TestAnthropicTextLen) and moved here with the code: the package guards its own contract.

func TestStrOf(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{"x", "x"},
		{"", ""},
		{nil, ""},
		{1, ""},
		{true, ""},
	}
	for _, c := range cases {
		if got := StrOf(c.in); got != c.want {
			t.Fatalf("StrOf(%#v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBoolOf(t *testing.T) {
	if !BoolOf(true) {
		t.Fatal("BoolOf(true) should be true")
	}
	for _, in := range []any{nil, false, 0, "true", 1} {
		if BoolOf(in) {
			t.Fatalf("BoolOf(%#v) should be false", in)
		}
	}
}

// TestIntOfRejectsString locks in "numeric strings are not parsed".
//
// This is deliberate conservatism: treating "12" as 12 turns "wrong field type" from an error into silent success.
func TestIntOfRejectsString(t *testing.T) {
	if got := IntOf("12"); got != 0 {
		t.Fatalf(`IntOf("12") = %d, want 0 (strings not parsed)`, got)
	}
	if got := IntOf(float64(12)); got != 12 {
		t.Fatalf("IntOf(12.0) = %d, want 12", got)
	}
	if got := IntOf(12); got != 12 {
		t.Fatalf("IntOf(12) = %d, want 12", got)
	}
	if got := IntOf(json.Number("12")); got != 12 {
		t.Fatalf("IntOf(json.Number) = %d, want 12", got)
	}
	for _, in := range []any{nil, true, []any{1}, map[string]any{}} {
		if got := IntOf(in); got != 0 {
			t.Fatalf("IntOf(%#v) = %d, want 0", in, got)
		}
	}
	// float64 truncates (upstream max_output_tokens may be 12.0).
	if got := IntOf(12.9); got != 12 {
		t.Fatalf("IntOf(12.9) = %d, want truncated to 12", got)
	}
}

func TestFloatOf(t *testing.T) {
	if got := FloatOf(float64(1.5)); got != 1.5 {
		t.Fatalf("FloatOf(1.5) = %v", got)
	}
	if got := FloatOf(2); got != 2 {
		t.Fatalf("FloatOf(2) = %v", got)
	}
	if got := FloatOf(json.Number("3.25")); got != 3.25 {
		t.Fatalf("FloatOf(json.Number) = %v", got)
	}
	if got := FloatOf("3.25"); got != 0 {
		t.Fatalf("FloatOf(string) = %v, want 0 (strings not parsed)", got)
	}
	if got := FloatOf(nil); got != 0 {
		t.Fatalf("FloatOf(nil) = %v", got)
	}
}

// TestLenOfStringCountsRunes locks in "counted by rune".
//
// Counting bytes triples non-ASCII cost and distorts output length and fee estimates.
func TestLenOfStringCountsRunes(t *testing.T) {
	if got := LenOfString("hello"); got != 5 {
		t.Fatalf(`LenOfString("hello") = %d, want 5 (counted by rune)`, got)
	}
	if got := LenOfString(""); got != 0 {
		t.Fatalf("LenOfString(\"\") = %d", got)
	}
	if got := LenOfString(nil); got != 0 {
		t.Fatalf("LenOfString(nil) = %d", got)
	}
}

func TestFirstString(t *testing.T) {
	if got := FirstString(nil, "", "b", "c"); got != "b" {
		t.Fatalf(`FirstString(nil,"","b","c") = %q, want b`, got)
	}
	if got := FirstString(nil, 1, ""); got != "" {
		t.Fatalf("all-empty/non-string should return empty, got %q", got)
	}
	if got := FirstString(); got != "" {
		t.Fatalf("no args should return empty, got %q", got)
	}
}
