package store

import (
	"path/filepath"
	"strconv"
	"testing"

	"autodeepai/internal/core/model"
)

// benchStore builds a Store holding n accounts (no persistence).
func benchStore(b *testing.B, n int) *Store {
	b.Helper()
	st, err := Open(filepath.Join(b.TempDir(), "state.json"))
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	for i := 0; i < n; i++ {
		st.UpsertAccount(&model.Account{
			ID:      "acc-" + strconv.Itoa(i),
			Name:    "acc-" + strconv.Itoa(i),
			APIKey:  "key-" + strconv.Itoa(i),
			Email:   "user" + strconv.Itoa(i) + "@example.com",
			Enabled: true,
			Status:  "ok",
			Theos:   &model.Allowance{Balance: "10", Enabled: true},
		})
	}
	return st
}

// BenchmarkPickAccount600 covers the pick path of "one read lock + copy only the chosen account".
func BenchmarkPickAccount600(b *testing.B) {
	st := benchStore(b, 600)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a, ok := st.PickAccount("", nil)
		if !ok || a == nil {
			b.Fatal("expected an account to be picked")
		}
	}
}

// BenchmarkAnySchedulable600 covers the all-busy check (no copying).
func BenchmarkAnySchedulable600(b *testing.B) {
	st := benchStore(b, 600)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !st.AnySchedulable(nil) {
			b.Fatal("expected schedulable accounts")
		}
	}
}
