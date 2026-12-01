package store

import (
	"time"

	"autodeepai/internal/core/model"
)

// Test fixtures: build account data that has already been accounted for.
//
//
// State transitions (whether one failure marks error, how long probe failures back off) moved to
// internal/poolsvc/accountstate.go and are covered by that package's tests. This file provides only minimal data-seeding so store's own query / selection / persistence tests can stage preconditions -
// without duplicating any business rules.

func markResult(st *Store, id string, ok bool, note string) {
	st.UpdateAccount(id, func(a *model.Account) {
		now := time.Now().Unix()
		a.LastUsed = now
		if ok {
			a.Failures = 0
			a.Status = "ok"
			a.LastErr = ""
			a.LastErrAt = 0
			a.QuotaUntil = 0
			return
		}
		a.Failures++
		a.Status = model.StatusError
		a.LastErr = note
		a.LastErrAt = now
	})
}

func markFailure(st *Store, id string, err error) {
	if err == nil {
		return
	}
	markResult(st, id, false, err.Error())
}

// setAllowance caches one allowance result (success-path seeding only).
func setAllowance(st *Store, id string, al *model.Allowance, err error) {
	if err != nil {
		return // failure-path accounting rules live in poolsvc; this file only seeds successes.
	}
	st.UpdateAccount(id, func(a *model.Account) {
		a.LastUsed = time.Now().Unix()
		a.Theos = al
		a.Status = "ok"
		a.LastErr = ""
		a.LastErrAt = 0
		a.Failures = 0
		a.ProbeFailures = 0
		a.ProbeAfter = 0
	})
}
