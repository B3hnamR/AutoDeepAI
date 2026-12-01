package model

import "testing"

func TestModelPredicates(t *testing.T) {
	cases := []struct {
		name          string
		m             Model
		wantResponses bool
		wantFree      bool
		wantImage     bool
	}{
		{
			name:      "no TheosPerRequest and not premier -> free",
			m:         Model{ID: "a", Input: []string{"text"}},
			wantFree:  true,
			wantImage: false,
		},
		{
			name:      "premier but 0 Theos still free",
			m:         Model{ID: "b", Premier: true, TheosPerRequest: "0"},
			wantFree:  true,
			wantImage: false,
		},
		{
			name:      "TheosPerRequest=0.00 also free",
			m:         Model{ID: "c", TheosPerRequest: "0.00"},
			wantFree:  true,
			wantImage: false,
		},
		{
			name:          "responses model + image input",
			m:             Model{ID: "d", API: "openai-responses", Input: []string{"text", "image"}},
			wantResponses: true,
			wantFree:      true, // Premier is false
			wantImage:     true,
		},
		{
			name:      "paid model with image",
			m:         Model{ID: "e", Premier: true, TheosPerRequest: "0.5", Input: []string{"image"}},
			wantFree:  false,
			wantImage: true,
		},
	}
	for _, c := range cases {
		if got := c.m.IsResponses(); got != c.wantResponses {
			t.Errorf("%s: IsResponses()=%v, want %v", c.name, got, c.wantResponses)
		}
		if got := c.m.Free(); got != c.wantFree {
			t.Errorf("%s: Free()=%v, want %v", c.name, got, c.wantFree)
		}
		if got := c.m.SupportsImage(); got != c.wantImage {
			t.Errorf("%s: SupportsImage()=%v, want %v", c.name, got, c.wantImage)
		}
	}
}

func TestAllowanceCloneIsDeepCopy(t *testing.T) {
	if got := (*Allowance)(nil).Clone(); got != nil {
		t.Fatalf("nil Allowance Clone() should be nil, got %+v", got)
	}

	src := &Allowance{Enabled: true, Balance: "12", CheckIn: &CheckIn{Nonce: "n1", Seconds: 600}}
	cp := src.Clone()
	if cp == src {
		t.Fatal("Clone should not return the same pointer")
	}
	cp.Balance = "0"
	cp.CheckIn.Nonce = "mutated"
	if src.Balance != "12" || src.CheckIn.Nonce != "n1" {
		t.Fatalf("mutating the copy polluted the source: %+v / %+v", src, src.CheckIn)
	}
}

func TestAccountCloneIsDeepCopy(t *testing.T) {
	if got := (*Account)(nil).Clone(); got != nil {
		t.Fatalf("nil Account Clone() should be nil, got %+v", got)
	}

	src := &Account{ID: "id1", APIKey: "sk-1", Theos: &Allowance{Balance: "9", CheckIn: &CheckIn{Nonce: "n1", Seconds: 600}}}
	cp := src.Clone()
	if cp == src {
		t.Fatal("Clone should not return the same pointer")
	}
	cp.APIKey = "sk-2"
	cp.Theos.Balance = "0"
	cp.Theos.CheckIn.Nonce = "mutated"
	if src.APIKey != "sk-1" || src.Theos.Balance != "9" || src.Theos.CheckIn.Nonce != "n1" {
		t.Fatalf("mutating the copy polluted the source account: %+v / %+v", src, src.Theos)
	}
}

// TestAccountMergeFrom locks in both MergeFrom policies:
// runtime follows the old account; identity fields fall back only when the new account is empty.
func TestAccountMergeFrom(t *testing.T) {
	var nilAcct *Account
	nilAcct.MergeFrom(&Account{}) // should not panic
	(&Account{}).MergeFrom(nil)   // should not panic

	existing := &Account{
		ID:            "keep-id",
		Name:          "old-name",
		Failures:      3,
		Status:        "error",
		LastErr:       "boom",
		LastUsed:      42,
		Note:          "old-note",
		ProbeAfter:    1000,
		ProbeFailures: 2,
		Theos:         &Allowance{Balance: "5"},
		Group:         "g2",
		Proxy:         "http://proxy:8080",
		MachineID:     "machine-old",
		UserAgent:     "UA-old",
		Platform:      "win",
		Email:         "old@example.com",
		Password:      "old-pw",
		Fingerprint:   "fp-old",
		RegisteredAt:  777,
	}
	// New registration result: only some fields non-empty.
	acct := &Account{
		Name:           "new-name",
		Username:       "new-user",
		APIKey:         "sk-new",
		Email:          "new@example.com",
		Group:          "", // empty -> fall back to old group
		MachineID:      "",
		Proxy:          "",
		UserAgent:      "",
		SecCHUA:        "chromium",
		AcceptLanguage: "en-US",
	}

	acct.MergeFrom(existing)

	if acct.ID != "keep-id" || acct.Failures != 3 || acct.Status != "error" ||
		acct.LastErr != "boom" || acct.LastUsed != 42 ||
		acct.ProbeAfter != 1000 || acct.ProbeFailures != 2 || acct.Theos != existing.Theos {
		t.Fatalf("runtime not overridden by the old account: %+v", acct)
	}
	if acct.Group != "g2" || acct.MachineID != "machine-old" || acct.Proxy != "http://proxy:8080" ||
		acct.UserAgent != "UA-old" || acct.Fingerprint != "fp-old" ||
		acct.Password != "old-pw" || acct.RegisteredAt != 777 {
		t.Fatalf("empty identity fields not filled from the old account: %+v", acct)
	}
	if acct.Name != "new-name" || acct.Email != "new@example.com" {
		t.Fatalf("non-empty identity overwritten: name=%q email=%q", acct.Name, acct.Email)
	}
	if acct.SecCHUA != "chromium" || acct.AcceptLanguage != "en-US" {
		t.Fatalf("new account own fields lost: %+v", acct)
	}
	if acct.APIKey != "sk-new" || acct.Username != "new-user" {
		t.Fatalf("MergeFrom should not rewrite key and username: %+v", acct)
	}
}

func TestAccountGroupName(t *testing.T) {
	cases := []struct {
		name string
		acct *Account
		want string
	}{
		{"nil account", nil, "default"},
		{"empty group", &Account{}, "default"},
		{"whitespace", &Account{Group: "  \t "}, "default"},
		{"named", &Account{Group: "g2"}, "g2"},
		{"trim", &Account{Group: "  g3  "}, "g3"},
	}
	for _, c := range cases {
		if got := c.acct.GroupName(); got != c.want {
			t.Errorf("%s: GroupName()=%q, want %q", c.name, got, c.want)
		}
	}
}

func TestAccountKeyAndSessionID(t *testing.T) {
	a := &Account{APIKey: "sk-abcdef"}
	if got, want := a.KeyID(), KeyFingerprint("sk-abcdef"); got != want {
		t.Fatalf("KeyID()=%q, want %q", got, want)
	}
	if got, want := a.SessionID(), ShortHash("sk-abcdef"); got != want {
		t.Fatalf("SessionID()=%q, want %q", got, want)
	}
	if len(a.KeyID()) != 16 || len(a.SessionID()) != 8 {
		t.Fatalf("bad id length: key=%q session=%q", a.KeyID(), a.SessionID())
	}

	// Surrounding whitespace should not affect the fingerprint (common when copying from files/clipboard).
	if (&Account{APIKey: "  sk-abcdef  "}).KeyID() != a.KeyID() {
		t.Fatal("KeyID should TrimSpace first")
	}
	if (&Account{APIKey: "sk-other"}).KeyID() == a.KeyID() {
		t.Fatal("different Keys should not produce the same fingerprint")
	}
}

func TestDefaultModelEntry(t *testing.T) {
	m := DefaultModelEntry()
	if m.ID != DefaultModel {
		t.Fatalf("ID=%q, want %q", m.ID, DefaultModel)
	}
	if m.Name == "" || m.ContextWindow <= 0 || m.MaxTokens <= 0 {
		t.Fatalf("fallback entry missing display fields: %+v", m)
	}
	// 2026-11-20 online catalog: glm-5.3-flash contextWindow is 320,000 (since lane 7
	// the whole catalog converged to 320k). A too-large fallback (old 1,048,576) makes clients build 1M requests.
	if m.ContextWindow != 320000 {
		t.Fatalf("fallback context = %d, online catalog (2026-11-20) is 320000", m.ContextWindow)
	}
	if m.MaxTokens != 131072 {
		t.Fatalf("fallback maxTokens = %d, online catalog is 131072", m.MaxTokens)
	}
	if m.TheosPerRequest != "0" {
		t.Fatalf("fallback theosPerRequest = %q, glm-5.3-flash is free", m.TheosPerRequest)
	}
	if !m.Reasoning {
		t.Fatal("fallback model should be marked reasoning")
	}
	if !m.SupportsImage() {
		t.Fatal("fallback model should support image input")
	}
	if m.IsResponses() {
		t.Fatal("fallback model uses chat/completions, not responses")
	}
}
