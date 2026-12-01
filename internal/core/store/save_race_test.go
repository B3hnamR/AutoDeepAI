package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"autodeepai/internal/core/model"
)

// Concurrent Saves must guarantee the persisted file is always a complete, valid state file.
//
// Real trigger path: after batch enrollment each account starts a re-probe goroutine (scheduleQuotaReprobe);
// they wake at the same moment and each call Save(); meanwhile a 30s periodic save runs in the background,
// and admin add/remove/update operations each Save too.
func TestConcurrentSaveKeepsFileValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Seed enough accounts that a single serialized body is large, making temp-file races easier to hit.
	for i := 0; i < 200; i++ {
		st.UpsertAccount(&model.Account{
			ID: fmt.Sprintf("seed-%03d", i), APIKey: fmt.Sprintf("sk-seed-%03d", i),
			Email: fmt.Sprintf("seed%03d@x.com", i), Enabled: true,
		})
	}
	if err := st.Save(); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	const goroutines, rounds = 8, 15
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*rounds)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				id := fmt.Sprintf("acc-%d-%d", g, i)
				st.UpsertAccount(&model.Account{
					ID: id, APIKey: "sk-" + id, Email: id + "@x.com", Enabled: true,
				})
				st.Record(LogEntry{Endpoint: "chat", Status: 200}, 1)
				if err := st.Save(); err != nil {
					errs <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent Save returned an error: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("state file is not valid JSON after concurrent Saves (%d bytes)", len(raw))
	}

	// It must also reload cleanly, without losing accounts.
	back, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := len(back.Accounts()); got < 200 {
		t.Fatalf("accounts lost: got %d", got)
	}
}

// Two Store instances on the same path (e.g. two gateways started by mistake) must not corrupt the file either.
func TestConcurrentSaveAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	a, err := Open(path)
	if err != nil {
		t.Fatalf("Open a: %v", err)
	}
	b, err := Open(path)
	if err != nil {
		t.Fatalf("Open b: %v", err)
	}
	for i := 0; i < 100; i++ {
		a.UpsertAccount(&model.Account{ID: fmt.Sprintf("a-%03d", i), APIKey: fmt.Sprintf("sk-a-%03d", i)})
		b.UpsertAccount(&model.Account{ID: fmt.Sprintf("b-%03d", i), APIKey: fmt.Sprintf("sk-b-%03d", i)})
	}

	var wg sync.WaitGroup
	for _, st := range []*Store{a, b} {
		wg.Add(1)
		go func(st *Store) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = st.Save()
			}
		}(st)
	}
	wg.Wait()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("cross-instance concurrent Save corrupted the state file (%d bytes)", len(raw))
	}
}
