package accountview

import (
	"strconv"
	"testing"

	"autodeepai/internal/core/model"
)

// These are pure-function cases: feed an account snapshot list and assert filter / sort / pagination results.
// No Store needed (one of the benefits of splitting it out of internal/store).

func seed(n int) []*model.Account {
	out := make([]*model.Account, 0, n+1)
	for i := 0; i < n; i++ {
		out = append(out, &model.Account{
			ID:      "id" + strconv.Itoa(i),
			APIKey:  "sk-" + strconv.Itoa(i),
			Email:   "u" + strconv.Itoa(i) + "@x.com",
			Group:   "g1",
			Enabled: true,
			Status:  "ok",
		})
	}
	out = append(out, &model.Account{ID: "other", APIKey: "sk-other", Group: "g2", Enabled: true, Status: "ok"})
	return out
}

func TestAccountsPaginationAndFilter(t *testing.T) {
	all := seed(25)

	page := Accounts(all, Query{Limit: 10})
	if page.Total != 26 || len(page.Items) != 10 {
		t.Fatalf("first page: total=%d items=%d", page.Total, len(page.Items))
	}
	page = Accounts(all, Query{Offset: 20, Limit: 10})
	if len(page.Items) != 6 {
		t.Fatalf("last page should leave 6, got %d", len(page.Items))
	}
	page = Accounts(all, Query{Limit: 10, Group: "g2"})
	if page.Total != 1 {
		t.Fatalf("group filter: %d", page.Total)
	}
	page = Accounts(all, Query{Limit: 10, Query: "u3@"})
	if page.Total != 1 {
		t.Fatalf("keyword filter: %d", page.Total)
	}
	// An out-of-range offset must not panic; it returns an empty page but total stays accurate.
	page = Accounts(all, Query{Offset: 999, Limit: 10})
	if len(page.Items) != 0 || page.Total != 26 {
		t.Fatalf("out of range: items=%d total=%d", len(page.Items), page.Total)
	}
	// limit is capped at 200 and offset<0 is treated as 0.
	if page := Accounts(all, Query{Offset: -5, Limit: 999}); len(page.Items) != 26 {
		t.Fatalf("after the limit cap all 26 should be returned, got %d", len(page.Items))
	}
}

// TestAccountsSortUsesDisplayFields locks in the presentation rule that sort keys use display names.
func TestAccountsSortUsesDisplayFields(t *testing.T) {
	all := []*model.Account{
		{ID: "c", Name: "zeta", Email: "", Group: "g", Status: "ok"},
		{ID: "a", Name: "alpha", Email: "zzz@x.com", Group: "g", Status: "ok"},
		{ID: "b", Name: "beta", Email: "aaa@x.com", Group: "g", Status: "ok"},
	}
	page := Accounts(all, Query{Sort: "account", Limit: 10})
	// display name prefers email: aaa@x.com < zeta < zzz@x.com
	want := []string{"b", "c", "a"}
	for i, id := range want {
		if page.Items[i].ID != id {
			t.Fatalf("sort position %d = %s, want %s", i, page.Items[i].ID, id)
		}
	}
	// descending order and the trailing ID fallback must not make items jump between pages.
	page = Accounts(all, Query{Sort: "account", Desc: true, Limit: 10})
	if page.Items[0].ID != "a" {
		t.Fatalf("first descending item = %s, want a", page.Items[0].ID)
	}
	// unknown sort keys keep the original order.
	page = Accounts(all, Query{Sort: "nope", Limit: 10})
	if page.Items[0].ID != "c" {
		t.Fatalf("unknown sort key should preserve order, first item = %s", page.Items[0].ID)
	}
}

// TestAccountsSortByQuotaIsNumeric verifies quota compares numerically, not as strings.
func TestAccountsSortByQuotaIsNumeric(t *testing.T) {
	all := []*model.Account{
		{ID: "a", Status: "ok", Theos: &model.Allowance{Balance: "10"}},
		{ID: "b", Status: "ok", Theos: &model.Allowance{Balance: "9"}},
		{ID: "c", Status: "ok", Theos: &model.Allowance{Balance: "unknown"}},
	}
	page := Accounts(all, Query{Sort: "theos", Limit: 10})
	// "unknown" -> -1 sorts first; 9 < 10 (string comparison would give "10" < "9").
	want := []string{"c", "b", "a"}
	for i, id := range want {
		if page.Items[i].ID != id {
			t.Fatalf("position %d = %s, want %s (numeric sort)", i, page.Items[i].ID, id)
		}
	}
}

// BenchmarkAccountsPage600 is the baseline for console account pagination.
//
// 600 accounts, 50 per page: only 50 accounts should be cloned, not the whole pool.
func BenchmarkAccountsPage600(b *testing.B) {
	all := make([]*model.Account, 0, 600)
	for i := 0; i < 600; i++ {
		all = append(all, &model.Account{
			ID: "acc-" + strconv.Itoa(i), Name: "n" + strconv.Itoa(i),
			Status: "ok", LastUsed: int64(i),
			Theos: &model.Allowance{Balance: "10"},
		})
	}
	q := Query{Offset: 100, Limit: 50, Sort: "last_used", Desc: true}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page := Accounts(all, q)
		if len(page.Items) != 50 {
			b.Fatalf("should return 50, got %d", len(page.Items))
		}
	}
}

func TestAccountPageSorting(t *testing.T) {
	quota := []string{"5", "0", "9", ""}
	all := make([]*model.Account, 0, 4)
	for i := 0; i < 4; i++ {
		a := &model.Account{
			ID: "id" + strconv.Itoa(i), APIKey: "sk-" + strconv.Itoa(i),
			Email: "u" + strconv.Itoa(i) + "@x.com", Group: "g1", Enabled: true,
			Failures: i, Status: "ok",
		}
		if quota[i] != "" {
			a.Theos = &model.Allowance{Enabled: true, Balance: quota[i]}
		}
		all = append(all, a)
	}

	// theos ascending: unknown (-1) first, then 0, 5, 9.
	page := Accounts(all, Query{Sort: "theos"})
	got := []string{}
	for _, a := range page.Items {
		got = append(got, a.ID)
	}
	want := []string{"id3", "id1", "id0", "id2"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("theos ascending = %v, want %v", got, want)
		}
	}

	// failures descending.
	page = Accounts(all, Query{Sort: "failures", Desc: true})
	if page.Items[0].ID != "id3" {
		t.Fatalf("first descending failure item should be id3, got %s", page.Items[0].ID)
	}

	// stable pagination: concatenated pages must equal a single fetch.
	full := Accounts(all, Query{Sort: "account"})
	var paged []string
	for off := 0; off < full.Total; off += 2 {
		p := Accounts(all, Query{Offset: off, Limit: 2, Sort: "account"})
		for _, a := range p.Items {
			paged = append(paged, a.ID)
		}
	}
	for i, a := range full.Items {
		if paged[i] != a.ID {
			t.Fatalf("pagination mismatch: pages %v", paged)
		}
	}

	// an unknown sort field must not change the result or panic.
	if p := Accounts(all, Query{Sort: "nope"}); p.Total != 4 {
		t.Fatalf("unknown sort field: total=%d", p.Total)
	}
}
