package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/platform/machine"
	"autodeepai/internal/upstream/deepai"
)

// postAdmin calls an admin endpoint from a loopback source.
func postAdmin(t *testing.T, s *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAssignMachineBackfills(t *testing.T) {
	s := newEmptyServer(t)
	missing := &deepai.Account{ID: "a1", Name: "missing", APIKey: "sk-1", Enabled: true}
	hasOne := &deepai.Account{ID: "a2", Name: "has", APIKey: "sk-2", Enabled: true,
		MachineID: "existing-machine-uuid"}
	s.Store.UpsertAccount(missing)
	s.Store.UpsertAccount(hasOne)

	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-machine"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["assigned"].(float64) != 1 {
		t.Fatalf("only 1 should be backfilled (existing ones are not overwritten), got %v", out["assigned"])
	}

	got := s.Store.Account("a1")
	if got.MachineID == "" {
		t.Fatal("the account missing a machine fingerprint was not backfilled")
	}
	// An existing fingerprint must not be overwritten: that would invalidate the quota
	// attribution the upstream has recorded for this account.
	if after := s.Store.Account("a2"); after.MachineID != "existing-machine-uuid" {
		t.Fatalf("existing machine fingerprint was overwritten: %q", after.MachineID)
	}

	// Running it again must not assign anything more.
	rec = postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-machine"}`)
	out = decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["assigned"].(float64) != 0 {
		t.Fatalf("a repeated call should not assign again, got %v", out["assigned"])
	}
}

func TestAssignMachineSingleAccount(t *testing.T) {
	s := newEmptyServer(t)
	a := &deepai.Account{ID: "a1", Name: "n", APIKey: "sk-1", Enabled: true}
	b := &deepai.Account{ID: "b1", Name: "m", APIKey: "sk-2", Enabled: true}
	s.Store.UpsertAccount(a)
	s.Store.UpsertAccount(b)

	rec := postAdmin(t, s, "/admin/api/accounts", `{"action":"assign-machine","id":"a1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if s.Store.Account("a1").MachineID == "" {
		t.Fatal("the specified account was not backfilled")
	}
	if s.Store.Account("b1").MachineID != "" {
		t.Fatal("unspecified accounts must not be modified")
	}
}

// Enrollment must assign each account its own machine fingerprint.
func TestEnrollAssignsMachine(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"0","granted":"0"}`)
	})
	s, _ := newTestServer(t, u)

	rec := postAdmin(t, s, "/admin/api/accounts",
		`{"action":"enroll","api_key":"sk-new-account","email":"x@y.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	id, _ := out["id"].(string)

	acct := s.Store.Account(id)
	if acct == nil {
		t.Fatal("the account was not enrolled into the pool")
	}
	if acct.MachineID == "" {
		t.Fatal("a machine fingerprint should be assigned automatically on enrollment")
	}

	// It must also actually send this fingerprint when asking the upstream for quota.
	var seen string
	u2 := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get(deepai.HeaderMachine)
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"0"}`)
	})
	s2 := New(s.Store)
	s2.Up.Origin = u2.srv.URL
	if rec := postAdmin(t, s2, "/admin/api/accounts",
		`{"action":"enroll","api_key":"sk-other","email":"z@y.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("second enrollment failed: %s", rec.Body.String())
	}
	if seen == "" {
		t.Fatal("the enrollment probe did not send the machine fingerprint")
	}
	if seen == machine.Fingerprint("") {
		t.Fatal("the machine fingerprint is empty")
	}
}

// The account list only exposes a machine fingerprint summary (the full UUID never leaves the box).
func TestAccountsExposeMachineSummary(t *testing.T) {
	s := newEmptyServer(t)
	s.Store.UpsertAccount(&deepai.Account{
		ID: "a1", Name: "with", APIKey: "sk-1", Enabled: true,
		MachineID: "12345678-1234-4234-8234-123456789012",
	})
	s.Store.UpsertAccount(&deepai.Account{ID: "a2", Name: "without", APIKey: "sk-2", Enabled: true})

	rec := call(t, s, "127.0.0.1:1", nil, "/admin/api/accounts")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	accts, _ := out["items"].([]any)
	if len(accts) != 2 {
		t.Fatalf("account count = %d", len(accts))
	}

	var with, without map[string]any
	for _, av := range accts {
		m := av.(map[string]any)
		if m["name"] == "with" {
			with = m
		} else {
			without = m
		}
	}
	if with["has_machine"] != true {
		t.Fatalf("has_machine should be true: %#v", with)
	}
	// Only the summary is sent down; the full UUID never leaves the box.
	if got, _ := with["machine"].(string); got == "" || !strings.HasSuffix(got, "…") {
		t.Fatalf("the machine fingerprint should be masked into a summary, got %q", got)
	}
	if without["has_machine"] != false {
		t.Fatalf("has_machine should be false for an account without a fingerprint: %#v", without)
	}
}

func TestCheckinProbesAllAccounts(t *testing.T) {
	var hits atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.25"}`)
	})
	s, _ := newTestServer(t, u)
	for i := 0; i < 5; i++ {
		s.Store.UpsertAccount(&deepai.Account{
			ID: "acc-" + string(rune('a'+i)), APIKey: "sk-" + string(rune('a'+i)), Enabled: true,
		})
	}

	rec := postAdmin(t, s, "/admin/api/checkin", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	results, _ := out["results"].([]any)
	if len(results) != 6 { // 1 from newTestServer + 5 added
		t.Fatalf("probe result count = %d, want 6", len(results))
	}
	if got := hits.Load(); got != 6 {
		t.Fatalf("the upstream was probed %d times, want 6", got)
	}
	for _, rv := range results {
		m := rv.(map[string]any)
		if m["ok"] != true {
			t.Fatalf("the probe should succeed: %#v", m)
		}
	}
}

// When a new account enrolls, the upstream often has not issued the daily quota yet
// (balance=0); it arrives minutes later. The enrollment path must schedule one delayed reprobe,
// otherwise this 0 is cached forever and the account is skipped long-term.
func TestEnrollSchedulesQuotaReprobe(t *testing.T) {
	var mu sync.Mutex
	probes := 0
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := probes
		probes++
		mu.Unlock()
		if n == 0 {
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"0.00000","granted":"0.00000"}`)
			return
		}
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"200.00000","granted":"200.00000"}`)
	})
	s, _ := newTestServer(t, u)
	// In tests, squeeze the 3-minute backoff down to 10ms.
	s.Pool.SetQuotaReprobeDelays([]time.Duration{10 * time.Millisecond, 10 * time.Millisecond})

	rec := postAdmin(t, s, "/admin/api/accounts",
		`{"action":"enroll","api_key":"sk-late-quota","email":"late@y.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enrollment failed: %s", rec.Body.String())
	}
	id, _ := decodeJSON[map[string]any](t, rec.Body.Bytes())["id"].(string)
	if id == "" {
		t.Fatal("enrollment did not return an id")
	}

	// At enrollment time it should be 0 (so the upstream reports).
	if a := s.Store.Account(id); a == nil || a.Theos == nil || a.Theos.Balance != "0.00000" {
		t.Fatalf("the 0 quota returned by the upstream should be recorded at enrollment: %#v", a)
	}

	// Wait for the reprobe to fill in the quota.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a := s.Store.Account(id); a != nil && a.Theos != nil && a.Theos.Balance == "200.00000" {
			// The reprobe goroutine writes the quota to memory first and then Save()s to disk:
			// returning on memory alone would race t.TempDir()'s cleanup over the same files
			// (sporadically on CI: "TempDir RemoveAll cleanup: directory not empty").
			s.Pool.Wait()
			return // ok
		}
		time.Sleep(20 * time.Millisecond)
	}
	a := s.Store.Account(id)
	t.Fatalf("the delayed reprobe did not update the quota: %#v", a.Theos)
}

// Accounts that already have quota must not be scheduled for a reprobe.
func TestEnrollWithQuotaSkipsReprobe(t *testing.T) {
	var mu sync.Mutex
	probes := 0
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		probes++
		mu.Unlock()
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"200.00000","granted":"200.00000"}`)
	})
	s, _ := newTestServer(t, u)
	s.Pool.SetQuotaReprobeDelays([]time.Duration{10 * time.Millisecond})

	if rec := postAdmin(t, s, "/admin/api/accounts",
		`{"action":"enroll","api_key":"sk-has-quota","email":"q@y.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("enrollment failed: %s", rec.Body.String())
	}
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	got := probes
	mu.Unlock()
	if got != 1 {
		t.Fatalf("with quota already present it should not probe again, got %d probes", got)
	}
}
