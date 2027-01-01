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
	"account-pool-balancer/internal/stats"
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

func TestGoOverviewRecent5hAndReplenishPrediction(t *testing.T) {
	e := newGoGatewayEnv(t)
	cfg := e.s.cfg.Get()
	now := time.Now().UTC()
	future := now.Add(3 * time.Hour)

	mkUsage := func(rPct, wPct, mPct float64, rStatus string) *quota.Snapshot {
		return &quota.Snapshot{
			OpenCode: &opencode.State{
				UsageAt: now.Add(-1 * time.Minute),
				Usage: opencode.Usage{
					"rolling": {Status: rStatus, UsedPercent: rPct, RemainingPercent: 100 - rPct, ResetsAt: future},
					"weekly":  {Status: "ok", UsedPercent: wPct, RemainingPercent: 100 - wPct, ResetsAt: future},
					"monthly": {Status: "ok", UsedPercent: mPct, RemainingPercent: 100 - mPct, ResetsAt: future},
				},
			},
		}
	}

	// Record live stats for opencode-go (these fall inside both 1h and 5h windows).
	inTok, outTok, cachedTok := int64(4000), int64(1000), int64(2000)
	for range 4 {
		e.s.stats.Record(stats.Sample{
			AccountID: "g1",
			Provider:  config.ProviderOpenCodeGo,
			Model:     "kimi-k2.5",
			Result:    "success",
			Input:     &inTok,
			Output:    &outTok,
			Cached:    &cachedTok,
			Prompt:    inTok,
			Currency:  "USD",
			Cost:      3.5,
		})
	}
	// Other provider traffic must not bleed into opencode-go 5h usage.
	e.s.stats.Record(stats.Sample{
		AccountID: "f1",
		Provider:  config.ProviderFactory,
		Model:     "claude",
		Result:    "success",
		Currency:  "USD",
		Cost:      500.0,
	})

	// Case 1: Shortage — 3 fresh accounts, 1 is weekly-exhausted (so effectiveAccounts = 2),
	// total rolling quota used = $20 + $16 + $14 = $50.
	// Safe unit = $16 -> rollingRecommendedTotal = ceil(50/16) = 4, raw = ceil(50/20) = 3.
	// With effectiveAccounts = 2 -> recommendedAdd = 2, rollingAddRaw = 1 -> status = "shortage".
	views := []accountView{
		{ID: "g1", Name: "go-1", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(100, 100, 50, "rate-limited")}, // weekly exhausted -> effective rem = $0, excluded from effectiveAccounts
		{ID: "g2", Name: "go-2", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(80, 40, 20, "ok")},            // rolling rem = $4, weekly rem = $30 -> effective rem = $4
		{ID: "g3", Name: "go-3", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(70, 96, 10, "ok")},            // rolling rem = $6, weekly rem = $2 -> effective rem = $2
	}
	got := e.s.goOverviewAt(cfg, views, now)
	r5 := got.Recent5h
	if r5.Requests != 4 || r5.Success != 4 || r5.PromptTokens != 16000 || r5.OutputTokens != 4000 || r5.CachedTokens != 8000 || r5.CostUSD != 14 {
		t.Fatalf("unexpected recent5h stats: %+v", r5)
	}
	if r5.RollingQuotaUsedUSD != 50 || r5.EffectiveRemainingUSD != 6 {
		t.Fatalf("unexpected quota totals in recent5h: %+v", r5)
	}
	p := got.Prediction
	if p.Status != "shortage" || p.DemandSource != "rolling-quota" || p.Demand5hUSD != 50 || p.HourlyBurnUSD != 10 {
		t.Fatalf("unexpected shortage prediction header: %+v", p)
	}
	if p.CurrentFreshAccounts != 3 || p.EffectiveAccounts != 2 || p.RollingExhausted != 1 || p.WeeklyExhausted != 1 {
		t.Fatalf("unexpected effective account counts: %+v", p)
	}
	if p.RollingRawTotal != 3 || p.RollingRecommendedTotal != 4 || p.RollingAddRaw != 1 || p.RecommendedAdd != 2 {
		t.Fatalf("unexpected account replenishment counts: %+v", p)
	}
	// Effective remaining $6 / $10/hr = 0.6 hours runway.
	if p.RollingRunwayHours == nil || *p.RollingRunwayHours != 0.6 {
		t.Fatalf("unexpected rolling runway: %v", p.RollingRunwayHours)
	}

	// Case 2: Unknown capacity — all schedulable accounts have stale quota; falls back to stats-cost ($14),
	// reports recommended total = ceil(14/16) = 1, but RecommendedAdd = 0 and status = "unknown".
	unknownViews := []accountView{
		{ID: "g1", Name: "go-1", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: false},
		{ID: "g2", Name: "go-2", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: false},
	}
	gotUnk := e.s.goOverviewAt(cfg, unknownViews, now)
	if gotUnk.Prediction.Status != "unknown" || gotUnk.Prediction.DemandSource != "stats-cost" || gotUnk.Prediction.Demand5hUSD != 14 {
		t.Fatalf("unexpected unknown prediction: %+v", gotUnk.Prediction)
	}
	if gotUnk.Prediction.RollingRecommendedTotal != 1 || gotUnk.Prediction.RecommendedAdd != 0 {
		t.Fatalf("unknown capacity should not emit delta add: %+v", gotUnk.Prediction)
	}

	// Case 3: Tight — 2 effective accounts, rolling used = $10 ($5 each -> 25% used),
	// stats-cost had all traffic in the last 1h so 1h-projected 5h demand = $50 -> peak5hRecommendedTotal = 4 -> peak5hRecommendedAdd = 2 -> "tight".
	tightViews := []accountView{
		{ID: "g1", Name: "go-1", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(25, 10, 5, "ok")},
		{ID: "g2", Name: "go-2", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(25, 10, 5, "ok")},
	}
	gotTight := e.s.goOverviewAt(cfg, tightViews, now)
	if gotTight.Prediction.Status != "tight" || gotTight.Prediction.RecommendedAdd != 0 || gotTight.Prediction.Peak5hRecommendedAdd != 2 {
		t.Fatalf("unexpected tight burst prediction: %+v", gotTight.Prediction)
	}

	// Case 4: Idle — fresh accounts with zero rolling usage and zero stats.
	eIdle := newGoGatewayEnv(t)
	idleViews := []accountView{
		{ID: "g1", Name: "go-1", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(0, 0, 0, "ok")},
	}
	gotIdle := eIdle.s.goOverviewAt(eIdle.s.cfg.Get(), idleViews, now)
	if gotIdle.Prediction.Status != "idle" || gotIdle.Prediction.DemandSource != "none" || gotIdle.Prediction.RecommendedAdd != 0 {
		t.Fatalf("unexpected idle prediction: %+v", gotIdle.Prediction)
	}

	// Case 5: Sufficient — 5 fresh accounts, rolling used = $20 (20% total), no stats burst.
	suffViews := make([]accountView, 5)
	for i := range suffViews {
		suffViews[i] = accountView{ID: "g", Name: "go", Provider: config.ProviderOpenCodeGo, Enabled: true, QuotaFresh: true, Quota: mkUsage(20, 10, 5, "ok")}
	}
	gotSuff := eIdle.s.goOverviewAt(eIdle.s.cfg.Get(), suffViews, now)
	if gotSuff.Prediction.Status != "sufficient" || gotSuff.Prediction.RollingRecommendedTotal != 2 || gotSuff.Prediction.RecommendedAdd != 0 {
		t.Fatalf("unexpected sufficient prediction: %+v", gotSuff.Prediction)
	}
}
