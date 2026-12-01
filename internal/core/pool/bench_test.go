package pool

import (
	"strconv"
	"testing"

	"autodeepai/internal/core/model"
)

// benchAccounts builds n healthy accounts (with a balance field, close to a real snapshot).
func benchAccounts(n int) []*model.Account {
	out := make([]*model.Account, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &model.Account{
			ID:       "acc-" + strconv.Itoa(i),
			Name:     "acc-" + strconv.Itoa(i),
			APIKey:   "key-" + strconv.Itoa(i),
			Enabled:  true,
			Status:   "ok",
			Failures: i % 3,
			Theos:    &model.Allowance{Balance: "10", Granted: "20", Enabled: true},
		})
	}
	return out
}

// BenchmarkPick500 is the selection hot-path baseline.
//
// Goal: single picks in a 500-account pool stay at nanosecond level with zero allocations.
// If someone reintroduces "deep-copy the whole pool", ns/op and allocs/op deform immediately.
func BenchmarkPick500(b *testing.B) {
	s := New()
	accounts := benchAccounts(500)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s.Pick(accounts, "") == nil {
			b.Fatal("should select an account")
		}
	}
}

// BenchmarkPickFiltered500 covers the "with slot filter" path (actual server usage).
func BenchmarkPickFiltered500(b *testing.B) {
	s := New()
	accounts := benchAccounts(500)
	skip := func(a *model.Account) bool { return a.ID == "acc-7" }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s.PickFiltered(accounts, "", skip) == nil {
			b.Fatal("should select an account")
		}
	}
}

// BenchmarkHasEligible500 covers the all-busy check path.
func BenchmarkHasEligible500(b *testing.B) {
	s := New()
	accounts := benchAccounts(500)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !s.HasEligible(accounts, "") {
			b.Fatal("should have a schedulable account")
		}
	}
}
