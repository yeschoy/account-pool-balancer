package pool

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/quota"
)

func TestLeaseCompleteCoalescedAccounting(t *testing.T) {
	cfg := config.Default()
	cfg.OpenCode.Enabled = true
	cfg.Accounts = []config.Account{{ID: "acc-1", Provider: config.ProviderOpenCodeGo, RuntimeKey: "sk-go-testkey-1", Enabled: true, MaxConc: 4}}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	snap := &quota.Snapshot{
		Catalog:   map[string]bool{"m1": true, "m2": true},
		CatalogAt: time.Now(),
		OpenCode:  &opencode.State{Source: quota.OpenCodeSource(cfg, cfg.Accounts[0])},
	}
	p := New(func(string) *quota.Snapshot { return snap })

	lease := acquire(t, p, cfg, Request{
		Group: config.ProviderOpenCodeGo, Model: "m2", RequestID: "req-1", CacheAffinity: "cache-k1",
	})
	lease.Complete(cfg, "m2", true, true, true, 12345, "cache-k1")
	// Calling Release/Complete a second time must be a safe no-op.
	lease.Release()
	lease.Complete(cfg, "m2", true, true, true, 99999, "cache-k1")

	views := p.Views(cfg)
	v, ok := views["acc-1"]
	if !ok {
		t.Fatalf("missing view for acc-1")
	}
	if v.Active != 0 || v.Samples != 1 {
		t.Fatalf("unexpected view after Complete: %+v", v)
	}
	p.mu.Lock()
	tok := p.tokens["acc-1"]
	var gotTok float64
	if tok != nil {
		gotTok = tok.value(p.now())
	}
	p.mu.Unlock()
	if math.Abs(gotTok-12345) > 1 {
		t.Fatalf("expected tokens≈12345, got %v", gotTok)
	}
	// Verify RememberCache persisted the cache affinity binding.
	l2 := acquire(t, p, cfg, Request{
		Group: config.ProviderOpenCodeGo, Model: "m2", RequestID: "req-2", CacheAffinity: "cache-k1",
	})
	if l2.Decision.CacheResult != "hit" {
		t.Fatalf("expected cache affinity hit after Complete, got %q", l2.Decision.CacheResult)
	}
	l2.Release()
}
func TestHealthRingBitmaskEquivalence(t *testing.T) {
	p := New(nil)
	rng := rand.New(rand.NewSource(7))
	base := time.Unix(1_700_000_000, 0)

	type refSlot struct {
		Minute int64
		Total  int
		OK     int
	}
	var ref [1440]refSlot
	for step := 0; step < 3000; step++ {
		now := base.Add(time.Duration(step*37) * time.Second)
		ok := rng.Intn(3) != 0
		p.mu.Lock()
		p.sampleLocked("a1", ok, now)
		gotRate, gotTotal, gotOK := p.healthLocked("a1", now)
		p.mu.Unlock()

		m := now.Unix() / 60
		idx := int(m % 1440)
		if ref[idx].Minute != m {
			ref[idx] = refSlot{Minute: m}
		}
		ref[idx].Total++
		if ok {
			ref[idx].OK++
		}
		from := now.Add(-24 * time.Hour).Unix() / 60
		var refTotal, refOK int
		for _, b := range ref {
			if b.Minute > from && b.Minute <= m {
				refTotal += b.Total
				refOK += b.OK
			}
		}
		refRate, refKnown := 0.0, false
		if refTotal >= MinHealthSamples {
			refRate, refKnown = float64(refOK)/float64(refTotal), true
		}
		if gotOK != refKnown || gotTotal != refTotal || math.Abs(gotRate-refRate) > 1e-9 {
			t.Fatalf("step %d: got (%v, %d, %v), want (%v, %d, %v)", step, gotRate, gotTotal, gotOK, refRate, refTotal, refKnown)
		}
	}
	p.now = func() time.Time { return base.Add(time.Duration(3000*37) * time.Second) }
	exp, changed := p.ExportState()
	if !changed || len(exp.Health["a1"]) == 0 {
		t.Fatalf("expected exported health buckets, changed=%v len=%d", changed, len(exp.Health["a1"]))
	}
}

func TestMistralWaitOverflowFastPath(t *testing.T) {
	cfg := testConfig(
		config.Account{ID: "m1", Name: "M1", Provider: config.ProviderMistral, Group: "mistral", MaxConc: 1},
		config.Account{ID: "m2", Name: "M2", Provider: config.ProviderMistral, Group: "mistral", MaxConc: 1},
	)
	r := cfg.Routing
	r.OnBindingBusy = "wait-overflow"
	r.Sticky = true
	cfg.Mistral.Routing = &r
	mcfg := cfg.ForProvider(config.ProviderMistral)
	p := New(nil)

	l1 := acquire(t, p, mcfg, Request{
		Group: "mistral", Model: "mistral-large-latest", RequestID: "r1", Affinity: "sess-1",
	})
	defer l1.Release()

	// With Wait=0 and wait-overflow, should immediately overflow to the other account.
	l2 := acquire(t, p, mcfg, Request{
		Group: "mistral", Model: "mistral-large-latest", RequestID: "r2", Affinity: "sess-1", Wait: 0,
	})
	if l2.Account.ID == l1.Account.ID || !l2.Decision.Overflow {
		t.Fatalf("expected overflow to second account, got acct=%s overflow=%v", l2.Account.ID, l2.Decision.Overflow)
	}
	l2.Release()

	// With Wait > 0 and OnBindingBusy=reject, a busy bound owner fails fast with
	// its real admission reason instead of scanning every candidate in the group.
	rReject := r
	rReject.OnBindingBusy = "reject"
	cfg.Mistral.Routing = &rReject
	rcfg := cfg.ForProvider(config.ProviderMistral)
	_, err := p.Acquire(context.Background(), rcfg, Request{
		Group: "mistral", Model: "mistral-large-latest", RequestID: "r3", Affinity: "sess-1", Wait: 10 * time.Millisecond, MaxWaiters: 4,
	})
	var ce *CapacityError
	if !errors.As(err, &ce) || ce.BlockedBy != "concurrency" {
		t.Fatalf("expected fast-path concurrency CapacityError, got %v", err)
	}
}

func BenchmarkPoolMistralAcquireCompleteParallel(b *testing.B) {
	accts := make([]config.Account, 64)
	for i := range accts {
		accts[i] = config.Account{
			ID:       fmt.Sprintf("m-%02d", i),
			Name:     fmt.Sprintf("M%02d", i),
			Provider: config.ProviderMistral,
			Group:    "mistral",
			MaxConc:  64,
			MaxRPM:   0,
		}
	}
	cfg := testConfig(accts...)
	mcfg := cfg.ForProvider(config.ProviderMistral)
	p := New(nil)
	for i := 0; i < 64; i++ {
		l, err := p.Acquire(context.Background(), mcfg, Request{
			Group: "mistral", Model: "mistral-large-latest", RequestID: "warm", Affinity: fmt.Sprintf("sess-%02d", i),
		})
		if err != nil {
			b.Fatal(err)
		}
		l.Complete(mcfg, "mistral-large-latest", true, true, true, 1000, "")
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			l, err := p.Acquire(context.Background(), mcfg, Request{
				Group: "mistral", Model: "mistral-large-latest", RequestID: "bench", Affinity: fmt.Sprintf("sess-%02d", i&63),
			})
			if err != nil {
				b.Error(err)
				return
			}
			l.Complete(mcfg, "mistral-large-latest", true, true, true, 210000, "")
			i++
		}
	})
}
