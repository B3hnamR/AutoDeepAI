package store

import (
	"strings"
	"time"

	"autodeepai/internal/core/model"
)

// --- Accounts ---

// Accounts returns a snapshot list of accounts (each item a deep copy).
func (s *Store) Accounts() []*model.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*model.Account, len(s.st.Accounts))
	for i, a := range s.st.Accounts {
		out[i] = a.Clone()
	}
	return out
}

// Account looks up an account by ID and returns a deep-copied snapshot.
//
// It does not return a live pool pointer: account state is concurrently mutated by scheduling, background
// probing, and admin endpoints; handing out a live pointer pushes locking onto every caller. Use
// UpdateAccount / UpdateAccounts (done under the write lock) for in-place field changes.
func (s *Store) Account(id string) *model.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.st.Accounts {
		if a.ID == id {
			return a.Clone()
		}
	}
	return nil
}

// PreferredAccount returns a copy of the account with the given ID, provided it is still schedulable in group.
//
// Used for session stickiness: route the request back to the account the same key used last time (the upstream
// prefix cache and session context live on that account). Returns nil when not schedulable; the caller falls back to normal picking.
// Same cost order as PickAccount: one read lock + one account copy, no whole-pool duplication.
func (s *Store) PreferredAccount(id, group string) *model.Account {
	if id == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.st.Accounts {
		if a == nil || a.ID != id {
			continue
		}
		if !s.sched.Eligible(a, group) {
			return nil
		}
		return a.Clone()
	}
	return nil
}

// AccountCounts returns the total and ready account counts without materializing snapshots.
//
// The console landing page needs to show "ready/total" without syncing the whole account list,
// whereas Accounts() deep-copies every account.
//
// "Ready" criteria live in model.AccountReady: an error counts as unhealthy only while still fresh,
// blocked never counts as ready (it does not self-heal). The old `status != "error"` check would pin a
// one-off probabilistic EOF as permanently unhealthy, and counted blocked as ready.
func (s *Store) AccountCounts() (total, ready int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	for _, a := range s.st.Accounts {
		if model.AccountReady(a, now) {
			ready++
		}
	}
	return len(s.st.Accounts), ready
}

// UpdateAccount modifies one account in place under the write lock; reports whether the account exists.
func (s *Store) UpdateAccount(id string, fn func(*model.Account)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID == id {
			fn(a)
			return true
		}
	}
	return false
}

// UpdateAccounts iterates all accounts in bulk under the write lock.
//
// fn returning true means the account was changed this pass; the return value is the number of changes.
func (s *Store) UpdateAccounts(fn func(*model.Account) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.st.Accounts {
		if fn(a) {
			n++
		}
	}
	return n
}

// UpsertAccount writes an account after dedup by API key fingerprint, email, or username; reports whether it was newly added.
//
// On re-login the API key may rotate and browser OAuth / desktop credentials only carry username (with empty email);
// matching by username after key/email prevents duplicate entries when the user signs in again with the same account.
func (s *Store) UpsertAccount(a *model.Account) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, ex := range s.st.Accounts {
		if ex.KeyID() != a.KeyID() && !sameEmail(ex.Email, a.Email) && !sameUsername(ex.Username, a.Username) {
			continue
		}
		a.ID = ex.ID
		// Runtime state prefers the old values, identity fields prefer the new ones (empty falls back) - see MergeFrom.
		a.MergeFrom(ex)
		s.st.Accounts[i] = a.Clone()
		return false
	}
	s.st.Accounts = append(s.st.Accounts, a.Clone())
	return true
}

func sameEmail(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

func sameUsername(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// RemoveAccount deletes an account.
func (s *Store) RemoveAccount(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.st.Accounts {
		if a.ID == id {
			s.st.Accounts = append(s.st.Accounts[:i], s.st.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// PickAccount picks an available account round-robin within the given group.
//
// Scheduling rules (group / quota / failure weighting / round-robin) stay in internal/pool; this only owns
// "one read lock + one scan".
//
// Once-per-request hot path: one read lock + one scan, deep-copying **only the selected account**.
// The old version had callers loop "Accounts() (whole-pool deep copy) + NextAccountGroup (write lock + another copy)",
// which with 653 accounts meant O(n²) copies and a write lock per turn.
//
// skip is an optional transient exclusion predicate (e.g. "concurrency slots full") and must be pure.
// The second return value flags "any schedulable account exists (ignoring skip)",
// letting callers distinguish "all busy" from "pool empty".
func (s *Store) PickAccount(group string, skip func(*model.Account) bool) (*model.Account, bool) {
	return s.PickAccountFor(group, skip, false)
}

// PickAccountFor is the strict variant of PickAccount: with requireQuota true it rejects accounts
// with a confirmed non-positive balance (paid models only; see pool.PickFilteredFor).
func (s *Store) PickAccountFor(group string, skip func(*model.Account) bool, requireQuota bool) (*model.Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	acct := s.sched.PickFilteredFor(s.st.Accounts, group, skip, requireQuota)
	if acct == nil {
		return nil, s.sched.HasEligibleFor(s.st.Accounts, group, requireQuota)
	}
	return acct.Clone(), true
}

// AnySchedulable reports whether any schedulable account (enabled, not blocked) satisfies ok,
// without materializing snapshots or deep copying.
func (s *Store) AnySchedulable(ok func(*model.Account) bool) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.st.Accounts {
		if a == nil || !a.Enabled || a.Status == model.StatusBlocked {
			continue
		}
		if ok == nil || ok(a) {
			return true
		}
	}
	return false
}

// NextAccountGroup is kept for legacy call sites: equivalent to the success branch of PickAccount(group, nil).
func (s *Store) NextAccountGroup(group string) *model.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	acct := s.sched.Pick(s.st.Accounts, group)
	if acct == nil {
		return nil
	}
	return acct.Clone()
}
