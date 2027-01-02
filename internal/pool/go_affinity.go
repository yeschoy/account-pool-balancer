package pool

import (
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/quota"
)

func cacheAffinityProvider(provider string) bool {
	return provider == config.ProviderOpenCodeGo || provider == config.ProviderTencentCloudMaaS
}

func cacheSourceFor(cfg *config.Config, a config.Account) string {
	switch a.Provider {
	case config.ProviderOpenCodeGo:
		return quota.OpenCodeSource(cfg, a)
	case config.ProviderTencentCloudMaaS:
		return quota.TencentCloudMaaSSource(cfg, a)
	default:
		return ""
	}
}

// RememberCache records successful prompt-cache affinity in the pool's bounded
// LRU for OpenCode Go and TencentCloud MaaS. It is not server-side response
// state and is not persisted across restarts.
func (p *Pool) RememberCache(cfg *config.Config, key, accountID, model string) {
	if key == "" {
		return
	}
	a, ok := cfg.Account(accountID)
	if !ok || !cacheAffinityProvider(a.Provider) {
		return
	}
	src := cacheSourceFor(cfg, a)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rememberCacheLocked(cfg, a, src, key, model, p.now())
}

func (p *Pool) rememberCacheLocked(cfg *config.Config, a config.Account, src, key, model string, now time.Time) {
	accountID := a.ID
	if old := p.getBindingLocked(key, now); old != nil {
		if prev, ok := cfg.Account(old.accountID); ok && old.cacheSource == cacheSourceFor(cfg, prev) && p.unavailableLocked(cfg, prev, model, now) == "" {
			if old.accountID == accountID {
				old.expiresAt = now.Add(ttl(cfg, false))
				p.moveBindingLocked(old)
			}
			return // a busy fallback must not bounce the preferred cache owner
		}
	}
	p.deleteBindingLocked(key)
	p.expireBindingsLocked(now, 16)
	budget, limit := p.sharedLRU, maxBindings
	switch a.Provider {
	case config.ProviderOpenCodeGo:
		if p.goCapacity > 0 {
			budget, limit = p.goLRU, p.goCapacity
		}
	case config.ProviderTencentCloudMaaS:
		if p.tcmaasCapacity > 0 {
			budget, limit = p.tcmaasLRU, p.tcmaasCapacity
		}
	}
	if budget.Len() >= limit {
		if p.cacheBindings == 0 {
			return // optional cache hints never evict response/session state
		}
		victim := ""
		for el := budget.Back(); el != nil; el = el.Prev() {
			if b := el.Value.(*binding); b.cache {
				victim = b.key
				break
			}
		}
		if victim == "" {
			return
		} // optional cache hints never evict response/session state
		p.deleteBindingLocked(victim)
	}
	p.gen++
	b := &binding{
		key:         key,
		accountID:   accountID,
		goPool:      a.Provider == config.ProviderOpenCodeGo,
		tcmaasPool:  a.Provider == config.ProviderTencentCloudMaaS,
		cache:       true,
		cacheSource: src,
		confirmed:   true,
		expiresAt:   now.Add(ttl(cfg, false)),
		generation:  p.gen,
	}
	p.addBindingLocked(b, false)
	p.trimBindingsLocked()
}

func (p *Pool) UpstreamSession(key string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b := p.getBindingLocked(key, p.now()); b != nil {
		return b.session
	}
	return ""
}

func (p *Pool) PauseUntil(id, ruleID string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.stateLocked(id, p.now()); st != nil && st.RuleID == ruleID && p.now().Before(st.CooldownUntil) {
		return st.CooldownUntil
	}
	return time.Time{}
}

type BindingSummary struct {
	Sessions  int `json:"sessions"`
	Cache     int `json:"cache"`
	Responses int `json:"responses"`
}

// BindingSummaryFor ignores expired and other-provider accounts. It does not
// mutate leases, cursors or exported response-chain state.
func (p *Pool) BindingSummaryFor(accounts map[string]bool) BindingSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out BindingSummary
	for _, el := range p.bindings {
		b := el.Value.(*binding)
		if !accounts[b.accountID] || !p.now().Before(b.expiresAt) {
			continue
		}
		switch {
		case b.cache:
			out.Cache++
		case b.source != "":
			out.Responses++
		default:
			out.Sessions++
		}
	}
	return out
}
