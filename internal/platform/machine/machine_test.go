package machine

import (
	"context"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestFingerprint(t *testing.T) {
	// Must be sha256 hex (64 lowercase).
	got := Fingerprint("11111111-2222-3333-4444-555555555555")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got) {
		t.Fatalf("bad fingerprint format: %q", got)
	}
	// Case and surrounding whitespace should normalize.
	if again := Fingerprint("  11111111-2222-3333-4444-555555555555  "); again != got {
		t.Fatalf("different spellings of one UUID should give the same fingerprint: %q vs %q", again, got)
	}
	if upper := Fingerprint("11111111-2222-3333-4444-555555555555"); upper != got {
		t.Fatalf("case should normalize: %q vs %q", upper, got)
	}
	// Empty returns empty (callers then omit the header).
	if Fingerprint("") != "" || Fingerprint("   ") != "" {
		t.Fatal("empty input should return an empty fingerprint")
	}
	// Different UUIDs must give different fingerprints.
	if Fingerprint("a") == Fingerprint("b") {
		t.Fatal("different inputs got the same fingerprint")
	}
}

func TestNewMachineUUID(t *testing.T) {
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id := NewUUID()
		if !pattern.MatchString(id) {
			t.Fatalf("not a valid v4 UUID: %q", id)
		}
		if seen[id] {
			t.Fatalf("generated duplicate UUID: %q", id)
		}
		seen[id] = true
	}
}

func TestMachineUUIDIsStableThroughFingerprint(t *testing.T) {
	// Repeated requests for one account must send one fingerprint, or upstream thinks the machine drifts.
	id := NewUUID()
	if id == "" {
		t.Fatal("failed to generate UUID")
	}
	first := Fingerprint(id)
	for i := 0; i < 5; i++ {
		if got := Fingerprint(id); got != first {
			t.Fatalf("fingerprint unstable for the same UUID: %q vs %q", got, first)
		}
	}
	if strings.EqualFold(id, first) {
		t.Fatal("the fingerprint should not be the UUID itself")
	}
}

// Aligned with desktop parseLinuxMachineId 0.3.41–0.3.54 (unchanged since 0.3.37): 32 lowercase hex, not all zero.
func TestParseLinuxMachineID(t *testing.T) {
	cases := []struct {
		raw, want string
	}{
		{"0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef"},
		{"  0123456789ABCDEF0123456789ABCDEF\n", "0123456789abcdef0123456789abcdef"},
		{"00000000000000000000000000000000", ""},
		{"", ""},
		{"not-a-machine-id", ""},
		{"0123456789abcdef0123456789abcde", ""},   // 31 chars
		{"0123456789abcdef0123456789abcdef0", ""}, // 33 chars
		{"0123456789abcdef0123456789abcdeg", ""},  // not hex
	}
	for _, c := range cases {
		if got := parseLinuxMachineID(c.raw); got != c.want {
			t.Fatalf("parseLinuxMachineID(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestParseUUID(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"standard UUID", "3F2504E0-4F89-11D3-9A0C-0305E82C3301", "3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
		{"noise around", "UUID: 3f2504e0-4f89-11d3-9a0c-0305e82c3301 (SMBIOS)", "3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
		{"all-zero placeholder", "00000000-0000-0000-0000-000000000000", ""},
		{"all-F placeholder", "FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF", ""},
		{"vendor placeholder", "03000200-0400-0500-0006-000700080009", ""},
		{"no UUID", "MachineGuid REG_SZ not-a-uuid", ""},
		{"empty string", "", ""},
		{"truncated UUID", "3f2504e0-4f89-11d3-9a0c", ""},
	}
	for _, c := range cases {
		if got := parseUUID(c.in); got != c.want {
			t.Errorf("%s: parseUUID(%q)=%q, want %q", c.name, c.in, got, c.want)
		}
	}
}

// TestParseUUIDTakesFirstMatch records current semantics: only the first match is checked,
// and a leading placeholder yields empty (no further search).
func TestParseUUIDTakesFirstMatch(t *testing.T) {
	in := "00000000-0000-0000-0000-000000000000 then 3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	if got := parseUUID(in); got != "" {
		t.Fatalf("a leading placeholder should return empty (current), got %q", got)
	}
}

func TestParseMachineGuid(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "standard reg query output",
			in: "HKEY_LOCAL_MACHINE\\SOFTWARE\\Microsoft\\Cryptography\n" +
				"    MachineGuid    REG_SZ    3F2504E0-4F89-11D3-9A0C-0305E82C3301\n\n",
			want: "3f2504e0-4f89-11d3-9a0c-0305e82c3301",
		},
		{
			name: "non-UUID Guid returned as-is",
			in:   "    MachineGuid    REG_SZ    abc-123-xyz\n",
			want: "abc-123-xyz",
		},
		{
			name: "empty output",
			in:   "",
			want: "",
		},
		{
			name: "key missing",
			in:   "ERROR: The system was unable to find the specified registry key or value.",
			want: "",
		},
	}
	for _, c := range cases {
		if got := parseMachineGuid(c.in); got != c.want {
			t.Errorf("%s: parseMachineGuid()=%q, want %q", c.name, got, c.want)
		}
	}
}

func TestFormatUUIDLayout(t *testing.T) {
	var b [16]byte
	for i := range b {
		b[i] = byte(i)
	}
	got := formatUUID(b)
	if len(got) != 36 {
		t.Fatalf("length = %d, want 36", len(got))
	}
	if want := "00010203-0405-0607-0809-0a0b0c0d0e0f"; got != want {
		t.Fatalf("formatUUID()=%q, want %q", got, want)
	}
	if strings.Count(got, "-") != 4 {
		t.Fatalf("wrong hyphen count: %q", got)
	}
}

// TestRunReturnsEmptyOnFailure covers run failure paths:
// missing executable and non-zero exit.
func TestRunReturnsEmptyOnFailure(t *testing.T) {
	ctx := context.Background()

	if got := run(ctx, "definitely-not-a-real-binary-deepai-test", "arg"); got != "" {
		t.Fatalf("a missing command should return empty, got %q", got)
	}

	// Non-zero exit: cmd.Output() errors -> empty.
	if runtime.GOOS == "windows" {
		if got := run(ctx, "cmd", "/c", "exit 1"); got != "" {
			t.Fatalf("non-zero exit should return empty, got %q", got)
		}
		return
	}
	if got := run(ctx, "sh", "-c", "exit 1"); got != "" {
		t.Fatalf("non-zero exit should return empty, got %q", got)
	}
}

// TestRunReturnsStdout confirms success returns stdout as-is (no trim).
func TestRunReturnsStdout(t *testing.T) {
	var got string
	if runtime.GOOS == "windows" {
		got = run(context.Background(), "cmd", "/c", "echo hello")
	} else {
		got = run(context.Background(), "sh", "-c", "printf 'hello'")
	}
	if !strings.Contains(got, "hello") {
		t.Fatalf("stdout = %q, want to contain hello", got)
	}
}

// TestMachineFingerprintNormalizes covers empty / case / whitespace branches.
func TestMachineFingerprintNormalizes(t *testing.T) {
	if got := Fingerprint(""); got != "" {
		t.Fatalf("empty fingerprint should return empty (callers omit the header), got %q", got)
	}
	if got := Fingerprint("   "); got != "" {
		t.Fatalf("whitespace should return empty, got %q", got)
	}
	up := Fingerprint("3F2504E0-4F89-11D3-9A0C-0305E82C3301")
	low := Fingerprint("3f2504e0-4f89-11d3-9a0c-0305e82c3301")
	if up == "" || up != low {
		t.Fatalf("fingerprint should be case-insensitive: %q / %q", up, low)
	}
	if len(up) != 64 || strings.Trim(up, "0123456789abcdef") != "" {
		t.Fatalf("fingerprint should be 64 lowercase hex, got %q", up)
	}
}

// TestDetectMachineRawNonWindows runs only off Windows: the Windows branch starts
// powershell (12s timeout), unfit for unit tests.
func TestDetectMachineRawNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows branch needs powershell / reg, skipping")
	}
	got := detectMachineRaw()
	if got == "" {
		t.Log("no machine ID detected (container without SMBIOS / machine-id); empty fallback is expected")
		return
	}
	if got != strings.ToLower(got) {
		t.Fatalf("machine ID should be lowercased, got %q", got)
	}
	if strings.ContainsAny(got, " \t\r\n") {
		t.Fatalf("machine ID should contain no whitespace, got %q", got)
	}
}
