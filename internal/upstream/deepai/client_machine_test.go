package deepai

import (
	"context"
	"io"
	"net/http"
	"testing"

	"autodeepai/internal/platform/machine"
)

// The account-level machine fingerprint must override the process-level default — this is what lets free quota be granted per account.
func TestClientPerAccountMachine(t *testing.T) {
	var got []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get(HeaderMachine))
		_, _ = io.WriteString(w, `{}`)
	})
	c.Machine = machine.Fingerprint("global-machine")

	acctA := &Account{APIKey: "k1", MachineID: "aaaaaaaa-1111-4111-8111-111111111111"}
	acctB := &Account{APIKey: "k2", MachineID: "bbbbbbbb-2222-4222-8222-222222222222"}
	noMachine := &Account{APIKey: "k3"}

	for _, acct := range []*Account{acctA, acctB, noMachine} {
		if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{}`), ""); err != nil {
			t.Fatalf("OpenModel: %v", err)
		}
	}

	if len(got) != 3 {
		t.Fatalf("request count = %d", len(got))
	}
	if want := machine.Fingerprint(acctA.MachineID); got[0] != want {
		t.Fatalf("account A fingerprint = %q, want %q", got[0], want)
	}
	if want := machine.Fingerprint(acctB.MachineID); got[1] != want {
		t.Fatalf("account B fingerprint = %q, want %q", got[1], want)
	}
	if got[0] == got[1] {
		t.Fatal("the two accounts must not share one machine fingerprint (would make quota mutually exclusive)")
	}
	// Without an account-level fingerprint, fall back to the process level.
	if got[2] != c.Machine {
		t.Fatalf("no account fingerprint should fall back to process level %q, got %q", c.Machine, got[2])
	}
}

func TestTheosUsesAccountMachine(t *testing.T) {
	// /theos decides quota ownership, so it must use the account own fingerprint.
	var seen string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get(HeaderMachine)
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1"}`)
	})
	c.Machine = machine.Fingerprint("global")

	acct := &Account{APIKey: "k", MachineID: "cccccccc-3333-4333-8333-333333333333"}
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if want := machine.Fingerprint(acct.MachineID); seen != want {
		t.Fatalf("/theos machine fingerprint = %q, want %q", seen, want)
	}
}

// The inference side must reuse the browser fingerprint from registration, otherwise "register with Chrome + infer with empty UA" is itself an anomaly signal.
func TestClientPerAccountFingerprintHeaders(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{}`)
	})

	acct := &Account{
		APIKey:         "k",
		UserAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/156.0.0.0",
		AcceptLanguage: "en-US,en;q=0.9",
		SecCHUA:        `"Not:A-Brand";v="8", "Chromium";v="156"`,
		Platform:       `"Windows"`,
	}
	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}

	if v := got.Get("User-Agent"); v != acct.UserAgent {
		t.Fatalf("User-Agent = %q, want %q", v, acct.UserAgent)
	}
	if v := got.Get("Accept-Language"); v != acct.AcceptLanguage {
		t.Fatalf("Accept-Language = %q", v)
	}
	if v := got.Get("sec-ch-ua"); v != acct.SecCHUA {
		t.Fatalf("sec-ch-ua = %q", v)
	}
	if v := got.Get("sec-ch-ua-platform"); v != acct.Platform {
		t.Fatalf("sec-ch-ua-platform = %q", v)
	}
	if v := got.Get("sec-ch-ua-mobile"); v != "?0" {
		t.Fatalf("sec-ch-ua-mobile = %q", v)
	}
}

func TestClientFallsBackToClientFingerprint(t *testing.T) {
	// Without an account-level fingerprint (desktop import / manual add), fall back to the client default.
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{}`)
	})
	c.UserAgent = "fallback-ua/2"
	if _, err := c.OpenModel(context.Background(), &Account{APIKey: "k"}, PathChat, []byte(`{}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if v := got.Get("User-Agent"); v != "fallback-ua/2" {
		t.Fatalf("User-Agent = %q, want the fallback", v)
	}
	// Without an account fingerprint, send no fingerprint header, avoiding empty values.
	if v := got.Get("Accept-Language"); v != "" {
		t.Fatalf("no account fingerprint should mean no Accept-Language, got %q", v)
	}
}
