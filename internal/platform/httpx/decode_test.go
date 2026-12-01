package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// --- ETag negotiation ---

// TestETagMatches covers strong/weak validation, lists and wildcards.
func TestETagMatches(t *testing.T) {
	cases := []struct {
		header string
		etag   string
		want   bool
	}{
		{"", `"abc"`, false},
		{`"abc"`, `"abc"`, true},
		{`"xyz", "abc"`, `"abc"`, true},
		{`"xyz"`, `"abc"`, false},
		{"*", `"abc"`, true},
		// The weak prefix does not affect matching (weak comparison).
		{`W/"abc"`, `"abc"`, true},
		{`"abc"`, `W/"abc"`, true},
		{`  "abc"  `, `"abc"`, true},
	}
	for _, c := range cases {
		if got := ETagMatches(c.header, c.etag); got != c.want {
			t.Fatalf("ETagMatches(%q,%q) = %v, want %v", c.header, c.etag, got, c.want)
		}
	}
}

// --- Inbound body reads ---

// TestReadBodyWithLimitAllowsNormalBody verifies a normal-size body is read whole.
func TestReadBodyWithLimitAllowsNormalBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`))
	w := httptest.NewRecorder()
	raw, err := ReadBodyWithLimit(w, r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(raw) != `{"a":1}` {
		t.Fatalf("request body = %q", raw)
	}
}

// TestReadBodyWithLimitRejectsOversize verifies an oversize body errors instead of reading forever.
func TestReadBodyWithLimitRejectsOversize(t *testing.T) {
	big := strings.Repeat("x", MaxRequestBody+1)
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(big))
	w := httptest.NewRecorder()
	if _, err := ReadBodyWithLimit(w, r); err == nil {
		t.Fatal("oversize should error")
	}
}

// TestDecodeOptionalJSON verifies "empty body valid, malformed body errors".
//
// Silently treating malformed JSON as an empty request makes callers think params applied (historical bug: POST
// /admin/api/keys with a wrong field created an empty-name key and still returned 200).
func TestDecodeOptionalJSON(t *testing.T) {
	t.Run("empty body valid", func(t *testing.T) {
		var dst struct {
			Name string `json:"name"`
		}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
		w := httptest.NewRecorder()
		if !DecodeOptionalJSON(w, r, &dst) {
			t.Fatalf("an empty body should be accepted, got %d %q", w.Code, w.Body.String())
		}
	})
	t.Run("malformed body 400", func(t *testing.T) {
		var dst struct {
			Name string `json:"name"`
		}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{"))
		w := httptest.NewRecorder()
		if DecodeOptionalJSON(w, r, &dst) {
			t.Fatal("malformed JSON should be rejected")
		}
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})
	t.Run("normal body", func(t *testing.T) {
		var dst struct {
			Name string `json:"name"`
		}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"k"}`))
		w := httptest.NewRecorder()
		if !DecodeOptionalJSON(w, r, &dst) {
			t.Fatalf("a normal body should be accepted: %q", w.Body.String())
		}
		if dst.Name != "k" {
			t.Fatalf("name = %q", dst.Name)
		}
	})
}

// TestDecodeJSONRequestUsesInjectedErrorEnvelope verifies protocol differences are injected via the callback.
//
// The three inference entries have different error envelopes (OpenAI / Anthropic), so the failure branch must be injectable.
func TestDecodeJSONRequestUsesInjectedErrorEnvelope(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"model":"m"}`))
		w := httptest.NewRecorder()
		got, ok := DecodeJSONRequest[map[string]any](w, r, func(int, string) {})
		if !ok {
			t.Fatalf("should decode successfully: %q", w.Body.String())
		}
		if got["model"] != "m" {
			t.Fatalf("model = %v", got["model"])
		}
	})
	t.Run("failure uses the injected callback", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{"))
		w := httptest.NewRecorder()
		var (
			calledCode int
			calledMsg  string
		)
		if _, ok := DecodeJSONRequest[map[string]any](w, r, func(code int, msg string) {
			calledCode, calledMsg = code, msg
			w.WriteHeader(code)
		}); ok {
			t.Fatal("malformed JSON should fail decoding")
		}
		if calledCode != http.StatusBadRequest || calledMsg == "" {
			t.Fatalf("callback args = (%d,%q), want (400,non-empty)", calledCode, calledMsg)
		}
	})
}
