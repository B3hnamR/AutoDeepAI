package store

import (
	"testing"
	"time"

	"autodeepai/internal/core/model"
)

// This group covers "how failures are recorded" and "how error marks self-heal" (docs/changes.md §45).
//
// Old behavior: any failure wrote status=error, cleared only by a successful request / success / theos;
// so upstream probabilistic EOF / 429 left accounts showing unhealthy on the console for a long time,
// while the scheduler only skips blocked — display diverged from reality.

func TestAccountCountsUsesStalenessAndBlocked(t *testing.T) {
	st := newStore(t)
	stale := time.Now().Add(-model.ErrorStaleAfter - time.Minute).Unix()
	fresh := time.Now().Unix()
	st.UpsertAccount(&model.Account{ID: "ok", APIKey: "k-ok", Enabled: true, Status: "ok"})
	st.UpsertAccount(&model.Account{ID: "unknown", APIKey: "k-unknown", Enabled: true, Status: "unknown"})
	st.UpsertAccount(&model.Account{ID: "staleErr", APIKey: "k-staleerr", Enabled: true, Status: model.StatusError, LastErrAt: stale})
	st.UpsertAccount(&model.Account{ID: "freshErr", APIKey: "k-fresherr", Enabled: true, Status: model.StatusError, LastErrAt: fresh})
	st.UpsertAccount(&model.Account{ID: "blocked", APIKey: "k-blocked", Enabled: true, Status: model.StatusBlocked})
	st.UpsertAccount(&model.Account{ID: "off", APIKey: "k-off", Enabled: false, Status: "ok"})

	total, ready := st.AccountCounts()
	if total != 6 {
		t.Fatalf("total = %d, want 6", total)
	}
	// ok + unknown + staleErr = 3; freshErr / blocked / off don't count.
	if ready != 3 {
		t.Fatalf("ready = %d, want 3 (ok/unknown/stale error)", ready)
	}
}
