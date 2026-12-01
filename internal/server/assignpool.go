package server

import (
	"os"
	"strings"
	"sync"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/upstream/proxy"
)

// Assignment proxy pool: in-process cache, auto-reloaded when the configuration changes.
//
// Why cache: the `ProxyPool.Next()` cursor must persist across calls; otherwise every "assign proxy" starts from entry 0 and new accounts pile onto one egress (bug fixed in v0.1.17).
//
// Why reload: after an operator appends proxies to `PROXY_POOL_FILE`, a startup-time-only snapshot would keep the console from seeing them until a gateway restart (the pre-v0.1.17 behavior).
// The fingerprint is "env var value + file mtime": any change rebuilds the pool (cursor reset to zero,
// which is exactly what we want right after a batch of new egress nodes is added).
type assignPoolCache struct {
	mu    sync.Mutex
	pool  *proxy.ProxyPool
	stamp string
}

// assignProxyPool returns the assignment proxy pool (reloaded on demand).
func (s *Server) assignProxyPool() (*proxy.ProxyPool, error) {
	cfg := proxy.LoadConfig()
	stamp := cfg.Pool + "|" + cfg.File + "|" + poolFileStamp(cfg.File)

	s.assignPool.mu.Lock()
	defer s.assignPool.mu.Unlock()
	if s.assignPool.pool != nil && s.assignPool.stamp == stamp {
		return s.assignPool.pool, nil
	}
	pool, err := poolsvc.LoadProxyPool()
	if err != nil {
		return nil, err
	}
	s.assignPool.pool, s.assignPool.stamp = pool, stamp
	return pool, nil
}

// poolFileStamp returns the proxy file's mtime (empty string when unreadable, treated as "unchanged").
func poolFileStamp(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return time.Unix(0, st.ModTime().UnixNano()).UTC().Format(time.RFC3339Nano)
}
