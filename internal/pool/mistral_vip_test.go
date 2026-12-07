package pool

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"account-pool-balancer/internal/config"
)

func vipConfig(ids ...string) *config.Config {
	var accounts []config.Account
	for _, id := range ids {
		accounts = append(accounts, config.Account{ID: id, Provider: config.ProviderMistralVIP, Group: config.MistralVIPGroup, RuntimeKey: "mstrl_synthetic_" + id, Enabled: true})
	}
	cfg := testConfig(accounts...)
	cfg.Accounts = append(cfg.Accounts, config.Account{ID: "m1", Provider: config.ProviderMistral, Group: config.MistralGroup, RuntimeKey: "mstrl_synthetic_m1", Enabled: true})
	cfg.ClientKeys = []config.ClientKey{
		{ID: "vipcaller", Group: config.MistralVIPGroup, Provider: config.ProviderMistralVIP, Enabled: true, KeyHash: config.HashKey("synthetic-vip-key")},
		{ID: "caller", Group: config.MistralGroup, Provider: config.ProviderMistral, Enabled: true, KeyHash: config.HashKey("synthetic-downstream-key")},
	}
	cfg.Routing.Strategy = "ordered"
	if err := cfg.Normalize(); err != nil {
		panic(err)
	}
	return cfg
}

func vipAcquire(t *testing.T, p *Pool, cfg *config.Config, req Request) *Lease {
	t.Helper()
	req.Group, req.ClientKeyID, req.Explicit = config.MistralVIPGroup, "vipcaller", true
	if req.RequestID == "" {
		req.RequestID = req.Affinity
	}
	l, err := p.Acquire(context.Background(), cfg.ForProvider(config.ProviderMistralVIP), req)
	if err != nil {
		t.Fatal(err)
	}
	l.MarkSent()
	return l
}

func TestMistralVIPBindingsPersistAndHit(t *testing.T) {
	cfg := vipConfig("v1", "v2")
	p := New(nil)
	key := strings.Repeat("c", 64)
	l := vipAcquire(t, p, cfg, Request{Affinity: key})
	first := l.Account.ID
	l.Release()
	saved, _ := p.ExportState()
	if len(saved.MistralBindings) != 1 {
		t.Fatal("VIP binding not persisted as a Mistral-family preference")
	}
	restored := New(nil)
	restored.ImportMistralBindings(saved.MistralBindings, cfg)
	next := vipAcquire(t, restored, cfg, Request{Affinity: key})
	defer next.Release()
	if next.Account.ID != first || next.Decision.BindingResult != "hit" {
		t.Fatalf("restored VIP binding missed: %+v", next.Decision)
	}
}

func TestMistralVIPIndependentBindingCapacity(t *testing.T) {
	cfg := vipConfig("v1")
	n := 2
	cfg.MistralVIP.BindingCapacity = &n
	p := New(nil)
	p.ConfigureBindings(cfg)
	for i := 0; i < 3; i++ {
		vipAcquire(t, p, cfg, Request{Affinity: fmt.Sprintf("%064x", i)}).Release()
	}
	if limit, independent := p.BindingCapacityFor(config.ProviderMistralVIP); limit != 2 || !independent {
		t.Fatal("VIP capacity not reported")
	}
	if limit, independent := p.BindingCapacityFor(config.ProviderMistral); limit != maxBindings || independent {
		t.Fatal("VIP capacity leaked into Mistral")
	}
	if p.Views(cfg)["v1"].Bindings != 2 || p.SharedBindingCount() != 0 {
		t.Fatal("VIP LRU not trimmed to its own capacity", p.Views(cfg)["v1"].Bindings)
	}
}

func TestMaxBoundSessionsSpreadsNewSessions(t *testing.T) {
	cfg := vipConfig("v1", "v2", "v3")
	p := New(nil)
	got := map[string]int{}
	for i := 0; i < 6; i++ {
		l := vipAcquire(t, p, cfg, Request{Affinity: fmt.Sprintf("%064x", i), MaxBoundSessions: 2})
		got[l.Account.ID]++
		l.Release()
	}
	if got["v1"] != 2 || got["v2"] != 2 || got["v3"] != 2 {
		t.Fatalf("sessions not spread by the cap: %v", got)
	}
	// every account full: the cap is ignored instead of refusing
	l := vipAcquire(t, p, cfg, Request{Affinity: fmt.Sprintf("%064x", 99), MaxBoundSessions: 2})
	l.Release()
	// an existing session keeps its account even when that account is full
	again := vipAcquire(t, p, cfg, Request{Affinity: fmt.Sprintf("%064x", 0), MaxBoundSessions: 1})
	defer again.Release()
	if again.Decision.BindingResult != "hit" {
		t.Fatal("bound session migrated by the cap")
	}
}

func TestDeprioritizedGoesLastForNewSessions(t *testing.T) {
	cfg := vipConfig("v1", "v2")
	p := New(nil)
	l := vipAcquire(t, p, cfg, Request{Affinity: strings.Repeat("d", 64), Deprioritized: map[string]bool{"v1": true}})
	defer l.Release()
	if l.Account.ID != "v2" {
		t.Fatalf("deprioritized account chosen first: %s", l.Account.ID)
	}
	only := vipAcquire(t, p, cfg, Request{Affinity: strings.Repeat("e", 64), Deprioritized: map[string]bool{"v1": true, "v2": true}})
	defer only.Release()
	if only.Account.ID == "" {
		t.Fatal("all deprioritized must still serve")
	}
}
