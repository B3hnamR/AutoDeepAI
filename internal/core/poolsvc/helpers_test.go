package poolsvc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// This file is test scaffolding only: temp state file, fake upstream, account factory.
//
// Why poolsvc needs a real *store.Store: Config.Store is concrete (no interface
// abstraction is deliberate, see poolsvc.go), so white-box tests must use a real state
// file, incidentally covering the "write memory then Save()" path.

// newTestStore opens a state file in a temp dir.
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("open state file: %v", err)
	}
	return st
}

// seedAccounts writes n healthy accounts and returns their IDs (acc-0 ... acc-n-1).
func seedAccounts(t *testing.T, st *store.Store, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		a := &deepai.Account{
			ID:      fmt.Sprintf("acc-%d", i),
			Name:    fmt.Sprintf("acc-%d", i),
			APIKey:  fmt.Sprintf("key-%d", i),
			Enabled: true,
			Status:  "ok",
			Theos:   &deepai.Allowance{Enabled: true, Balance: "10", Granted: "20"},
		}
		if !st.UpsertAccount(a) {
			t.Fatalf("failed to write account %s (judged existing)", a.ID)
		}
		ids = append(ids, a.ID)
	}
	return ids
}

// newService builds a Service bound to a temp store.
//
// A nil clientFor uses an "always failing" client, avoiding accidental real upstream calls
// (real network requests go out when DEEPAI_API_ORIGIN is not an httptest).
func newService(t *testing.T, st *store.Store, clientFor func(*deepai.Account) *deepai.Client) *Service {
	t.Helper()
	if clientFor == nil {
		clientFor = func(*deepai.Account) *deepai.Client { return nil }
	}
	p := New(Config{Store: st, ClientFor: clientFor, Save: st.Save})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.Close(ctx)
	})
	return p
}

// upstreamStub starts a fake upstream and points DEEPAI_API_ORIGIN at it.
//
// Must be called before creating a *deepai.Client: the client reads Origin at construction.
func upstreamStub(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h))
	t.Cleanup(srv.Close)
	t.Setenv("DEEPAI_API_ORIGIN", srv.URL)
	return srv
}

// newStubClient builds an upstream client pointed at upstreamStub.
func newStubClient(t *testing.T) *deepai.Client {
	t.Helper()
	return deepai.NewClient()
}

// theosOK returns a valid /theos response (balance 10, schedulable).
func theosOK(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"enabled":true,"balance":"10","granted":"20"}`))
}

// theosFail returns a 500 (retryable transient, goes through RecordProbeFailure).
func theosFail(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
}

// theosSocial returns a policy block (social_login_required).
func theosSocial(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":{"message":"use social login","code":"social_login_required"}}`))
}

// concurrencyMeter records peak concurrency and total requests on the fake upstream.
type concurrencyMeter struct {
	cur  atomic.Int64
	peak atomic.Int64
	hits atomic.Int64
}

// track wraps a handler: +1 on entry, record peak, -1 on exit.
func (m *concurrencyMeter) track(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n := m.cur.Add(1)
		for {
			peak := m.peak.Load()
			if n <= peak || m.peak.CompareAndSwap(peak, n) {
				break
			}
		}
		m.hits.Add(1)
		defer m.cur.Add(-1)
		next(w, r)
	}
}

// gate blocks the handler until release closes, to observe the concurrency cap.
type gate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newGate(buffer int) *gate {
	return &gate{entered: make(chan struct{}, buffer), release: make(chan struct{})}
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

// wait blocks the handler until open or timeout (fail rather than hang).
func (g *gate) wait(t *testing.T) {
	t.Helper()
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-time.After(5 * time.Second):
		t.Error("fake upstream timed out waiting for release")
	}
}

// decodeBody decodes JSON (for assertions).
func decodeBody(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("parse JSON: %v", err)
	}
}
