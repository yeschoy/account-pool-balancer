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

	// Release one core lease while total concurrency is still 8 (> 3*2):
	// dynamic targetN stays 5 (a1..a5), so a6 remains untouched.
	held[0].Release()
	mid := acquire(t, p, cfg, Request{Group: "default"})
	if mid.Account.ID == "a6" {
		t.Fatalf("unexpected expansion to a6 while total concurrency=8: %s", mid.Account.ID)
	}
	mid.Release()

	// Release expanded leases so total concurrency drops within core capacity (5 < 3*2):
	// dynamic targetN contracts back to 3 and new unbound requests return strictly to a1..a3.
	e1.Release()
	e2.Release()
	e3.Release()
	back := acquire(t, p, cfg, Request{Group: "default"})
	if back.Account.ID != held[0].Account.ID {
		t.Fatalf("expected contraction back to %s, got %s", held[0].Account.ID, back.Account.ID)
	}

	back.Release()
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

func TestHotPoolDynamicRPMExpansionBalancesAcrossTargetPool(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	accs := make([]config.Account, 12)
	for i := range accs {
		accs[i] = config.Account{ID: fmt.Sprintf("a%d", i+1)}
	}
	cfg := testConfig(accs...)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.Sticky = true
	cfg.Routing.HotPoolSize = 2
	cfg.Routing.HotPoolMaxRPM = 10

	// Bind two sticky sessions to the core hot pool (a1, a2) and drive 70 total 1m RPM
	// (35 each), far above the 2*10=20 base capacity -> targetN = 70/10 + 1 = 8 (a1..a8).
	for i := range 35 {
		for _, sess := range []string{"sess-a", "sess-b"} {
			l := acquire(t, p, cfg, Request{Group: "default", Affinity: sess, Explicit: true})
			if i == 0 && l.Account.ID != "a1" && l.Account.ID != "a2" {
				t.Fatalf("initial sticky session escaped core hot pool: %s", l.Account.ID)
			}
			l.MarkSent()
			l.Release()
		}
	}

	// Next 6 unbound requests must spread across all 6 newly expanded accounts a3..a8
	// instead of hammering a3 alone, while a9..a12 remain untouched.
	seen := map[string]int{}
	for range 6 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		seen[l.Account.ID]++
		l.MarkSent()
		l.Release()
	}
	for i := 3; i <= 8; i++ {
		id := fmt.Sprintf("a%d", i)
		if seen[id] != 1 {
			t.Fatalf("expected dynamic RPM expansion to balance across a3..a8, got %v", seen)
		}
	}
	for i := 9; i <= 12; i++ {
		id := fmt.Sprintf("a%d", i)
		if seen[id] != 0 {
			t.Fatalf("account %s beyond targetN=8 used unexpectedly: %v", id, seen)
		}
	}

	// Once the 1-minute sliding RPM window expires, targetN contracts back to 2 (a1..a2).
	now = now.Add(61 * time.Second)
	for range 4 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		if l.Account.ID != "a1" && l.Account.ID != "a2" {
			t.Fatalf("expected contraction back to a1..a2 after 1m, got %s", l.Account.ID)
		}
		l.MarkSent()
		l.Release()
	}
}

func TestHotPoolDynamicRPMExpandsOnSkewedStickyLoad(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	accs := make([]config.Account, 8)
	for i := range accs {
		accs[i] = config.Account{ID: fmt.Sprintf("a%d", i+1)}
	}
	cfg := testConfig(accs...)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.Sticky = true
	cfg.Routing.HotPoolSize = 2
	cfg.Routing.HotPoolMaxRPM = 10

	// Put 40 RPM on a single sticky session (on a1) while a2 still has 0 RPM.
	// Total 1m RPM = 40 -> targetN = 40/10 + 1 = 5 (a1..a5), so a2..a5 are all ready.
	var stickyOwner string
	for range 40 {
		l := acquire(t, p, cfg, Request{Group: "default", Affinity: "heavy-sess", Explicit: true})
		stickyOwner = l.Account.ID
		l.MarkSent()
		l.Release()
	}
	if stickyOwner != "a1" && stickyOwner != "a2" {
		t.Fatalf("unexpected sticky owner: %s", stickyOwner)
	}

	seen := map[string]int{}
	for range 4 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		seen[l.Account.ID]++
		l.MarkSent()
		l.Release()
	}
	if seen[stickyOwner] != 0 {
		t.Fatalf("saturated sticky owner %s received unbound traffic: %v", stickyOwner, seen)
	}
	if len(seen) != 4 {
		t.Fatalf("expected unbound traffic to balance across all 4 unsaturated accounts in a1..a5, got %v", seen)
	}
	for _, id := range []string{"a6", "a7", "a8"} {
		if seen[id] != 0 {
			t.Fatalf("standby account %s beyond targetN=5 used: %v", id, seen)
		}
	}
}

func TestHotPoolDynamicRPMClampsToFullPoolAndPrefersUnsaturated(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	accs := make([]config.Account, 6)
	for i := range accs {
		prio := 10
		if i == 0 {
			prio = 1
		}
		accs[i] = config.Account{ID: fmt.Sprintf("a%d", i+1), Priority: prio}
	}
	cfg := testConfig(accs...)
	cfg.Routing.Strategy = "ordered"
	cfg.Routing.Sticky = true
	cfg.Routing.HotPoolSize = 2
	cfg.Routing.HotPoolMaxRPM = 5

	// 50 RPM on higher-priority a1 -> need = 50/5 + 1 = 11, clamped to 6 (full pool).
	// Even though a1 has strictly higher priority, unsaturated a2..a6 must precede saturated a1.
	for range 50 {
		l := acquire(t, p, cfg, Request{Group: "default", Affinity: "s1", Explicit: true})
		if l.Account.ID != "a1" {
			t.Fatalf("expected s1 to bind to highest-priority a1, got %s", l.Account.ID)
		}
		l.MarkSent()
		l.Release()
	}
	seen := map[string]int{}
	for range 25 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		seen[l.Account.ID]++
		l.MarkSent()
		l.Release()
	}
	if seen["a1"] != 0 {
		t.Fatalf("saturated a1 received unbound traffic while a2..a6 were unsaturated: %v", seen)
	}
	for i := 2; i <= 6; i++ {
		id := fmt.Sprintf("a%d", i)
		if seen[id] != 5 {
			t.Fatalf("expected each unsaturated account a2..a6 to take 5 requests before reusing saturated a1, got %v", seen)
		}
	}
	// Once a1..a6 are all saturated, fallback orders hotBusy by strategy (priority 0 a1 wins).
	full := acquire(t, p, cfg, Request{Group: "default"})
	if full.Account.ID != "a1" {
		t.Fatalf("expected higher-priority a1 once all accounts are saturated, got %s", full.Account.ID)
	}
	full.MarkSent()
	full.Release()
}

func TestHotPoolDynamicConcurrencyBalancesAcrossExpandedPool(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	accs := make([]config.Account, 10)
	for i := range accs {
		accs[i] = config.Account{ID: fmt.Sprintf("a%d", i+1)}
	}
	cfg := testConfig(accs...)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.Sticky = true
	cfg.Routing.HotPoolSize = 2
	cfg.Routing.HotPoolMaxConcurrency = 2

	// Hold 5 concurrent sticky requests each on a1 and a2 (totalConc = 10 -> targetN = 10/2 + 1 = 6).
	var held []*Lease
	for range 5 {
		for _, sess := range []string{"s1", "s2"} {
			l := acquire(t, p, cfg, Request{Group: "default", Affinity: sess, Explicit: true})
			l.MarkSent()
			held = append(held, l)
		}
	}

	// Next 4 unbound requests should spread evenly across a3..a6 (1 each), not hammer a3 alone.
	seen := map[string]int{}
	for range 4 {
		l := acquire(t, p, cfg, Request{Group: "default"})
		seen[l.Account.ID]++
		l.MarkSent()
		held = append(held, l)
	}
	for i := 3; i <= 6; i++ {
		id := fmt.Sprintf("a%d", i)
		if seen[id] != 1 {
			t.Fatalf("expected dynamic concurrency expansion to balance across a3..a6, got %v", seen)
		}
	}
	for i := 7; i <= 10; i++ {
		id := fmt.Sprintf("a%d", i)
		if seen[id] != 0 {
			t.Fatalf("standby account %s beyond targetN=6 used: %v", id, seen)
		}
	}
	for _, l := range held {
		l.Release()
	}
}

func TestHotPoolHardLimitBelowSoftThresholdStillSpills(t *testing.T) {
	p := New(nil)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	p.SetClock(func() time.Time { return now })

	cfg := testConfig(
		config.Account{ID: "a1", MaxConc: 1},
		config.Account{ID: "a2", MaxConc: 1},
		config.Account{ID: "a3", MaxConc: 1},
		config.Account{ID: "a4", MaxConc: 1},
	)
	cfg.Routing.Strategy = "least-requests-1h"
	cfg.Routing.HotPoolSize = 2
	cfg.Routing.HotPoolMaxConcurrency = 8

	l1 := acquire(t, p, cfg, Request{Group: "default"})
	l2 := acquire(t, p, cfg, Request{Group: "default"})
	// totalConc=2 gives targetN=2, but both a1 and a2 reached hard MaxConc=1 -> must spill to a3.
	l3 := acquire(t, p, cfg, Request{Group: "default"})
	if l3.Account.ID != "a3" {
		t.Fatalf("expected spill to a3 when core accounts hit hard MaxConc, got %s", l3.Account.ID)
	}
	l1.Release()
	l2.Release()
	l3.Release()
}
