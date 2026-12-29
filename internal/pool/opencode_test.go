package pool

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/quota"
)

func TestStrictContinuationNeverOverflowsOrRebinds(t *testing.T) {
	cfg := testConfig(config.Account{ID: "a", MaxConc: 1}, config.Account{ID: "b", MaxConc: 1})
	cfg.Routing.OnBindingBusy = "overflow"
	p := New(nil)
	p.Bind(cfg, "stateful", "a")
	l := acquire(t, p, cfg, Request{Affinity: "stateful", RequireBinding: true, RequestID: "r1"})
	_, err := p.Acquire(context.Background(), cfg, Request{Group: "default", Affinity: "stateful", RequireBinding: true, PreserveBinding: true})
	var busy *CapacityError
	if !errors.As(err, &busy) {
		t.Fatalf("busy binding switched account: %v", err)
	}
	l.Release()
	next := acquire(t, p, cfg, Request{Affinity: "stateful", RequireBinding: true, RequestID: "r2"})
	if next.Account.ID != "a" {
		t.Fatal("binding replaced")
	}
	next.Release()
	p.Quarantine("a", 401, "auth", "auth")
	_, err = p.Acquire(context.Background(), cfg, Request{Group: "default", Affinity: "stateful", RequireBinding: true})
	var binding *BindingError
	if !errors.As(err, &binding) {
		t.Fatalf("unavailable stateful chain reselected: %v", err)
	}
	_, err = p.Acquire(context.Background(), cfg, Request{Group: "default", Affinity: "missing", RequireBinding: true})
	if !errors.As(err, &binding) {
		t.Fatal("unknown response chose random account")
	}
}
func TestOpenCodeAccountCatalogAndUnknownQuota(t *testing.T) {
	cfg := config.Default()
	cfg.OpenCode.Enabled = true
	cfg.Accounts = []config.Account{{ID: "a", Provider: config.ProviderOpenCodeGo, RuntimeKey: "go-key-a-123", Enabled: true}, {ID: "b", Provider: config.ProviderOpenCodeGo, RuntimeKey: "go-key-b-123", Enabled: true}}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	snapshots := map[string]*quota.Snapshot{}
	for i, a := range cfg.Accounts {
		model := "only-a"
		if i == 1 {
			model = "only-b"
		}
		snapshots[a.ID] = &quota.Snapshot{Catalog: map[string]bool{model: true}, CatalogAt: time.Now(), OpenCode: &opencode.State{Source: quota.OpenCodeSource(cfg, a)}}
	}
	p := New(func(id string) *quota.Snapshot { return snapshots[id] })
	l, err := p.Acquire(context.Background(), cfg, Request{Group: config.ProviderOpenCodeGo, Model: "only-b"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Account.ID != "b" {
		t.Fatal("account A inherited B permission")
	}
	l.Release()
	cfg.Accounts[1].ProxyURL = "http://127.0.0.1:1234"
	if _, err := p.Acquire(context.Background(), cfg, Request{Group: config.ProviderOpenCodeGo, Model: "only-b"}); err == nil {
		t.Fatal("old proxy's catalog trusted")
	}
}
func TestOpenCodeBindingCheckpointRestoresOnlySameCredential(t *testing.T) {
	cfg := config.Default()
	cfg.OpenCode.Enabled = true
	cfg.Accounts = []config.Account{{ID: "a", Provider: config.ProviderOpenCodeZen, RuntimeKey: "zen-key-123", Enabled: true}}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	snap := &quota.Snapshot{Catalog: map[string]bool{"m": true}, CatalogAt: time.Now(), OpenCode: &opencode.State{Source: quota.OpenCodeSource(cfg, cfg.Accounts[0])}}
	p := New(func(string) *quota.Snapshot { return snap })
	key := strings.Repeat("a", 64)
	p.Bind(cfg, key, "a")
	exp, _ := p.ExportState()
	if len(exp.Bindings) != 1 {
		t.Fatal("Responses binding not checkpointed")
	}
	restored := New(func(string) *quota.Snapshot { return snap })
	restored.ImportState(exp, map[string]bool{"a": true})
	l, err := restored.Acquire(context.Background(), cfg, Request{Group: config.ProviderOpenCodeZen, Model: "m", Affinity: key, RequireBinding: true})
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	cfg.Accounts[0].RuntimeKey = "new-zen-key"
	snap = snapCopyWithNewSource(snap, cfg)
	if _, err := restored.Acquire(context.Background(), cfg, Request{Group: config.ProviderOpenCodeZen, Model: "m", Affinity: key, RequireBinding: true}); err == nil {
		t.Fatal("response chain attached to replacement key")
	}
}
func snapCopyWithNewSource(s *quota.Snapshot, c *config.Config) *quota.Snapshot {
	v := *s
	v.OpenCode = s.OpenCode.Clone()
	v.OpenCode.Source = quota.OpenCodeSource(c, c.Accounts[0])
	return &v
}
func TestTransportTraceAfterLeaseReleaseDoesNotSpendRPM(t *testing.T) {
	cfg := testConfig(config.Account{ID: "a", MaxRPM: 10})
	p := New(nil)
	l := acquire(t, p, cfg, Request{})
	l.Release()
	l.MarkSent()
	if v := p.Views(cfg)["a"]; v.Active != 0 || v.RPM != 0 {
		t.Fatalf("late trace revived a released lease: %+v", v)
	}
}

func TestOpenCodeConcurrentLeasesHaveSingleRPMCommit(t *testing.T) {
	cfg := testConfig(config.Account{ID: "a", MaxConc: 8, MaxRPM: 1000})
	p := New(nil)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Go(func() {
			l, err := p.Acquire(context.Background(), cfg, Request{Group: "default", Wait: 5 * time.Second})
			if err != nil {
				t.Error(err)
				return
			}
			l.MarkSent()
			l.MarkSent()
			l.Release()
			l.Release()
		})
	}
	wg.Wait()
	views := p.Views(cfg)
	if views["a"].Active != 0 || views["a"].RPM != 100 {
		t.Fatalf("lease/RPM inconsistency %+v", views["a"])
	}
}

func newGoPoolTestConfig(t *testing.T, accounts ...config.Account) (*config.Config, map[string]*quota.Snapshot) {
	t.Helper()
	cfg := config.Default()
	cfg.OpenCode.Enabled = true
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.Sticky = true
	cfg.Routing.ExplicitTTLSec = 600
	cfg.Routing.FallbackTTLSec = 60
	cfg.Routing.OnBindingBusy = "overflow"
	for i := range accounts {
		accounts[i].Provider = config.ProviderOpenCodeGo
		accounts[i].Group = config.ProviderOpenCodeGo
		accounts[i].Enabled = true
		if accounts[i].RuntimeKey == "" {
			accounts[i].RuntimeKey = "go-secret-key-" + accounts[i].ID
		}
	}
	cfg.Accounts = accounts
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	snaps := make(map[string]*quota.Snapshot, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		snaps[a.ID] = &quota.Snapshot{
			Catalog:   map[string]bool{"m": true},
			CatalogAt: time.Now(),
			OpenCode: &opencode.State{
				Source:   quota.OpenCodeSource(cfg, a),
				ModelsAt: time.Now(),
				Models:   map[string]opencode.Model{"m": {Protocol: opencode.Chat}},
			},
		}
	}
	return cfg, snaps
}

func TestRememberCacheRenewalMaintainsExpiryHeapAndLRU(t *testing.T) {
	cfg, snaps := newGoPoolTestConfig(t, config.Account{ID: "a", MaxConc: 2}, config.Account{ID: "b", MaxConc: 2})
	now := time.Now().Truncate(time.Second)
	p := New(func(id string) *quota.Snapshot { return snaps[id] })
	p.now = func() time.Time { return now }

	// Record hot at t=0 (expires t=60) and cold at t=10 (expires t=70).
	p.RememberCache(cfg, "cache-hot", "a", "m")
	now = now.Add(10 * time.Second)
	p.RememberCache(cfg, "cache-cold", "b", "m")

	// Renew hot at t=40 (expires t=100). Heap root must become cold (t=70) and
	// hot must move ahead of cold in sharedLRU.
	now = now.Add(30 * time.Second)
	p.RememberCache(cfg, "cache-hot", "a", "m")

	p.mu.Lock()
	if len(p.expiry) != 2 || p.expiry[0].key != "cache-cold" {
		p.mu.Unlock()
		t.Fatalf("expiry heap not rebalanced after renewal: root=%q len=%d", p.expiry[0].key, len(p.expiry))
	}
	if p.sharedLRU.Front().Value.(*binding).key != "cache-hot" {
		p.mu.Unlock()
		t.Fatal("renewed cache entry did not move to front of sharedLRU")
	}
	p.mu.Unlock()

	// At t=75, cold is expired (70) while hot is still live (100).
	now = now.Add(35 * time.Second)
	l, err := p.Acquire(context.Background(), cfg, Request{Group: config.ProviderOpenCodeGo, Model: "m", CacheAffinity: "cache-hot"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Account.ID != "a" || l.Decision.CacheResult != "hit" || l.Decision.Reason != "cache-affinity" {
		t.Fatalf("renewed cache entry lost or missed: account=%s cache=%s reason=%s", l.Account.ID, l.Decision.CacheResult, l.Decision.Reason)
	}
	l.Release()

	l, err = p.Acquire(context.Background(), cfg, Request{Group: config.ProviderOpenCodeGo, Model: "m", CacheAffinity: "cache-cold"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Decision.CacheResult != "miss" {
		t.Fatalf("expired cache entry did not expire: cache=%s", l.Decision.CacheResult)
	}
	l.Release()
}

func TestRememberCacheEvictionPrunesExpiredAndNeverEvictsLiveSessions(t *testing.T) {
	cfg, snaps := newGoPoolTestConfig(t, config.Account{ID: "a", MaxConc: 2})
	now := time.Now().Truncate(time.Second)
	p := New(func(id string) *quota.Snapshot { return snaps[id] })
	p.now = func() time.Time { return now }

	// Fill sharedLRU completely with live session bindings; RememberCache must not evict any.
	for i := range maxBindings {
		p.Bind(cfg, "sess-"+string(rune('0'+i%10))+"-"+time.Duration(i).String(), "a")
	}
	p.RememberCache(cfg, "cache-blocked", "a", "m")
	if _, ok := p.bindings["cache-blocked"]; ok {
		t.Fatal("cache hint evicted live session bindings")
	}

	// Once those session bindings expire, RememberCache must prune expired entries and succeed.
	now = now.Add(time.Duration(cfg.Routing.ExplicitTTLSec+10) * time.Second)
	p.RememberCache(cfg, "cache-allowed", "a", "m")
	if _, ok := p.bindings["cache-allowed"]; !ok {
		t.Fatal("expired session bindings blocked new cache hint")
	}
}

func TestOpenCodeGoFastPathPreservesSemantics(t *testing.T) {
	cfg, snaps := newGoPoolTestConfig(t, config.Account{ID: "a", MaxConc: 1}, config.Account{ID: "b", MaxConc: 1})
	p := New(func(id string) *quota.Snapshot { return snaps[id] })
	p.Bind(cfg, "sess-1", "a")
	p.RememberCache(cfg, "cache-1", "b", "m")

	// Sticky session hit outranks cache preference and reports session-preferred.
	l1, err := p.Acquire(context.Background(), cfg, Request{
		Group:         config.ProviderOpenCodeGo,
		Model:         "m",
		Affinity:      "sess-1",
		CacheAffinity: "cache-1",
		RequestID:     "r1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if l1.Account.ID != "a" || l1.Decision.BindingResult != "hit" || l1.Decision.CacheResult != "session-preferred" {
		t.Fatalf("unexpected sticky hit result: acct=%s binding=%s cache=%s", l1.Account.ID, l1.Decision.BindingResult, l1.Decision.CacheResult)
	}

	// PreserveBinding on busy sticky owner must wait on that specific account and not overflow to b.
	done := make(chan *Lease, 1)
	errCh := make(chan error, 1)
	go func() {
		l, err := p.Acquire(context.Background(), cfg, Request{
			Group:           config.ProviderOpenCodeGo,
			Model:           "m",
			Affinity:        "sess-1",
			PreserveBinding: true,
			Wait:            2 * time.Second,
			RequestID:       "r2",
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- l
	}()
	time.Sleep(30 * time.Millisecond)
	l1.Release()
	select {
	case err := <-errCh:
		t.Fatal(err)
	case l2 := <-done:
		if l2.Account.ID != "a" || l2.Decision.BindingResult != "hit" {
			t.Fatalf("PreserveBinding overflowed: acct=%s binding=%s", l2.Account.ID, l2.Decision.BindingResult)
		}
		l2.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("PreserveBinding waiter did not wake up on owner release")
	}

	// Stateless cache-affinity hit selects preferred owner, and falls back when owner is busy.
	lc, err := p.Acquire(context.Background(), cfg, Request{
		Group:         config.ProviderOpenCodeGo,
		Model:         "m",
		CacheAffinity: "cache-1",
		RequestID:     "r3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if lc.Account.ID != "b" || lc.Decision.Reason != "cache-affinity" || lc.Decision.CacheResult != "hit" || lc.Decision.BindingResult != "not-applicable" {
		t.Fatalf("unexpected cache hit: acct=%s reason=%s cache=%s binding=%s", lc.Account.ID, lc.Decision.Reason, lc.Decision.CacheResult, lc.Decision.BindingResult)
	}
	lf, err := p.Acquire(context.Background(), cfg, Request{
		Group:         config.ProviderOpenCodeGo,
		Model:         "m",
		CacheAffinity: "cache-1",
		RequestID:     "r4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if lf.Account.ID != "a" || lf.Decision.CacheResult != "busy-fallback" {
		t.Fatalf("unexpected busy cache fallback: acct=%s cache=%s", lf.Account.ID, lf.Decision.CacheResult)
	}
	lf.Release()
	lc.Release()

	// Policy-paused bound account reports policy-paused rather than generic unavailable.
	p.Cooldown("a", "", time.Now().Add(time.Minute), 403, "policy", "opencode-go-policy-refusal")
	_, err = p.Acquire(context.Background(), cfg, Request{
		Group:           config.ProviderOpenCodeGo,
		Model:           "m",
		Affinity:        "sess-1",
		PreserveBinding: true,
		RequestID:       "r5",
	})
	var unavail *UnavailableError
	if !errors.As(err, &unavail) || unavail.Reason != "policy-paused" {
		t.Fatalf("policy-paused reason lost on fast path: %v", err)
	}
}
