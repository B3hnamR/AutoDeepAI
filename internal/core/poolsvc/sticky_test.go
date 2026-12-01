package poolsvc

import (
	"strconv"
	"testing"
	"time"

	"autodeepai/internal/core/store"
)

// --- Session stickiness ---
//
// Moved from internal/server/protocol_fixes_test.go: the binding table moved into
// poolsvc with PR-4; per §4.1 "unit tests follow code" it stays in
// poolsvc; the kernel keeps one "survives restart" end-to-end case (an HTTP contract).

// TestStickyBindAndDrop covers binding and targeted unbinding.
func TestStickyBindAndDrop(t *testing.T) {
	p := New(Config{})

	p.BindSticky("sess", "acc-9")
	if got := p.StickyAccount("sess"); got != "acc-9" {
		t.Fatalf("binding = %q, want acc-9", got)
	}
	// A non-matching account should not be deleted: a retry chain may have rebound.
	p.DropSticky("sess", "acc-other")
	if got := p.StickyAccount("sess"); got != "acc-9" {
		t.Fatalf("DropSticky wrongly deleted another binding: %q", got)
	}
	p.DropSticky("sess", "acc-9")
	if got := p.StickyAccount("sess"); got != "" {
		t.Fatalf("binding remains after DropSticky: %q", got)
	}
}

// TestStickyEmptyInputsIgnored verifies empty inputs create no junk bindings.
func TestStickyEmptyInputsIgnored(t *testing.T) {
	p := New(Config{})
	p.BindSticky("", "acc-0")
	p.BindSticky("sess", "")
	if n := p.Bindings(); n != 0 {
		t.Fatalf("empty args should create no binding, got %d", n)
	}
	if got := p.StickyAccount(""); got != "" {
		t.Fatalf("empty affinity should return empty, got %q", got)
	}
}

// TestStickyTableBounded keeps the table from growing without bound.
func TestStickyTableBounded(t *testing.T) {
	p := New(Config{})
	for i := 0; i < StickyMax*2; i++ {
		p.BindSticky("k-"+strconv.Itoa(i), "acc-0")
	}
	if n := p.Bindings(); n > StickyMax {
		t.Fatalf("binding table = %d over cap %d", n, StickyMax)
	}
}

// TestStickyGCKeepsRecentWhenFull verifies expired entries are reclaimed before clearing.
func TestStickyGCKeepsRecentWhenFull(t *testing.T) {
	p := New(Config{})
	old := time.Now().Add(-2 * StickyTTL).Unix()

	p.stickyMu.Lock()
	for i := 0; i < StickyMax; i++ {
		p.sticky["old-"+strconv.Itoa(i)] = store.StickyBinding{AccountID: "acc-0", At: old}
	}
	p.stickyMu.Unlock()

	p.BindSticky("fresh", "acc-1")
	if got := p.StickyAccount("fresh"); got != "acc-1" {
		t.Fatalf("new binding should be kept, got %q", got)
	}
	if n := p.Bindings(); n != 1 {
		t.Fatalf("expired should be reclaimed leaving 1, got %d", n)
	}
}

// TestStickyDirtyFlushLifecycle verifies batch writes: Flush skips when unchanged.
func TestStickyDirtyFlushLifecycle(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)

	// Unchanged: FlushSticky is a no-op (dirty=false).
	p.FlushSticky()
	if p.stickyDirty.Load() {
		t.Fatal("no change should not mark dirty")
	}

	p.BindSticky("sess", "acc-0")
	if !p.stickyDirty.Load() {
		t.Fatal("binding should mark dirty")
	}
	p.FlushSticky()
	if p.stickyDirty.Load() {
		t.Fatal("Flush should clear dirty")
	}

	// Persisted content can be reloaded.
	got, err := st.LoadSticky()
	if err != nil {
		t.Fatalf("LoadSticky: %v", err)
	}
	if got["sess"].AccountID != "acc-0" {
		t.Fatalf("persisted content = %+v, want acc-0", got)
	}
}

// TestStickyLoadSkipsExpiredAndEmpty verifies expired/incomplete bindings are dropped at startup.
func TestStickyLoadSkipsExpiredAndEmpty(t *testing.T) {
	st := newTestStore(t)
	if err := st.SaveSticky(map[string]store.StickyBinding{
		"old":   {AccountID: "acc-0", At: time.Now().Add(-2 * StickyTTL).Unix()},
		"new":   {AccountID: "acc-1", At: time.Now().Unix()},
		"empty": {AccountID: "", At: time.Now().Unix()},
		"":      {AccountID: "acc-2", At: time.Now().Unix()},
	}); err != nil {
		t.Fatalf("SaveSticky: %v", err)
	}

	p := newService(t, st, nil)
	p.LoadSticky()

	if got := p.StickyAccount("old"); got != "" {
		t.Fatalf("expired binding should not restore, got %q", got)
	}
	if got := p.StickyAccount("new"); got != "acc-1" {
		t.Fatalf("valid binding not restored, got %q", got)
	}
	if n := p.Bindings(); n != 1 {
		t.Fatalf("should restore 1 binding, got %d", n)
	}
}

// TestStickyLoadMissingFileIsNotFatal verifies a missing side file starts empty.
func TestStickyLoadMissingFileIsNotFatal(t *testing.T) {
	// First start: side file does not exist yet.
	// (Read failure only logs; the table starts empty.)
	st2 := newTestStore(t)
	p2 := newService(t, st2, nil)
	p2.LoadSticky()
	if n := p2.Bindings(); n != 0 {
		t.Fatalf("empty file should give 0 bindings, got %d", n)
	}

	// Binding still works in memory (persistence failure does not affect correctness).
	p2.BindSticky("sess", "acc-0")
	if got := p2.StickyAccount("sess"); got != "acc-0" {
		t.Fatalf("in-memory binding should work, got %q", got)
	}
}
