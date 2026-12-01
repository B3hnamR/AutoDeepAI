package configenv

import (
	"os"
	"testing"
)

// Moved from internal/deepai (was TestEnvIntAndEnvOr), plus Bool / PositiveInt coverage.
func TestIntAndOr(t *testing.T) {
	t.Setenv("DEEPAI_TEST_INT", " 42 ")
	if got := Int("DEEPAI_TEST_INT", 7); got != 42 {
		t.Fatalf("EnvInt valid value = %d, want 42", got)
	}

	t.Setenv("DEEPAI_TEST_INT", "abc")
	if got := Int("DEEPAI_TEST_INT", 7); got != 7 {
		t.Fatalf("EnvInt invalid should fall back to default, got %d", got)
	}

	t.Setenv("DEEPAI_TEST_INT", "   ")
	if got := Int("DEEPAI_TEST_INT", 7); got != 7 {
		t.Fatalf("EnvInt whitespace should fall back to default, got %d", got)
	}

	os.Unsetenv("DEEPAI_TEST_INT")
	if got := Int("DEEPAI_TEST_INT", 7); got != 7 {
		t.Fatalf("EnvInt unset should fall back to default, got %d", got)
	}

	t.Setenv("DEEPAI_TEST_STR", "  value  ")
	if got := Or("DEEPAI_TEST_STR", "def"); got != "value" {
		t.Fatalf("EnvOr should trim whitespace, got %q", got)
	}
	t.Setenv("DEEPAI_TEST_STR", "   ")
	if got := Or("DEEPAI_TEST_STR", "def"); got != "def" {
		t.Fatalf("EnvOr whitespace should fall back to default, got %q", got)
	}
}

func TestBoolAndPositiveInt(t *testing.T) {
	t.Setenv("CFG_BOOL", "YES")
	if !Bool("CFG_BOOL", false) {
		t.Fatal("YES should parse as true")
	}
	t.Setenv("CFG_BOOL", "off")
	if Bool("CFG_BOOL", true) {
		t.Fatal("off should parse as false")
	}
	t.Setenv("CFG_BOOL", "maybe")
	if !Bool("CFG_BOOL", true) {
		t.Fatal("unrecognized should return the default")
	}

	t.Setenv("CFG_N", "0")
	if got := PositiveInt("CFG_N", 7); got != 7 {
		t.Fatalf("0 should fall back to default, got %d", got)
	}
	t.Setenv("CFG_N", "-3")
	if got := PositiveInt("CFG_N", 7); got != 7 {
		t.Fatalf("negative should fall back to default, got %d", got)
	}
	t.Setenv("CFG_N", "12")
	if got := PositiveInt("CFG_N", 7); got != 12 {
		t.Fatalf("positive integer returned as-is, got %d", got)
	}
}
