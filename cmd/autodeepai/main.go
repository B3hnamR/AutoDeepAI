// AutoDeepAI reverse-engineers the upstream model service of the local DeepAI
// Code desktop client into an OpenAI / Anthropic compatible Go gateway.
//
// It reuses the API key the desktop client is already signed in with, so no
// separate key is needed; implemented with the Go standard library only.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"autodeepai/internal/core/credimport"
	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/envfile"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/platform/machine"
	"autodeepai/internal/server"
	"autodeepai/internal/upstream/deepai"
)

// version is injected at build time: -ldflags "-X main.version=1.0.0"
var version = "1.0.0"

// The Windows GUI build sets this to true at link time; CLI builds remain headless.
var desktopDefault = "false"

func main() {
	// Logging comes first, before anything else: take over the stdlib log output
	// as one JSON object per line. Existing log.Printf calls need no change; the
	// msg field keeps the original text.
	logx.Setup(nil)

	// Must run before any env var is read: flag defaults (envOr) and store.Open's
	// master key both read the process environment directly. Previously .env was
	// only loaded lazily in the registration path, so AUTODEEP_MASTER_KEY never
	// took effect for gateway startup (the state file could only stay plaintext).
	envfile.Load()

	var (
		host       = flag.String("host", envOr("AUTODEEP_HOST", "127.0.0.1"), "listen address")
		port       = flag.Int("port", envInt("AUTODEEP_PORT", 10087), "listen port")
		dataPath   = flag.String("data", envOr("AUTODEEP_DATA_PATH", ""), "state file path (defaults to the executable directory)")
		deepaiDir  = flag.String("deepai-dir", envOr("AUTODEEP_DATA_DIR", ""), "DeepAI Code data directory (auto-detected when empty)")
		importOnly = flag.Bool("import", false, "import desktop credentials once then exit")
		noImport   = flag.Bool("no-import", false, "do not auto-import desktop credentials on startup")
		adminPw    = flag.String("admin-password", envOr("AUTODEEP_ADMIN_PASSWORD", ""), "admin password (overrides the setting in the state file when non-empty)")
		allowOpen  = flag.Bool("allow-insecure", envBool("AUTODEEP_ALLOW_INSECURE", false), "allow non-loopback listen without an admin password (insecure)")
		seal       = flag.Bool("seal", false, "seal existing plaintext state/stats/logs into ciphertext then exit (needs "+store.EnvMasterKey+")")
		sealYes    = flag.Bool("yes", false, "with -seal: confirm the irreversible sealing")
		showVer    = flag.Bool("version", false, "print the version then exit")
		desktop    = flag.Bool("desktop", envBool("AUTODEEP_DESKTOP", desktopDefault == "true"), "open the console in an app window (Windows)")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("autodeepai", version)
		return
	}

	windowed := *desktop && !*importOnly && !*seal
	if windowed {
		if runtime.GOOS != "windows" {
			fatal(false, "desktop mode is only available on Windows; run without -desktop")
		}
		var err error
		*host, err = desktopListenHost(*host)
		if err != nil {
			fatal(true, err.Error())
		}
		already, release, err := singleInstance()
		if err != nil {
			fatal(true, "Could not check for another running copy: "+err.Error())
		}
		if already {
			if focusExistingDesktop() {
				return
			}
			notify(appTitle, "AutoDeepAI is already running. Open it from the taskbar or system tray, or close it first.")
			return
		}
		defer release()
		if f, err := openDesktopLog(); err != nil {
			fatal(true, "Could not open the AutoDeepAI log: "+err.Error())
		} else {
			defer f.Close()
			logx.Setup(f)
		}
	}

	// Claim the port before opening or writing state. A second launch must not
	// import credentials or save settings while another gateway owns the port.
	var listener net.Listener
	if !*importOnly && !*seal {
		addr := net.JoinHostPort(strings.Trim(strings.TrimSpace(*host), "[]"), fmt.Sprint(*port))
		var err error
		listener, err = net.Listen("tcp", addr)
		if err != nil {
			fatal(windowed, fmt.Sprintf("Cannot start the gateway on %s: %v", addr, err))
		}
		defer listener.Close()
	}

	if *dataPath == "" {
		*dataPath = defaultDataPath()
	}

	st, err := store.Open(*dataPath)
	if err != nil {
		fatal(windowed, "Failed to open the state file: "+err.Error())
	}
	log.Printf("state file: %s", st.Path())
	if st.MasterKeySet() {
		log.Printf("state file encryption: enabled (AES-256-GCM, key fingerprint %s, from %s)", st.MasterKeyFingerprint(), store.EnvMasterKey)
		if !st.Encrypted() {
			log.Printf("  still plaintext on disk: the first save rewrites it; historical logs can be sealed now with -seal.")
		}
	} else {
		log.Printf("⚠ state file not encrypted: upstream API keys / account passwords land on disk in plaintext.")
		log.Printf("  Put %s=$(openssl rand -hex 32) into .env and restart (.env is now loaded on startup), "+
			"then run -seal to seal existing plaintext too.", store.EnvMasterKey)
	}

	if *seal {
		runSeal(st, *sealYes)
		return
	}

	machineID := machine.ID()
	if machineID != "" {
		st.SetMachineID(machineID)
		log.Printf("machine fingerprint: %s… (used by upstream to grant free daily Theos)", machineID[:12])
	} else {
		log.Printf("⚠ failed to read machine fingerprint: upstream rejects all model requests (426 lane_version_unsupported)")
		log.Printf("  Set DEEPAI_MACHINE_ID=<original machine UUID>; on Windows you can run:")
		log.Printf("  powershell -Command \"(Get-CimInstance Win32_ComputerSystemProduct).UUID\"")
	}

	if *importOnly {
		runImport(st, *deepaiDir)
		return
	}

	// Command-line / env vars take priority over the state file; persist right away after setting.
	if *adminPw != "" {
		st.UpdateSettings(func(s *store.Settings) { s.AdminPassword = *adminPw })
		if err := st.Save(); err != nil {
			log.Printf("failed to save admin password: %v", err)
		} else {
			log.Printf("admin password enabled (from command line / AUTODEEP_ADMIN_PASSWORD)")
		}
	}

	if !*noImport {
		autoImport(st, *deepaiDir)
	}
	if envAcct := credimport.EnvAccount(); envAcct != nil {
		if isNew := st.UpsertAccount(envAcct); isNew {
			log.Printf("added account %s from DEEPAI_API_KEY", envAcct.Name)
			_ = st.Save()
		}
	}

	// A non-loopback listen means the gateway is exposed to a LAN / the internet,
	// so two baselines can't rely on "defaults": the admin surface must have a
	// password and the data plane must already have a key. Otherwise, from startup
	// until a key is created by hand, the upstream account pool is an open relay
	// with no auth.
	if !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		if st.Settings().AdminPassword == "" && !*allowOpen {
			fatal(windowed, fmt.Sprintf("listen address %q is not a loopback address but no admin password is set: the console will be open to the LAN.\n"+
				"  Set a password with -admin-password or AUTODEEP_ADMIN_PASSWORD;\n"+
				"  to really run without a password, add -allow-insecure explicitly (or AUTODEEP_ALLOW_INSECURE=1).", *host))
		}
		if !st.HasKeys() {
			k := st.AddKey("bootstrap", "default")
			if err := st.Save(); err != nil {
				fatal(windowed, "failed to generate bootstrap key: "+err.Error())
			}
			log.Printf("non-loopback listen with no key issued yet; generated bootstrap key %s (reveal it in the console)", deepai.MaskSecret(k.Key))
		}
	}

	if err := serveGateway(st, listener, windowed); err != nil {
		fatal(windowed, err.Error())
	}
}

// fatal reports a startup failure the user can actually see: a dialog in desktop mode (there is no
// console), log.Fatalf with the message as before otherwise.
func fatal(desktop bool, msg string) {
	if desktop {
		log.Printf("fatal: %s", msg)
		notify(appTitle, msg)
		os.Exit(1)
	}
	log.Fatalf("%s", msg)
}

// appTitle is the app's display name: window title, dialog caption, and the log/state folder name.
const appTitle = "AutoDeepAI"

type desktopHooks struct {
	traySettings   func() (showInTray, closeToTray bool)
	setCloseToTray func(bool) error
}

func openDesktopLog() (*os.File, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(base, appTitle, "autodeepai.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// serveGateway starts the gateway and blocks until it should exit, then shuts down in a fixed order.
//
// What it blocks on depends on the mode: console mode waits for Ctrl+C / SIGTERM, desktop mode
// waits for the app window to close. Both end in the same shutdown sequence, so a desktop exit
// persists state exactly like a console Ctrl+C does.
func serveGateway(st *store.Store, listener net.Listener, desktop bool) error {
	srv := server.New(st)
	srv.SetVersion(version)
	if desktop {
		srv.OnSettingsSaved = func(store.Settings) { notifyDesktopSettings() }
	}

	addr := listener.Addr().String()
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
		// The request body is JSON (attachments up to 64MB go via extensions); 60s is plenty;
		// without it a slow request could hold the connection open indefinitely.
		ReadTimeout: 60 * time.Second,
		// Reclaim idle keep-alive connections; streaming responses can last minutes, so no WriteTimeout.
		IdleTimeout: 120 * time.Second,
	}

	// Background tasks: first catalog fetch + periodic save + periodic catalog refresh.
	// Deliberately started before listening: the first catalog fetch may hit the 20s
	// upstream timeout, so start it, then start listening; the two run in parallel
	// and don't block each other.
	bg, stopBG := context.WithCancel(context.Background())
	defer stopBG()
	var workers sync.WaitGroup
	// Lane probe: use pool credentials to probe /models and persist on hit; on failure
	// keep the old value and don't block startup.
	workers.Go(func() {
		lane, err := srv.RefreshLane(bg)
		if err != nil {
			log.Printf("lane probe failed (keeping %s): %v", srv.CurrentLane(), err)
			return
		}
		log.Printf("lane version: %s (startup /models probe)", lane)
	})

	workers.Go(func() { background(st, srv, bg) })
	workers.Go(func() { quotaGuard(srv, bg) })
	workers.Go(func() { checkInWarm(srv, bg) })

	serveErr := make(chan error, 1)
	go func() {
		// A one-line structured summary: encryption state, data path, pool size — the
		// things you look at first when troubleshooting — were scattered across
		// multi-line logs before, so machine collection needed regexes. A JSON
		// line can be grepped/jq'd directly.
		total, ready := st.AccountCounts()
		summary, _ := json.Marshal(map[string]any{
			"event":         "startup",
			"version":       version,
			"listen":        addr,
			"data":          st.Path(),
			"encrypted":     st.Encrypted(),
			"accounts":      total,
			"ready":         ready,
			"keys":          len(st.Keys()),
			"models":        len(st.Models()),
			"default_model": st.DefaultModel(),
			"machine_ready": st.MachineID() != "",
		})
		log.Printf("startup %s", summary)

		log.Printf("AutoDeepAI %s started: http://%s/ (proof=%s)", version, addr, deepai.ProofConfigFromEnv().Mode)
		if st.HasKeys() {
			log.Printf("API key issued; calls must carry Authorization: Bearer sk-...")
		} else {
			log.Printf("no API key issued yet: keyless calls are allowed from local loopback only, non-loopback sources get 503 (create one in the console)")
		}
		if st.Settings().AdminPassword != "" {
			log.Printf("admin endpoints require password auth (X-Admin-Password / Bearer)")
		} else {
			log.Printf("no admin password set; admin endpoints allow local access only (set one with -admin-password)")
		}
		serveErr <- httpSrv.Serve(listener)
	}()

	var runErr error
	if desktop {
		// The listener is already bound, so this can never open a different gateway.
		runErr = runDesktop("http://"+addr+"/", desktopHooks{
			traySettings: func() (bool, bool) {
				s := st.Settings()
				return s.ShowInTray, s.CloseToTray
			},
			setCloseToTray: func(v bool) error {
				st.UpdateSettings(func(s *store.Settings) { s.CloseToTray = v })
				return st.Save()
			},
		})
	} else {
		stop, unwatch := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer unwatch()
		select {
		case <-stop.Done():
		case err := <-serveErr:
			if !errors.Is(err, http.ErrServerClosed) {
				runErr = fmt.Errorf("serve gateway: %w", err)
			}
		}
	}

	stopBG()
	log.Printf("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		_ = httpSrv.Close()
		log.Printf("shutdown error: %v", err)
	}
	workers.Wait()
	srv.Close(ctx)
	return errors.Join(runErr, st.Save())
}
