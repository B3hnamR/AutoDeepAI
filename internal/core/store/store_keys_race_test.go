package store

import (
	"sync"
	"testing"
)

// TestKeysSnapshotIsRaceFree pins the "Keys() must return copies" contract.
//
// ValidKey mutates LastUsed / Requests in place on every data-plane request (holding the write lock), while the console reads the same fields outside the lock after obtaining Keys() (server.safeKeyList). Returning live pointers into the pool makes the concurrency below trip -race directly (the historical implementation did); returning copies stays clean.
func TestKeysSnapshotIsRaceFree(t *testing.T) {
	st := newStore(t)
	key := st.AddKey("console", "")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			if !st.ValidKey(key.Key) {
				t.Error("ValidKey should always succeed")
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			// The fields read match safeKeyList exactly: any sharing trips the race detector.
			for _, k := range st.Keys() {
				_ = k.Enabled
				_ = k.Group
				_ = k.LastUsed
				_ = k.Requests
			}
		}
	}()
	wg.Wait()

	if got := st.Keys()[0]; got.Requests != 500 {
		t.Fatalf("Requests = %d, want 500", got.Requests)
	}
}

// TestAddKeyReturnsCopy ensures AddKey's return value is not a live pointer into the pool.
func TestAddKeyReturnsCopy(t *testing.T) {
	st := newStore(t)
	k := st.AddKey("x", "")

	// Mutating the return value must not affect the store.
	k.Enabled = false
	k.Name = "hacked"
	k.Requests = 999

	got := st.Keys()[0]
	if !got.Enabled {
		t.Fatal("AddKey returned a live pointer: mutating Enabled polluted the pool")
	}
	if got.Name != "x" || got.Requests != 0 {
		t.Fatalf("AddKey returned a live pointer: %+v", got)
	}
}
