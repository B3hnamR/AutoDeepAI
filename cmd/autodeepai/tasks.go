package main

import (
	"autodeepai/internal/core/credimport"
	"autodeepai/internal/core/model"
	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/core/store"
	"autodeepai/internal/server"
	"autodeepai/internal/upstream/deepai"
	"context"
	"fmt"
	"log"
	"time"
)

// Background tasks and one-shot commands (import / seal).
// Background tasks take the gateway's lifetime context, not a request context.

func background(st *store.Store, srv *server.Server, parent context.Context) {
	// First catalog fetch: runs in parallel with listening and only affects the
	// model list on failure, not service availability.
	{
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		models, err := srv.RefreshModels(ctx)
		cancel()
		if err != nil {
			log.Printf("failed to fetch model catalog (using cache/fallback): %v", err)
		} else {
			log.Printf("model catalog updated: %d models, default %s", len(models), st.DefaultModel())
		}
	}

	saveTick := time.NewTicker(30 * time.Second)
	defer saveTick.Stop()
	modelTick := time.NewTicker(6 * time.Hour)
	defer modelTick.Stop()

	// Connection warmup: hit /models once per egress actually used by the pool to
	// finish DNS/TCP/TLS (including proxy CONNECT) ahead of time. The first real
	// inference request then skips a full handshake.
	//
	// Runs in its own goroutine and fails silently: warmup is pure optimization and
	// must not slow listening or log errors for a dead proxy. The 60s total budget
	// is fully separate from the request path.
	warmDone := make(chan struct{})
	go func() {
		defer close(warmDone)
		ctx, cancel := context.WithTimeout(parent, 60*time.Second)
		defer cancel()
		start := time.Now()
		n := srv.Pool.WarmUp(ctx)
		if n > 0 {
			log.Printf("[warmup] pre-warmed upstream connections for %d egresses (%s)", n, time.Since(start).Round(time.Millisecond))
		}
	}()
	defer func() { <-warmDone }()

	for {
		select {
		case <-parent.Done():
			return
		case <-saveTick.C:
			// status=error only means "the last request failed". If no new failure
			// shows up it's historical noise; reset it to ok, otherwise the badge /
			// account list stays gray forever (docs/changes.md §45).
			if n := srv.Pool.RecoverStaleErrors(time.Now()); n > 0 {
				log.Printf("[decay] error markers on %d accounts unseen for over %s; reset to ok", n, model.ErrorStaleAfter)
			}
			if err := st.Save(); err != nil {
				log.Printf("periodic state save failed: %v", err)
			}
			// Session stickiness binding: a no-op when nothing changed (dirty marker).
			srv.Pool.FlushSticky()
		case <-modelTick.C:
			ctx, cancel := context.WithTimeout(parent, 30*time.Second)
			models, err := srv.RefreshModels(ctx)
			cancel()
			if err != nil {
				log.Printf("periodic model catalog refresh failed: %v", err)
			} else {
				log.Printf("model catalog refreshed: %d models", len(models))
			}
		}
	}
}

// quotaGuard is the background quota guardian: re-probes in batches by refresh_at /
// staleness so nobody has to click "refresh all quotas" by hand (a full probe of
// 653 accounts takes 11 minutes).
//
// Its own goroutine instead of packing it into background: when upstream hangs a
// batch takes minutes (24 accounts / 4 concurrent × 20s timeout) and would block
// the 30s periodic save.
func quotaGuard(srv *server.Server, ctx context.Context) {
	tick := time.NewTicker(poolsvc.QuotaGuardInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if n := srv.Pool.ReprobeStale(ctx, poolsvc.QuotaGuardBatch); n > 0 {
				log.Printf("[quota] background re-probed quota for %d accounts", n)
			}
		}
	}
}

// checkInWarm is background check-in warmup: it consumes due /theos check-ins
// ahead of time, off the request path.
//
// Check-in itself is a synchronous call before inference (the nonce echo is how
// upstream identifies a real client, so it can't move after inference); during the
// 37 hours of 2026-11-22 online, 940 requests were blocked by it, burning the full
// 10s budget at worst. After warmup the hot path still calls EnsureCheckIn
// (semantics unchanged) but most calls return immediately because the echo was just done.
//
// Period 30s: within the half-life (seconds/2, default 300s) only 1–2 accounts
// match; batch cap 8, 2 concurrent — when all 16 accounts are due at most 4 rounds
// drain them, each round budgeted at 20s (warmup does not use the hot path's 2.5s
// short budget; residential proxy cold start alone takes 6–8s). The round ctx is
// 120s: the worst case of 8 accounts / 2 concurrent × 20s = 80s fits.
func checkInWarm(srv *server.Server, parent context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-parent.Done():
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(parent, 120*time.Second)
			n := srv.WarmCheckIns(ctx, 8, 2)
			cancel()
			if n > 0 {
				log.Printf("[checkin] background pre-warmed check-in for %d accounts", n)
			}
		}
	}
}

// autoImport tries to import local desktop credentials on startup.
func autoImport(st *store.Store, dir string) {
	results, err := credimport.ImportAllFromDesktop(dir)
	if err != nil {
		log.Printf("did not auto-import desktop credentials (you can import manually in the console): %v", err)
		return
	}
	added, updated := 0, 0
	for _, res := range results {
		if st.UpsertAccount(res.Account) {
			added++
		} else {
			updated++
		}
	}
	if err := st.Save(); err != nil {
		log.Printf("failed to save accounts: %v", err)
		return
	}
	for _, res := range results {
		log.Printf("imported account %s (%s, username=%s)", res.Account.Name, res.Path, res.Account.Username)
	}
	log.Printf("desktop credential import complete: added %d, updated %d", added, updated)
}

func runImport(st *store.Store, dir string) {
	results, err := credimport.ImportAllFromDesktop(dir)
	if err != nil {
		log.Fatalf("import failed: %v", err)
	}
	added, updated := 0, 0
	for _, res := range results {
		isNew := st.UpsertAccount(res.Account)
		state := "updated"
		if isNew {
			state = "added"
			added++
		} else {
			updated++
		}
		fmt.Printf("%s account %s\ncredential file: %s\nusername: %s\nKey: %s\n\n",
			state, res.Account.Name, res.Path, res.Account.Username, deepai.MaskSecret(res.Account.APIKey))
	}
	if err := st.Save(); err != nil {
		log.Fatalf("save failed: %v", err)
	}
	fmt.Printf("imported %d accounts total (added %d, updated %d) → %s\n", len(results), added, updated, st.Path())
}

// runSeal performs the one-shot sealing of existing data: rewrite plaintext in the
// main file, stats and logs all into ciphertext.
//
// Difference from a regular Save: Save only rewrites what changes afterwards and
// does not backfill append-only logs, hence the separate -seal entry point.
func runSeal(st *store.Store, yes bool) {
	if !st.MasterKeySet() {
		log.Fatalf("%s not set: write it into .env or export it as an env var first (openssl rand -hex 32)\n"+
			"  Note: once sealed, losing the key makes the account pool unrecoverable.", store.EnvMasterKey)
	}
	if !yes {
		log.Fatalf("This will rewrite %s and its stats/log side files as ciphertext (irreversible).\n"+
			"  Stop the running gateway first, then run: -seal -yes\n  Key fingerprint: %s",
			st.Path(), st.MasterKeyFingerprint())
	}
	rep, err := st.Reseal()
	if err != nil {
		log.Fatalf("seal failed: %v", err)
	}
	fmt.Printf("sealed %d files (accounts %d, historical plaintext log lines %d, kept as-is %d)\n",
		len(rep.Files), rep.Accounts, rep.SealedLines, rep.KeptLines)
	for _, f := range rep.Files {
		fmt.Printf("  - %s\n", f)
	}
	fmt.Printf("key fingerprint: %s\n", st.MasterKeyFingerprint())
	fmt.Printf("⚠ be sure to back up %s: losing it makes the pool undecryptable.\n", store.EnvMasterKey)
}

// defaultDataPath returns the default state file path.
//
// Prefer the user's private config directory (%AppData% on Windows, ~/.config on
// Unix): the state file holds upstream keys and account passwords, and when placed
// next to the executable it often ends up in a shared directory (Program Files, a
// shared drive) readable by any user on the machine.
//
// To avoid breaking existing deployments: if a state file already exists in the old
// location (next to the executable), keep using it, otherwise the pool appears to
// "vanish into thin air".
