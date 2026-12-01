// Package accountview is the "query view" for the console account list: filter /
// sort / paginate plus display field projections (label / plan / quota value).
//
// Why it was split out of internal/store: these are **presentation-layer** rules —
//   - the sort key "account" uses a display name of "email first, then name";
//   - the plan label must match the frontend (pro / free);
//   - quota must compare numerically, not as strings.
//
// They are unrelated to "how to persist, how to lock", yet were mixed into the same
// 622-line file as persistence code, so changing one sort key meant touching the
// storage layer. Now store only emits snapshots and this package only projects.
package accountview

import (
	"sort"
	"strconv"
	"strings"

	"autodeepai/internal/core/model"
)

// Query describes one account list query.
type Query struct {
	Offset int
	Limit  int
	Group  string
	Status string
	Query  string
	// Sort is one of account / group / source / plan / theos / status / failures / last_used;
	// an empty string keeps the pool's original order.
	Sort string
	// Desc sorts descending when true.
	Desc bool
}

// Result is the result of one paginated account query.
type Result struct {
	Items []*model.Account
	Total int // total after filtering (before pagination)
}

// Accounts filters, sorts and paginates a snapshot of accounts (pure function, no locking).
//
// The console renders only a few dozen rows per screen, while a full account
// snapshot is often hundreds of KB; pagination cuts transfer from O(all accounts)
// to O(one page).
//
// Sorting must happen here, not in the frontend: the list is server-paginated, and
// sorting only the current page gives wrong results (item 1 of page 2 may be smaller
// than the last item of page 1). Equal values fall back to ID so items don't jump
// between pages while paging.
//
// offset<0 is treated as 0; limit<=0 uses the default 50; limit>200 is capped at 200.
func Accounts(all []*model.Account, q Query) Result {
	offset := q.Offset
	limit := q.Limit
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	group := strings.TrimSpace(q.Group)
	status := strings.ToLower(strings.TrimSpace(q.Status))
	query := strings.ToLower(strings.TrimSpace(q.Query))

	matched := make([]*model.Account, 0, len(all))
	for _, a := range all {
		if group != "" && !strings.EqualFold(a.GroupName(), group) {
			continue
		}
		if status != "" && !strings.EqualFold(a.Status, status) {
			continue
		}
		if query != "" && !matches(a, query) {
			continue
		}
		matched = append(matched, a)
	}

	sortBy(matched, q.Sort, q.Desc)

	total := len(matched)
	if offset >= total {
		return Result{Items: nil, Total: total}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	items := make([]*model.Account, 0, end-offset)
	for _, a := range matched[offset:end] {
		items = append(items, a.Clone())
	}
	return Result{Items: items, Total: total}
}

// sortBy sorts by the given field; unknown fields keep the original order.
func sortBy(xs []*model.Account, key string, desc bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" || len(xs) < 2 {
		return
	}
	cmp, ok := comparator(key)
	if !ok {
		return
	}
	sort.SliceStable(xs, func(i, j int) bool {
		c := cmp(xs[i], xs[j])
		if c == 0 {
			return xs[i].ID < xs[j].ID // stable fallback
		}
		if desc {
			return c > 0
		}
		return c < 0
	})
}

// comparator returns an ascending comparison for a field; unknown fields return ok=false.
func comparator(key string) (func(a, b *model.Account) int, bool) {
	cmpStr := func(a, b string) int { return strings.Compare(a, b) }
	cmpInt := func(a, b int64) int {
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		default:
			return 0
		}
	}
	switch key {
	case "account", "name", "email":
		return func(a, b *model.Account) int { return cmpStr(accountLabel(a), accountLabel(b)) }, true
	case "group":
		return func(a, b *model.Account) int { return cmpStr(a.GroupName(), b.GroupName()) }, true
	case "source":
		return func(a, b *model.Account) int { return cmpStr(a.Source, b.Source) }, true
	case "plan":
		return func(a, b *model.Account) int { return cmpStr(accountPlanLabel(a), accountPlanLabel(b)) }, true
	case "theos":
		return func(a, b *model.Account) int { return cmpInt(quotaValue(a), quotaValue(b)) }, true
	case "status":
		return func(a, b *model.Account) int { return cmpStr(a.Status, b.Status) }, true
	case "failures":
		return func(a, b *model.Account) int {
			return cmpInt(int64(a.Failures), int64(b.Failures))
		}, true
	case "last_used":
		return func(a, b *model.Account) int { return cmpInt(a.LastUsed, b.LastUsed) }, true
	}
	return nil, false
}

// accountLabel is the account display name (email first, then name, then ID).
func accountLabel(a *model.Account) string {
	if a == nil {
		return ""
	}
	switch {
	case a.Email != "":
		return a.Email
	case a.Name != "":
		return a.Name
	default:
		return a.ID
	}
}

// accountPlanLabel is the plan display name (matching the frontend).
func accountPlanLabel(a *model.Account) string {
	if a == nil {
		return ""
	}
	if a.IsPro {
		return "pro"
	}
	if a.Plan != "" {
		return a.Plan
	}
	return "free"
}

// quotaValue parses the Theos balance into a number; unknown/unparsable is -1
// (sorted first, ascending).
func quotaValue(a *model.Account) int64 {
	if a == nil || a.Theos == nil {
		return -1
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(a.Theos.Balance), 64)
	if err != nil {
		return -1
	}
	return int64(v * 1000) // keep 3 decimals to avoid float comparison jitter
}

// matches does a substring match over ID / name / email / username / group / proxy.
func matches(a *model.Account, kw string) bool {
	for _, field := range []string{a.ID, a.Name, a.Email, a.Username, a.GroupName(), a.Proxy, a.Fingerprint} {
		if strings.Contains(strings.ToLower(field), kw) {
			return true
		}
	}
	return false
}
