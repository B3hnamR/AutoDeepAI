package poolsvc

import (
	"log"
	"strings"

	"autodeepai/internal/upstream/proxy"
)

// LoadProxyPool builds a round-robin proxy pool from PROXY_POOL -> PROXY_POOL_FILE.
//
// Config source matches bulk assignment (action=assign-proxy) and browser-login enrollment;
// returns (nil, nil) when unconfigured so callers skip auto assignment.
func LoadProxyPool() (*proxy.ProxyPool, error) {
	cfg := proxy.LoadConfig()
	raw := cfg.Pool
	if strings.TrimSpace(raw) == "" && strings.TrimSpace(cfg.File) != "" {
		if fileRaw, err := proxy.ReadProxyFile(cfg.File); err == nil {
			raw = fileRaw
		}
	}
	return proxy.NewProxyPool(raw)
}

// EnrollProxyPool returns the in-process reused enrollment proxy pool.
//
// Parse failure only logs and disables it (no enrollment block): proxy is optional.
func (p *Service) EnrollProxyPool() *proxy.ProxyPool {
	p.enrollPoolOnce.Do(func() {
		pool, err := LoadProxyPool()
		if err != nil {
			log.Printf("[enroll] proxy pool config error, skipping auto assignment: %v", err)
			return
		}
		p.enrollPool = pool
	})
	return p.enrollPool
}
