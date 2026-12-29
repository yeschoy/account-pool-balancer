package pool

// Local admission/lease benchmark with published-style normalized snapshots.
// No real credentials, upstream requests or synthetic-usage TPM claims.
import (
	"context"
	"fmt"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/quota"
)

func capacityBenchPool(n int, health bool) (*Pool, *config.Config, Request) {
	cfg := config.Default()
	cfg.Routing.Strategy = "smart"
	cfg.Routing.HealthFilter = health
	cfg.Routing.Sticky = true
	cfg.ClientKeys = []config.ClientKey{{ID: "research-client", Group: config.MistralGroup, KeyHash: config.HashKey("synthetic-downstream"), Enabled: true}}
	now := time.Now()
	snaps := make(map[string]*quota.Snapshot, n)
	for i := 0; i < n; i++ {
		a := config.Account{ID: fmt.Sprintf("research-%d", i), Provider: config.ProviderMistral, Group: config.MistralGroup, RuntimeKey: fmt.Sprintf("mstrl_synthetic_%08d", i), Enabled: true, Weight: 1}
		cfg.Accounts = append(cfg.Accounts, a)
		source := quota.ResponseBindingSource(cfg, a)
		snaps[a.ID] = &quota.Snapshot{CatalogSource: source, CatalogAt: now, Catalog: map[string]bool{"deepseek-v4-1-flash-1017": true}, Mistral: &quota.MistralState{Source: source, At: now, Budget: &quota.MistralBudget{Total: 300, UsedPercent: 20, Remaining: 240, Currency: "USD", ResetsAt: now.Add(24 * time.Hour)}}}
	}
	if err := cfg.Normalize(); err != nil {
		panic(err)
	}
	poller := quota.NewPoller(func() *config.Config { return cfg }, nil)
	poller.Load(snaps)
	p := New(poller.View)
	p.ConfigureBindings(cfg)
	if health {
		for _, a := range cfg.Accounts {
			p.health[a.ID] = &HealthRing{}
			r := p.health[a.ID]
			r[now.Unix()/60%1440] = healthSlot{minute: now.Unix() / 60, succ: 100}
		}
	}
	a := cfg.Accounts[n/2]
	key := config.HashKey("synthetic-session")
	p.ImportMistralBindings([]PersistedMistralBinding{{Key: key, AccountID: a.ID, ClientKeyID: "research-client", Source: mistralBindingSource(cfg, a, "research-client"), Explicit: true, ExpiresAt: now.Add(time.Hour)}}, cfg)
	return p, cfg.ForProvider(config.ProviderMistral), Request{Group: config.MistralGroup, Model: "deepseek-v4-1-flash-1017", Affinity: key, Explicit: true, ClientKeyID: "research-client", RequestID: "synthetic-request"}
}

func BenchmarkMistralCapacityFlow(b *testing.B) {
	for _, n := range []int{40, 400, 4000} {
		for _, health := range []bool{false, true} {
			for _, hit := range []bool{false, true} {
				b.Run(fmt.Sprintf("accounts=%d/health=%t/hit=%t", n, health, hit), func(b *testing.B) {
					p, cfg, req := capacityBenchPool(n, health)
					if !hit {
						req.Affinity = ""
					}
					b.ReportAllocs()
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							lease, err := p.Acquire(context.Background(), cfg, req)
							if err != nil {
								b.Error(err)
								return
							}
							if hit && lease.Decision.BindingResult != "hit" {
								b.Error("expected confirmed binding hit")
								return
							}
							lease.MarkSent()
							lease.Release()
						}
					})
				})
			}
		}
	}
}

func openCodeGoBenchPool(n int, strategy string) (*Pool, *config.Config, string, string) {
	cfg := config.Default()
	cfg.OpenCode.Enabled = true
	r := cfg.Routing
	r.Strategy = strategy
	r.Sticky = true
	r.HealthFilter = true
	cfg.OpenCode.GoRouting = &r
	cfg.ClientKeys = []config.ClientKey{{ID: "go-client", Group: config.ProviderOpenCodeGo, KeyHash: config.HashKey("synthetic-go-client"), Enabled: true}}
	now := time.Now()
	snaps := make(map[string]*quota.Snapshot, n)
	for i := 0; i < n; i++ {
		a := config.Account{ID: fmt.Sprintf("go-%d", i), Provider: config.ProviderOpenCodeGo, Group: config.ProviderOpenCodeGo, RuntimeKey: fmt.Sprintf("ocgo_synthetic_%08d", i), Enabled: true, Weight: 1}
		cfg.Accounts = append(cfg.Accounts, a)
		usage := opencode.Usage{
			"rolling": {Status: "ok", UsedPercent: 15, RemainingPercent: 85, ResetsAt: now.Add(4 * time.Hour)},
			"weekly":  {Status: "ok", UsedPercent: 20, RemainingPercent: 80, ResetsAt: now.Add(72 * time.Hour)},
			"monthly": {Status: "ok", UsedPercent: 10, RemainingPercent: 90, ResetsAt: now.Add(300 * time.Hour)},
		}
		snaps[a.ID] = &quota.Snapshot{
			CatalogAt: now,
			Catalog:   map[string]bool{"claude-sonnet-5": true},
			OpenCode:  &opencode.State{Source: quota.OpenCodeSource(cfg, a), UsageAt: now, Usage: usage},
		}
	}
	if err := cfg.Normalize(); err != nil {
		panic(err)
	}
	poller := quota.NewPoller(func() *config.Config { return cfg }, nil)
	poller.Load(snaps)
	p := New(poller.View)
	p.ConfigureBindings(cfg)
	for _, a := range cfg.Accounts {
		p.health[a.ID] = &HealthRing{}
		h := p.health[a.ID]
		h[now.Unix()/60%1440] = healthSlot{minute: now.Unix() / 60, succ: 100}
	}
	goCfg := cfg.ForProvider(config.ProviderOpenCodeGo)
	owner := cfg.Accounts[n/2].ID
	sessionKey := config.HashKey("synthetic-go-session")
	cacheKey := config.HashKey("synthetic-go-cache")
	p.BindWithSession(goCfg, sessionKey, owner, "apb-"+sessionKey)
	p.RememberCache(goCfg, cacheKey, owner, "claude-sonnet-5")
	return p, goCfg, sessionKey, cacheKey
}

func BenchmarkOpenCodeGoCapacityFlow(b *testing.B) {
	for _, n := range []int{40, 400, 4000} {
		for _, mode := range []string{"sticky-hit", "cache-hit", "miss"} {
			b.Run(fmt.Sprintf("accounts=%d/mode=%s", n, mode), func(b *testing.B) {
				p, cfg, sessionKey, cacheKey := openCodeGoBenchPool(n, "least-requests-1h")
				req := Request{
					Group:           config.ProviderOpenCodeGo,
					Model:           "claude-sonnet-5",
					RequestID:       "synthetic-go-req",
					PreserveBinding: true,
				}
				switch mode {
				case "sticky-hit":
					req.Affinity, req.Explicit, req.CacheAffinity = sessionKey, true, cacheKey
				case "cache-hit":
					req.CacheAffinity = cacheKey
				}
				b.ReportAllocs()
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						lease, err := p.Acquire(context.Background(), cfg, req)
						if err != nil {
							b.Error(err)
							return
						}
						lease.MarkSent()
						lease.Release()
					}
				})
			})
		}
	}
}
