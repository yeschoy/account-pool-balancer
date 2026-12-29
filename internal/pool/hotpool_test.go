package pool

import (
	"context"
	"fmt"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
)

func TestHotPoolConcentratesExpandsByConcurrencyAndContracts(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	accs := make([]config.Account, 6)
	for i := range accs {
		accs[i] = config.Account{ID: fmt.Sprintf("a%d", i+1)}
	}
	cfg := testConfig(accs...)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.HotPoolSize = 3
	cfg.Routing.HotPoolMaxConcurrency = 2

	// 6 unbound requests with 0 held concurrency stay strictly within hot pool a1..a3.
	seen := map[string]int{}
	for range 12 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		seen[l.Account.ID]++
		l.MarkSent()
		l.Release()
	}
	for _, id := range []string{"a4", "a5", "a6"} {
		if seen[id] != 0 {
			t.Fatalf("standby account %s used while hot pool had capacity: %v", id, seen)
		}
	}
	for _, id := range []string{"a1", "a2", "a3"} {
		if seen[id] != 4 {
			t.Fatalf("hot pool did not balance within a1..a3: %v", seen)
		}
	}

	// Fill all 3 hot accounts to concurrency=2 (6 active leases total).
	var held []*Lease
	for range 6 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		if l.Account.ID != "a1" && l.Account.ID != "a2" && l.Account.ID != "a3" {
			t.Fatalf("expanded prematurely to %s", l.Account.ID)
		}
		held = append(held, l)
	}

	// Next 2 unbound requests expand incrementally to a4 (until a4 reaches 2).
	e1 := acquire(t, p, cfg, Request{Group: "default"})
	e2 := acquire(t, p, cfg, Request{Group: "default"})
	if e1.Account.ID != "a4" || e2.Account.ID != "a4" {
		t.Fatalf("expected incremental expansion to a4, got %s, %s", e1.Account.ID, e2.Account.ID)
	}
	// Next unbound request expands to a5.
	e3 := acquire(t, p, cfg, Request{Group: "default"})
	if e3.Account.ID != "a5" {
		t.Fatalf("expected second expansion to a5, got %s", e3.Account.ID)
	}

	// Release one hot lease -> new unbound requests contract back into the core hot pool.
	held[0].Release()
	back := acquire(t, p, cfg, Request{Group: "default"})
	if back.Account.ID != held[0].Account.ID {
		t.Fatalf("expected contraction back to %s, got %s", held[0].Account.ID, back.Account.ID)
	}

	back.Release()
	e1.Release()
	e2.Release()
	e3.Release()
	for _, l := range held[1:] {
		l.Release()
	}
}

func TestHotPoolExpandsBySoftRPMWithoutBlockingStickySessions(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	cfg := testConfig(
		config.Account{ID: "a1"},
		config.Account{ID: "a2"},
		config.Account{ID: "a3"},
	)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.Sticky = true
	cfg.Routing.HotPoolSize = 2
	cfg.Routing.HotPoolMaxRPM = 3

	// Establish a sticky session on one of the hot accounts.
	stickyLease := acquire(t, p, cfg, Request{Group: "default", Affinity: "sess-1", Explicit: true})
	stickyOwner := stickyLease.Account.ID
	stickyLease.MarkSent()
	stickyLease.Release()

	// Send 5 more unbound requests so both a1 and a2 reach soft RPM=3 (total 6).
	for range 5 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		if l.Account.ID != "a1" && l.Account.ID != "a2" {
			t.Fatalf("expanded before soft RPM threshold: %s", l.Account.ID)
		}
		l.MarkSent()
		l.Release()
	}

	// Unbound request now sees both a1 and a2 at RPM=3 -> expands to a3.
	spill := acquire(t, p, cfg, Request{Group: "default"})
	if spill.Account.ID != "a3" {
		t.Fatalf("expected RPM expansion to a3, got %s", spill.Account.ID)
	}
	spill.MarkSent()
	spill.Release()

	// Already-bound sticky session on stickyOwner is NOT blocked by soft HotPoolMaxRPM!
	lSticky, err := p.Acquire(context.Background(), cfg, Request{Group: "default", Affinity: "sess-1", Explicit: true})
	if err != nil {
		t.Fatalf("soft hot-pool RPM blocked bound session: %v", err)
	}
	if lSticky.Account.ID != stickyOwner || lSticky.Decision.BindingResult != "hit" {
		t.Fatalf("sticky session did not hit %s: %+v", stickyOwner, lSticky.Decision)
	}
	lSticky.MarkSent()
	lSticky.Release()

	// After 61s the 1-minute sliding RPM window expires -> unbound requests contract back to a1/a2.
	now = now.Add(61 * time.Second)
	back := acquire(t, p, cfg, Request{Group: "default"})
	if back.Account.ID != "a1" && back.Account.ID != "a2" {
		t.Fatalf("expected contraction back to hot pool after 1m, got %s", back.Account.ID)
	}
	back.Release()
}

func TestHotPoolReplacesCooledHotAccount(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	cfg := testConfig(
		config.Account{ID: "a1"},
		config.Account{ID: "a2"},
		config.Account{ID: "a3"},
		config.Account{ID: "a4"},
	)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.HotPoolSize = 2

	p.Cooldown("a1", "", now.Add(5*time.Minute), 429, "rate limit", "test")

	seen := map[string]int{}
	for range 6 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		seen[l.Account.ID]++
		l.MarkSent()
		l.Release()
	}
	if seen["a2"] != 3 || seen["a3"] != 3 || seen["a4"] != 0 {
		t.Fatalf("expected hot pool to shift to a2+a3 while a1 cools, got %v", seen)
	}
}
