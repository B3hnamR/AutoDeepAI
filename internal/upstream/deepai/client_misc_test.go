package deepai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDoTransportError covers connection failure: the error must propagate as-is and be classified transient.
func TestDoTransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // port closed, subsequent requests get connection refused

	c := NewClient()
	c.Origin = url

	_, _, err := c.FetchModels(context.Background(), nil)
	if err == nil {
		t.Fatal("connection failure should return an error")
	}
	if !IsTransient(err) {
		t.Fatalf("connection refused should be classified transient, got %v", err)
	}

	if _, err := c.OpenModel(context.Background(), &Account{APIKey: "k"}, PathChat, []byte(`{}`), "aff"); err == nil {
		t.Fatal("OpenModel connection failure should return an error")
	}
	if _, err := c.Theos(context.Background(), &Account{APIKey: "k"}); err == nil {
		t.Fatal("Theos connection failure should return an error")
	}
	if _, err := c.postJSON(context.Background(), nil, PathWebSearch, []byte(`{}`), "web search"); err == nil {
		t.Fatal("postJSON connection failure should return an error")
	}
	if _, err := c.Transcribe(context.Background(), nil, "", "", []byte("x")); err == nil {
		t.Fatal("Transcribe connection failure should return an error")
	}
	if _, err := c.ExchangeCode(context.Background(), "code", ""); err == nil {
		t.Fatal("ExchangeCode connection failure should return an error")
	}
	if _, err := c.DetectLane(context.Background(), nil); err == nil {
		t.Fatal("DetectLane connection failure should return an error")
	}
	if c.Lane() != LaneVersion {
		t.Fatalf("a probe failure should not change the lane, got %q", c.Lane())
	}
}

// TestDetectLaneServerErrorFallback covers "all 5xx": a fallback error is expected,
// because 5xx means upstream flakiness, not a wrong lane (lastErr is empty here).
func TestDetectLaneServerErrorFallback(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	_, err := c.DetectLane(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "all candidate lanes rejected by upstream") {
		t.Fatalf("all 5xx should give the fallback error, got %v", err)
	}
}
