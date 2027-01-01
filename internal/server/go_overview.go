package server

import (
	"math"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/pool"
	"account-pool-balancer/internal/stats"
)

const (
	goPlusRollingUSD           = 20.0
	goPlusWeeklyUSD            = 50.0
	goPlusMonthlyUSD           = 100.0
	goPredictTargetUtilization = 0.80
	goWindow5hMinutes          = 300
	goWindow1hMinutes          = 60
	goWindow24hMinutes         = 1440
)

type goWindowBudget struct {
	Key          string  `json:"key"`
	UnitUSD      float64 `json:"unitUsd"`
	TotalUSD     float64 `json:"totalUsd"`
	UsedUSD      float64 `json:"usedUsd"`
	RemainingUSD float64 `json:"remainingUsd"`
	UsedPercent  float64 `json:"usedPercent"`
	Accounts     int     `json:"accounts"`
}

type goBudgetSummary struct {
	Rolling          goWindowBudget `json:"rolling"`
	Weekly           goWindowBudget `json:"weekly"`
	Monthly          goWindowBudget `json:"monthly"`
	FreshAccounts    int            `json:"freshAccounts"`
	UnknownAccounts  int            `json:"unknownAccounts"`
	ExcludedAccounts int            `json:"excludedAccounts"`
}

type goRecent5hUsage struct {
	WindowMinutes            int     `json:"windowMinutes"`
	ActiveMinutes            int     `json:"activeMinutes"`
	Requests                 int64   `json:"requests"`
	Success                  int64   `json:"success"`
	Failed                   int64   `json:"failed"`
	Cancelled                int64   `json:"cancelled"`
	PromptTokens             int64   `json:"promptTokens"`
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CachedTokens             int64   `json:"cachedTokens"`
	CacheWriteTokens         int64   `json:"cacheWriteTokens"`
	InputKnownRequests       int64   `json:"inputKnownRequests"`
	OutputKnownRequests      int64   `json:"outputKnownRequests"`
	CacheKnownRequests       int64   `json:"cacheKnownRequests"`
	CachePromptTokens        int64   `json:"cachePromptTokens"`
	CacheCachedTokens        int64   `json:"cacheCachedTokens"`
	CacheWriteKnownRequests  int64   `json:"cacheWriteKnownRequests"`
	CostUSD                  float64 `json:"costUsd"`
	CostCNY                  float64 `json:"costCny"`
	Last1hRequests           int64   `json:"last1hRequests"`
	Last1hCostUSD            float64 `json:"last1hCostUsd"`
	Last24hRequests          int64   `json:"last24hRequests"`
	Last24hCostUSD           float64 `json:"last24hCostUsd"`
	RollingQuotaUsedUSD      float64 `json:"rollingQuotaUsedUsd"`
	RollingQuotaRemainingUSD float64 `json:"rollingQuotaRemainingUsd"`
	EffectiveRemainingUSD    float64 `json:"effectiveRemainingUsd"`
}

type goReplenishPrediction struct {
	Status                  string   `json:"status"`
	DemandSource            string   `json:"demandSource"`
	TargetUtilization       float64  `json:"targetUtilization"`
	SafeRollingUnitUSD      float64  `json:"safeRollingUnitUsd"`
	Demand5hUSD             float64  `json:"demand5hUsd"`
	HourlyBurnUSD           float64  `json:"hourlyBurnUsd"`
	Projected5hFrom1hUSD    float64  `json:"projected5hFrom1hUsd"`
	CurrentFreshAccounts    int      `json:"currentFreshAccounts"`
	EffectiveAccounts       int      `json:"effectiveAccounts"`
	UnknownAccounts         int      `json:"unknownAccounts"`
	RollingExhausted        int      `json:"rollingExhausted"`
	WeeklyExhausted         int      `json:"weeklyExhausted"`
	MonthlyExhausted        int      `json:"monthlyExhausted"`
	EffectiveRemainingUSD   float64  `json:"effectiveRemainingUsd"`
	RollingRawTotal         int      `json:"rollingRawTotal"`
	RollingRecommendedTotal int      `json:"rollingRecommendedTotal"`
	RollingAddRaw           int      `json:"rollingAddRaw"`
	RecommendedAdd          int      `json:"recommendedAdd"`
	Peak5hRecommendedTotal  int      `json:"peak5hRecommendedTotal"`
	Peak5hRecommendedAdd    int      `json:"peak5hRecommendedAdd"`
	WeeklyDemandUSD         float64  `json:"weeklyDemandUsd"`
	WeeklyRecommendedTotal  int      `json:"weeklyRecommendedTotal"`
	WeeklyRecommendedAdd    int      `json:"weeklyRecommendedAdd"`
	RollingRunwayHours      *float64 `json:"rollingRunwayHours,omitempty"`
	WeeklyRunwayHours       *float64 `json:"weeklyRunwayHours,omitempty"`
	MonthlyRunwayHours      *float64 `json:"monthlyRunwayHours,omitempty"`
}

type goQuotaAccount struct {
	AccountID string         `json:"accountId"`
	Name      string         `json:"name"`
	Fresh     bool           `json:"fresh"`
	UsageAt   time.Time      `json:"usageAt,omitzero"`
	Usage     opencode.Usage `json:"usage,omitempty"`
}
type goOverview struct {
	InFlight          int                   `json:"inFlight"`
	LimitedAccounts   int                   `json:"limitedAccounts"`
	UnlimitedAccounts int                   `json:"unlimitedAccounts"`
	Capacity          int                   `json:"capacity"`
	QuotaFresh        int                   `json:"quotaFresh"`
	QuotaUnknown      int                   `json:"quotaUnknown"`
	QuotaExhausted    int                   `json:"quotaExhausted"`
	PolicyPaused      int                   `json:"policyPaused"`
	Egress            map[string]int        `json:"egress"`
	Bindings          pool.BindingSummary   `json:"bindings"`
	Budget            goBudgetSummary       `json:"budget"`
	Recent5h          goRecent5hUsage       `json:"recent5h"`
	Prediction        goReplenishPrediction `json:"prediction"`
	Quotas            []goQuotaAccount      `json:"quotas"`
}

func goSchedulable(v accountView) bool {
	return v.Enabled && (v.Runtime.State == nil || !v.Runtime.State.HardQuarantined)
}

func goWindowUsedPercent(w opencode.Window, now time.Time) float64 {
	if !w.ResetsAt.IsZero() && !now.Before(w.ResetsAt) {
		return 0
	}
	if w.Status == "rate-limited" {
		return 100
	}
	if math.IsNaN(w.UsedPercent) || math.IsInf(w.UsedPercent, 0) {
		return 0
	}
	return min(max(w.UsedPercent, 0), 100)
}

func addGoWindowBudget(b *goWindowBudget, usage opencode.Usage, now time.Time) {
	w, ok := usage[b.Key]
	if !ok {
		return
	}
	usedPct := goWindowUsedPercent(w, now)
	b.TotalUSD += b.UnitUSD
	b.UsedUSD += b.UnitUSD * usedPct / 100
	b.Accounts++
}

func finalizeGoWindowBudget(b *goWindowBudget) {
	b.TotalUSD = goRound2(b.TotalUSD)
	b.UsedUSD = goRound2(b.UsedUSD)
	b.RemainingUSD = goRound2(b.TotalUSD - b.UsedUSD)
	if b.TotalUSD > 0 {
		b.UsedPercent = math.Round((b.UsedUSD/b.TotalUSD)*1000) / 10
	}
}

func goRound2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

func round1Ptr(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return nil
	}
	r := math.Round(v*10) / 10
	return &r
}

func ceilAccounts(demandUSD, unitUSD float64) int {
	if demandUSD <= 0 || unitUSD <= 0 || math.IsNaN(demandUSD) || math.IsInf(demandUSD, 0) {
		return 0
	}
	// Subtract a tiny epsilon so exact multiples like 16.00/16.00 stay at 1.
	n := math.Ceil(demandUSD/unitUSD - 1e-9)
	if n < 0 {
		return 0
	}
	return int(n)
}

// goAccountEffectiveRemaining returns the spendable USD remaining on one fresh
// Go account (the minimum across its present windows) plus per-window exhaustion flags.
func goAccountEffectiveRemaining(usage opencode.Usage, now time.Time) (remUSD float64, rollingExh, weeklyExh, monthlyExh bool) {
	have := false
	check := func(key string, unit float64) (float64, bool, bool) {
		w, ok := usage[key]
		if !ok {
			return 0, false, false
		}
		usedPct := goWindowUsedPercent(w, now)
		rem := unit * (100 - usedPct) / 100
		if rem < 1e-9 {
			rem = 0
		}
		return rem, rem == 0, true
	}
	if r, exh, ok := check("rolling", goPlusRollingUSD); ok {
		remUSD, have, rollingExh = r, true, exh
	}
	if r, exh, ok := check("weekly", goPlusWeeklyUSD); ok {
		weeklyExh = exh
		if !have || r < remUSD {
			remUSD, have = r, true
		}
	}
	if r, exh, ok := check("monthly", goPlusMonthlyUSD); ok {
		monthlyExh = exh
		if !have || r < remUSD {
			remUSD, have = r, true
		}
	}
	if !have {
		return 0, false, false, false
	}
	return remUSD, rollingExh, weeklyExh, monthlyExh
}

func (s *Server) goOverview(cfg *config.Config, views []accountView) *goOverview {
	return s.goOverviewAt(cfg, views, time.Now())
}

func (s *Server) goOverviewAt(cfg *config.Config, views []accountView, now time.Time) *goOverview {
	out := &goOverview{
		Egress: map[string]int{},
		Budget: goBudgetSummary{
			Rolling: goWindowBudget{Key: "rolling", UnitUSD: goPlusRollingUSD},
			Weekly:  goWindowBudget{Key: "weekly", UnitUSD: goPlusWeeklyUSD},
			Monthly: goWindowBudget{Key: "monthly", UnitUSD: goPlusMonthlyUSD},
		},
		Quotas: []goQuotaAccount{},
	}
	stale := time.Duration(cfg.ForProvider(config.ProviderOpenCodeGo).Quota.StaleSec) * time.Second
	ids := map[string]bool{}
	var effectiveRemaining float64
	var effectiveAccounts, rollingExhausted, weeklyExhausted, monthlyExhausted int
	for _, v := range views {
		if v.Provider != config.ProviderOpenCodeGo {
			continue
		}
		ids[v.ID] = true
		out.InFlight += v.Runtime.Active
		limit := v.MaxConcurrent
		if st := v.Runtime.State; st != nil && st.LearnedConcurrency > 0 && (limit == 0 || st.LearnedConcurrency < limit) {
			limit = st.LearnedConcurrency
		}
		if v.Enabled {
			if limit == 0 {
				out.UnlimitedAccounts++
			} else {
				out.LimitedAccounts++
				out.Capacity += limit
			}
		}
		if v.Egress != nil {
			out.Egress[v.Egress.Status]++
		}
		if st := v.Runtime.State; st != nil && st.RuleID == "opencode-go-policy-refusal" && now.Before(st.CooldownUntil) {
			out.PolicyPaused++
		}
		q := goQuotaAccount{AccountID: v.ID, Name: v.Name, Fresh: v.QuotaFresh}
		if v.Quota != nil && v.Quota.OpenCode != nil {
			q.UsageAt, q.Usage = v.Quota.OpenCode.UsageAt, v.Quota.OpenCode.Usage
			if v.Quota.OpenCode.Exhausted(now, stale) {
				out.QuotaExhausted++
			}
		}
		if q.Fresh {
			out.QuotaFresh++
		} else {
			out.QuotaUnknown++
		}
		if !goSchedulable(v) {
			out.Budget.ExcludedAccounts++
		} else if q.Fresh && len(q.Usage) > 0 {
			out.Budget.FreshAccounts++
			addGoWindowBudget(&out.Budget.Rolling, q.Usage, now)
			addGoWindowBudget(&out.Budget.Weekly, q.Usage, now)
			addGoWindowBudget(&out.Budget.Monthly, q.Usage, now)
			rem, rExh, wExh, mExh := goAccountEffectiveRemaining(q.Usage, now)
			effectiveRemaining += rem
			if rExh {
				rollingExhausted++
			}
			if wExh {
				weeklyExhausted++
			}
			if mExh {
				monthlyExhausted++
			}
			if !wExh && !mExh {
				effectiveAccounts++
			}
		} else {
			out.Budget.UnknownAccounts++
		}
		out.Quotas = append(out.Quotas, q)
	}
	finalizeGoWindowBudget(&out.Budget.Rolling)
	finalizeGoWindowBudget(&out.Budget.Weekly)
	finalizeGoWindowBudget(&out.Budget.Monthly)
	effectiveRemaining = goRound2(effectiveRemaining)

	var win5h, win1h, win24h stats.WindowSummary
	if s.stats != nil {
		win5h = s.stats.WindowForAt(config.ProviderOpenCodeGo, goWindow5hMinutes, now)
		win1h = s.stats.WindowForAt(config.ProviderOpenCodeGo, goWindow1hMinutes, now)
		win24h = s.stats.WindowForAt(config.ProviderOpenCodeGo, goWindow24hMinutes, now)
	}
	b5 := win5h.Bucket
	out.Recent5h = goRecent5hUsage{
		WindowMinutes:            goWindow5hMinutes,
		ActiveMinutes:            win5h.ActiveMinutes,
		Requests:                 b5.Requests,
		Success:                  b5.Success,
		Failed:                   b5.Failed,
		Cancelled:                b5.Cancelled,
		PromptTokens:             b5.Prompt,
		InputTokens:              b5.Input,
		OutputTokens:             b5.Output,
		CachedTokens:             b5.Cached,
		CacheWriteTokens:         b5.CacheWrite,
		InputKnownRequests:       b5.InputKnownRequests,
		OutputKnownRequests:      b5.OutputKnownRequests,
		CacheKnownRequests:       b5.CacheKnownRequests,
		CachePromptTokens:        b5.CachePrompt,
		CacheCachedTokens:        b5.CacheCached,
		CacheWriteKnownRequests:  b5.CacheWriteKnownRequests,
		CostUSD:                  goRound2(b5.CostUSD),
		CostCNY:                  goRound2(b5.CostCNY),
		Last1hRequests:           win1h.Bucket.Requests,
		Last1hCostUSD:            goRound2(win1h.Bucket.CostUSD),
		Last24hRequests:          win24h.Bucket.Requests,
		Last24hCostUSD:           goRound2(win24h.Bucket.CostUSD),
		RollingQuotaUsedUSD:      out.Budget.Rolling.UsedUSD,
		RollingQuotaRemainingUSD: out.Budget.Rolling.RemainingUSD,
		EffectiveRemainingUSD:    effectiveRemaining,
	}

	out.Prediction = buildGoReplenishPrediction(out.Budget, out.Recent5h, effectiveAccounts, rollingExhausted, weeklyExhausted, monthlyExhausted, effectiveRemaining)
	out.Bindings = s.pool.BindingSummaryFor(ids)
	return out
}

func buildGoReplenishPrediction(budget goBudgetSummary, r5 goRecent5hUsage, effectiveAccounts, rollingExh, weeklyExh, monthlyExh int, effectiveRemaining float64) goReplenishPrediction {
	safeRollingUnit := goRound2(goPlusRollingUSD * goPredictTargetUtilization)
	safeWeeklyUnit := goRound2(goPlusWeeklyUSD * goPredictTargetUtilization)
	p := goReplenishPrediction{
		DemandSource:          "none",
		TargetUtilization:     goPredictTargetUtilization,
		SafeRollingUnitUSD:    safeRollingUnit,
		CurrentFreshAccounts:  budget.FreshAccounts,
		EffectiveAccounts:     effectiveAccounts,
		UnknownAccounts:       budget.UnknownAccounts,
		RollingExhausted:      rollingExh,
		WeeklyExhausted:       weeklyExh,
		MonthlyExhausted:      monthlyExh,
		EffectiveRemainingUSD: effectiveRemaining,
	}

	// Prefer upstream /usage 5h rolling quota consumption because it reflects
	// Go's own subscription billing regardless of local price-table coverage.
	// Fall back to the exact 5h stats price-table estimate when /usage is absent or 0.
	if budget.Rolling.Accounts > 0 && budget.Rolling.UsedUSD > 0 {
		p.DemandSource = "rolling-quota"
		p.Demand5hUSD = budget.Rolling.UsedUSD
	} else if r5.CostUSD > 0 {
		p.DemandSource = "stats-cost"
		p.Demand5hUSD = r5.CostUSD
	}

	if p.Demand5hUSD > 0 {
		p.HourlyBurnUSD = goRound2(p.Demand5hUSD / 5.0)
		// Extrapolate the most recent 1h pace to 5h so operators can see bursts early.
		switch p.DemandSource {
		case "stats-cost":
			if r5.Last1hCostUSD > 0 {
				p.Projected5hFrom1hUSD = goRound2(r5.Last1hCostUSD * 5.0)
			}
		case "rolling-quota":
			if r5.CostUSD > 0 && r5.Last1hCostUSD > 0 {
				p.Projected5hFrom1hUSD = goRound2(p.Demand5hUSD * (r5.Last1hCostUSD * 5.0 / r5.CostUSD))
			} else if r5.Requests > 0 && r5.Last1hRequests > 0 {
				p.Projected5hFrom1hUSD = goRound2(p.Demand5hUSD * (float64(r5.Last1hRequests) * 5.0 / float64(r5.Requests)))
			}
		}

		p.RollingRawTotal = ceilAccounts(p.Demand5hUSD, goPlusRollingUSD)
		p.RollingRecommendedTotal = ceilAccounts(p.Demand5hUSD, safeRollingUnit)
		if p.Projected5hFrom1hUSD > 0 {
			p.Peak5hRecommendedTotal = ceilAccounts(p.Projected5hFrom1hUSD, safeRollingUnit)
		}

		p.WeeklyDemandUSD = goRound2((p.Demand5hUSD / 5.0) * 168.0)
		p.WeeklyRecommendedTotal = ceilAccounts(p.WeeklyDemandUSD, safeWeeklyUnit)

		if budget.FreshAccounts > 0 {
			hourly := p.Demand5hUSD / 5.0
			p.RollingRunwayHours = round1Ptr(effectiveRemaining / hourly)
			if budget.Weekly.Accounts > 0 {
				p.WeeklyRunwayHours = round1Ptr(budget.Weekly.RemainingUSD / hourly)
			}
			if budget.Monthly.Accounts > 0 {
				p.MonthlyRunwayHours = round1Ptr(budget.Monthly.RemainingUSD / hourly)
			}
		}
	}

	// Only compute delta replenishment counts when current capacity is known
	// (either fresh quota accounts exist, or there are zero schedulable accounts at all).
	knownCapacity := budget.FreshAccounts > 0 || budget.UnknownAccounts == 0
	if knownCapacity && p.Demand5hUSD > 0 {
		p.RollingAddRaw = max(0, p.RollingRawTotal-effectiveAccounts)
		p.RecommendedAdd = max(0, p.RollingRecommendedTotal-effectiveAccounts)
		p.Peak5hRecommendedAdd = max(0, p.Peak5hRecommendedTotal-effectiveAccounts)
		p.WeeklyRecommendedAdd = max(0, p.WeeklyRecommendedTotal-effectiveAccounts)
	}

	switch {
	case !knownCapacity:
		p.Status = "unknown"
	case p.Demand5hUSD <= 0:
		p.Status = "idle"
	case p.RollingAddRaw > 0 || effectiveAccounts == 0 || (budget.Rolling.Accounts > 0 && budget.Rolling.UsedPercent >= 90):
		p.Status = "shortage"
	case p.RecommendedAdd > 0 || p.Peak5hRecommendedAdd > 0 || (budget.Rolling.Accounts > 0 && budget.Rolling.UsedPercent >= 75):
		p.Status = "tight"
	default:
		p.Status = "sufficient"
	}
	return p
}
