// Package machine handles "local machine fingerprint": read firmware/system ID -> sha256.
//
// Why its own package: it execs platform commands (Windows powershell/reg, macOS
// ioreg, Linux /etc/machine-id) and caches with sync.Once, while internal/deepai
// covers "how to send an HTTP request". Mixed together, any package that only wanted
// Account/Model types was dragged into OS detection and exec deps.
//
// Upstream issues free Theos once per machine per day, so the fingerprint must be stable; empty is returned when unreadable
// (callers then omit the header rather than sending an empty value).
package machine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// uuidPattern matches standard UUID strings.
var uuidPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// smbiosPlaceholders are common firmware placeholder UUIDs, unusable as a stable machine ID.
var smbiosPlaceholders = map[string]bool{
	"00000000-0000-0000-0000-000000000000": true,
	"ffffffff-ffff-ffff-ffff-ffffffffffff": true,
	"03000200-0400-0500-0006-000700080009": true,
}

var (
	idOnce  sync.Once
	idValue string
)

// ID returns this machine stable fingerprint (sha256 of the raw ID).
//
// Upstream uses it to grant free daily Theos: once per machine per day.
// Computed only once per process; empty when unreadable (upstream rejects free quota,
// but paid requests still work).
//
// DEEPAI_MACHINE_ID can override explicitly (raw UUID; sha256 still applied internally),
// easing container / no-SMBIOS deployments.
//
// Note: this is a **local** fingerprint, only for requests that need not distinguish accounts (model catalog etc.).
// Inference / quota requests should prefer the account MachineID (see Fingerprint),
// otherwise accounts share one fingerprint and upstream only grants daily quota to the first.
func ID() string {
	idOnce.Do(func() {
		raw := strings.TrimSpace(os.Getenv("DEEPAI_MACHINE_ID"))
		if raw == "" {
			raw = detectMachineRaw()
		}
		idValue = Fingerprint(raw)
	})
	return idValue
}

// Fingerprint turns the raw machine ID (UUID / machine-id) into upstream-required sha256 hex.
//
// Empty returns empty: callers then omit the header rather than send an empty value.
func Fingerprint(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// NewUUID generates a new random UUID (v4).
//
// Each registered account gets an independent fingerprint so each gets the machine-based daily quota;
// with one shared fingerprint only the first account gets quota (others balance=0).
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant RFC 4122
	return formatUUID(b)
}

// formatUUID formats 16 bytes as 8-4-4-4-12.
func formatUUID(b [16]byte) string {
	const hexDigits = "0123456789abcdef"
	buf := make([]byte, 36)
	j := 0
	for i, v := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			buf[j] = '-'
			j++
		}
		buf[j] = hexDigits[v>>4]
		buf[j+1] = hexDigits[v&0x0f]
		j += 2
	}
	return string(buf)
}

func detectMachineRaw() string {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "windows":
		if id := parseUUID(run(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command",
			"(Get-CimInstance Win32_ComputerSystemProduct).UUID")); id != "" {
			return id
		}
		return parseMachineGuid(run(ctx, "reg", "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid"))
	case "darwin":
		out := run(ctx, "ioreg", "-rd1", "-c", "IOPlatformExpertDevice")
		if m := regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([^"]+)"`).FindStringSubmatch(out); len(m) == 2 {
			if uuidPattern.MatchString(m[1]) {
				return strings.ToLower(m[1])
			}
		}
	case "linux":
		// Desktop 0.3.41 / 0.3.42 / 0.3.43 / 0.3.44 / 0.3.45 / 0.3.47 / 0.3.48 / 0.3.50 / 0.3.52 / 0.3.53 / 0.3.54 uses only systemd machine-id (unchanged since 0.3.37; firmware UUID unreadable without root):
		// /etc/machine-id -> /var/lib/dbus/machine-id, requiring 32 lowercase hex and not all zero.
		// Earlier versions read /sys/class/dmi/id/product_uuid first, but firmware placeholders return an
		// unstable fingerprint (long unused by the desktop); aligned here with 0.3.52 (machineId.ts region sha256 unchanged since 0.3.48).
		for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			if b, err := os.ReadFile(path); err == nil {
				if id := parseLinuxMachineID(string(b)); id != "" {
					return id
				}
			}
		}
	}
	return ""
}

// parseUUID extracts and validates the first non-placeholder UUID.
func parseUUID(s string) string {
	m := uuidPattern.FindString(s)
	if m == "" {
		return ""
	}
	low := strings.ToLower(m)
	if smbiosPlaceholders[low] {
		return ""
	}
	return low
}

// parseLinuxMachineID validates systemd machine-id: 32 lowercase hex, not all zero.
//
// Same as desktop parseLinuxMachineId (unchanged 0.3.41–0.3.54): all-zero is the uninitialized marker,
// unusable as a stable fingerprint.
func parseLinuxMachineID(raw string) string {
	id := strings.ToLower(strings.TrimSpace(raw))
	if len(id) != 32 {
		return ""
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	if strings.Trim(id, "0") == "" {
		return ""
	}
	return id
}

// parseMachineGuid extracts MachineGuid from reg query output.
func parseMachineGuid(out string) string {
	m := regexp.MustCompile(`MachineGuid\s+REG_SZ\s+(\S+)`).FindStringSubmatch(out)
	if len(m) != 2 {
		return ""
	}
	if uuidPattern.MatchString(m[1]) {
		return strings.ToLower(m[1])
	}
	return strings.TrimSpace(m[1])
}

// run executes an external command, giving up on timeout; empty output returns empty.
func run(ctx context.Context, name string, args ...string) string {
	cmd := exec.CommandContext(ctx, name, args...)
	configureMachineCommand(cmd)
	cmd.Stderr = nil
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}
