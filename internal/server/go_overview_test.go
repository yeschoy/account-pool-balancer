package server

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/pool"
	"account-pool-balancer/internal/quota"
)

func TestGoOverviewBudgetSummary(t *testing.T) {
	e := newGoGatewayEnv(t)
	cfg := e.s.cfg.Get()
	now := time.Date(2026, 12, 30, 1, 40, 0, 0, time.UTC)
	future := now.Add(3 * time.Hour)
	past := now.Add(-1 * time.Minute)

	mkUsage := func(rPct, wPct, mPct float64, rStatus string, rReset time.Time) *quota.Snapshot {
		return &quota.Snapshot{
			OpenCode: &opencode.State{
				UsageAt: now.Add(-1 * time.Minute),
				Usage: opencode.Usage{
					"rolling": {Status: rStatus, UsedPercent: rPct, RemainingPercent: 100 - rPct, ResetsAt: rReset},
					"weekly":  {Status: "ok", UsedPercent: wPct, RemainingPercent: 100 - wPct, ResetsAt: future},
					"monthly": {Status: "ok", UsedPercent: mPct, RemainingPercent: 100 - mPct, ResetsAt: future},
				},
			},
		}
	}

	views := []accountView{
		// Account 1: fresh, 25% rolling ($5 used / $15 rem), 20% weekly ($10 used / $40 rem), 10% monthly ($10 used / $90 rem)
		{ID: "g1", Name: "go-1", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(25, 20, 10, "ok", future)},
		// Account 2: fresh, rate-limited rolling ($20 used / $0 rem), 50% weekly ($25 used / $25 rem), 30% monthly ($30 used / $70 rem)
		{ID: "g2", Name: "go-2", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(80, 50, 30, "rate-limited", future)},
		// Account 3: fresh, rolling reset already passed (0% used / $20 rem), 0% weekly, 5% monthly ($5 used / $95 rem); temporarily cooled down still counts
		{ID: "g3", Name: "go-3", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(90, 0, 5, "rate-limited", past), Runtime: pool.View{State: &pool.AccountState{CooldownUntil: future}}},
		// Account 4: enabled but stale/unknown -> counts as unknownAccounts, not summed
		{ID: "g4", Name: "go-4", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: false, Quota: mkUsage(50, 50, 50, "ok", future)},
		// Account 5: disabled -> excludedAccounts
		{ID: "g5", Name: "go-5", Provider: config.ProviderOpenCodeGo, Enabled: false, QuotaFresh: true, Quota: mkUsage(0, 0, 0, "ok", future)},
		// Account 6: hard quarantined -> excludedAccounts
		{ID: "g6", Name: "go-6", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(0, 0, 0, "ok", future), Runtime: pool.View{State: &pool.AccountState{HardQuarantined: true}}},
		// Non-go account -> ignored completely
		{ID: "z1", Name: "zen-1", Provider: config.ProviderOpenCodeZen, Enabled: true, QuotaFresh: true, Quota: mkUsage(0, 0, 0, "ok", future)},
	}

	got := e.s.goOverviewAt(cfg, views, now)
	b := got.Budget
	if b.FreshAccounts != 3 || b.UnknownAccounts != 1 || b.ExcludedAccounts != 2 {
		t.Fatalf("unexpected account counts: %+v", b)
	}

	// Rolling: 3 * $20 = $60; used = $5 + $20 + $0 = $25; rem = $35; usedPct = 41.7%
	if b.Rolling.Accounts != 3 || b.Rolling.UnitUSD != 20 || b.Rolling.TotalUSD != 60 || b.Rolling.UsedUSD != 25 || b.Rolling.RemainingUSD != 35 || b.Rolling.UsedPercent != 41.7 {
		t.Fatalf("rolling mismatch: %+v", b.Rolling)
	}
	// Weekly: 3 * $50 = $150; used = $10 + $25 + $0 = $35; rem = $115; usedPct = 23.3%
	if b.Weekly.Accounts != 3 || b.Weekly.UnitUSD != 50 || b.Weekly.TotalUSD != 150 || b.Weekly.UsedUSD != 35 || b.Weekly.RemainingUSD != 115 || b.Weekly.UsedPercent != 23.3 {
		t.Fatalf("weekly mismatch: %+v", b.Weekly)
	}
	// Monthly: 3 * $100 = $300; used = $10 + $30 + $5 = $45; rem = $255; usedPct = 15.0%
	if b.Monthly.Accounts != 3 || b.Monthly.UnitUSD != 100 || b.Monthly.TotalUSD != 300 || b.Monthly.UsedUSD != 45 || b.Monthly.RemainingUSD != 255 || b.Monthly.UsedPercent != 15.0 {
		t.Fatalf("monthly mismatch: %+v", b.Monthly)
	}
}

func TestGoOverviewEndpointIncludesBudget(t *testing.T) {
	e := newGoGatewayEnv(t)
	r := httptest.NewRequest("GET", "/api/overview?provider=opencode-go", nil)
	w := httptest.NewRecorder()
	e.s.apiOverview(w, r)
	var got struct {
		Go                 goOverview `json:"go"`
		BindingLimit       int        `json:"bindingLimit"`
		BindingIndependent bool       `json:"bindingIndependent"`
		SharedBindingLimit int        `json:"sharedBindingLimit"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if got.BindingLimit != config.DefaultOpenCodeGoBindingCapacity || !got.BindingIndependent || got.SharedBindingLimit != 4096 {
		t.Fatalf("unexpected Go binding capacity overview: limit=%d ind=%v shared=%d", got.BindingLimit, got.BindingIndependent, got.SharedBindingLimit)
	}
	b := got.Go.Budget
	if b.Rolling.UnitUSD != 20 || b.Weekly.UnitUSD != 50 || b.Monthly.UnitUSD != 100 {
		t.Fatalf("unexpected unit USD: %+v", b)
	}
	if b.FreshAccounts != 2 || b.Rolling.TotalUSD != 40 || b.Weekly.TotalUSD != 100 || b.Monthly.TotalUSD != 200 {
		t.Fatalf("unexpected default env budget: %+v", b)
	}
}

func TestGoOverviewIncludesOpenCodeQuotaWithoutCatalogAt(t *testing.T) {
	e := newGoGatewayEnv(t)
	now := time.Now()
	e.s.quota.Forget("go2")
	e.s.quota.Load(map[string]*quota.Snapshot{
		"go1": {
			OpenCode: &opencode.State{
				UsageAt: now.Add(-1 * time.Minute),
				Usage: opencode.Usage{
					"rolling": {Status: "ok", UsedPercent: 10, RemainingPercent: 90, ResetsAt: now.Add(3 * time.Hour)},
					"weekly":  {Status: "ok", UsedPercent: 20, RemainingPercent: 80, ResetsAt: now.Add(24 * time.Hour)},
					"monthly": {Status: "ok", UsedPercent: 30, RemainingPercent: 70, ResetsAt: now.Add(72 * time.Hour)},
				},
			},
		},
	})
	r := httptest.NewRequest("GET", "/api/overview?provider=opencode-go", nil)
	w := httptest.NewRecorder()
	e.s.apiOverview(w, r)
	var got struct {
		Go goOverview `json:"go"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if got.Go.Budget.FreshAccounts != 1 || got.Go.Budget.Rolling.TotalUSD != 20 {
		t.Fatalf("expected g1 without CatalogAt to be counted in budget, got %+v", got.Go.Budget)
	}
}
