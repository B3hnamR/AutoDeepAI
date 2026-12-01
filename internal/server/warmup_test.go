package server

import (
	"context"
	"io"
	"net/http"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

// modelsForWarmup is the minimal valid /models response: FetchModels requires a non-empty catalog.
const modelsForWarmup = `{"models":[{"id":"m1","name":"M1","reasoning":false,` +
	`"input":["text"],"contextWindow":1000,"maxTokens":100,"theosPerRequest":"0"}],"default":"m1"}`

// newWarmupUpstream starts a fake upstream that only answers /models.
func newWarmupUpstream(t *testing.T) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != deepai.ModelBasePath+deepai.PathModels {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, modelsForWarmup)
	})
}

func countPath(u *upstream, path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, r := range u.requests {
		if r.Path == path {
			n++
		}
	}
	return n
}

// TestWarmUpstreamPrimesDistinctEgresses pins "each distinct egress is warmed only once":
// 14 accounts in the pool often share only a handful of egresses; warming per account would hammer the proxies and slow startup.
func TestWarmUpstreamPrimesDistinctEgresses(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	// Add two more "direct" accounts plus one disabled account: the egress set remains {""}.
	for _, id := range []string{"acc-2", "acc-3"} {
		s.Store.UpsertAccount(&deepai.Account{ID: id, Name: id, APIKey: "k-" + id, Enabled: true, Status: "ok"})
	}
	s.Store.UpsertAccount(&deepai.Account{ID: "acc-off", Name: "off", APIKey: "k-off", Enabled: false})

	if got := s.Pool.WarmUp(context.Background()); got != 1 {
		t.Fatalf("warmed egress count = %d, want 1 (direct connection only)", got)
	}
	if got := countPath(u, deepai.ModelBasePath+deepai.PathModels); got != 1 {
		t.Fatalf("/models request count = %d, want 1", got)
	}
}

// TestWarmUpstreamEmptyPool: an empty pool must send no requests and must not error.
func TestWarmUpstreamEmptyPool(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)
	// Accounts() returns copies; disabling requires the store's mutation entry points.
	s.Store.UpdateAccounts(func(a *deepai.Account) bool {
		a.Enabled = false
		return true
	})

	if got := s.Pool.WarmUp(context.Background()); got != 0 {
		t.Fatalf("empty pool warmup count = %d, want 0", got)
	}
	if got := countPath(u, deepai.ModelBasePath+deepai.PathModels); got != 0 {
		t.Fatalf("an empty pool must send no requests, got %d", got)
	}
}

// TestWarmUpstreamFailureIsSilent: when the upstream is down, warmup just returns 0 without panicking or blocking.
func TestWarmUpstreamFailureIsSilent(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	s, _ := newTestServer(t, u)

	if got := s.Pool.WarmUp(context.Background()); got != 0 {
		t.Fatalf("warmup count with upstream 500 = %d, want 0", got)
	}
}

// A 401 still counts as a successful warmup: since 2026-11-14 the upstream requires an Api-Key for /models, and warmup only cares whether DNS/TCP/TLS and the proxy CONNECT work - a 401 already proves the path is up.
func TestWarmUpstreamCountsUnauthorizedAsReachable(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"auth_required","type":"auth_required"}}`)
	})
	s, _ := newTestServer(t, u)

	if got := s.Pool.WarmUp(context.Background()); got != 1 {
		t.Fatalf("a 401 should count as a successful warmup (path is up), got %d", got)
	}
}

// Warmup must carry account credentials: /models without an Api-Key only 401s; with it, the catalog request really traverses the full path (this also verifies "pick a representative account per egress" actually got a real account).
func TestWarmUpstreamSendsAccountKey(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	if got := s.Pool.WarmUp(context.Background()); got != 1 {
		t.Fatalf("warmup count = %d, want 1", got)
	}
	if key := u.last(t).Header.Get(deepai.HeaderKeyName); key != "upstream-key" {
		t.Fatalf("warmup request Api-Key = %q, want upstream-key", key)
	}
}
