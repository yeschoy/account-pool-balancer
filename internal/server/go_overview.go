package server

import (
	"math"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/pool"
)

const (
	goPlusRollingUSD = 20.0
	goPlusWeeklyUSD  = 50.0
	goPlusMonthlyUSD = 100.0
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

type goQuotaAccount struct {
	AccountID string         `json:"accountId"`
	Name      string         `json:"name"`
	Fresh     bool           `json:"fresh"`
	UsageAt   time.Time      `json:"usageAt,omitzero"`
	Usage     opencode.Usage `json:"usage,omitempty"`
}
type goOverview struct {
	InFlight          int                 `json:"inFlight"`
	LimitedAccounts   int                 `json:"limitedAccounts"`
	UnlimitedAccounts int                 `json:"unlimitedAccounts"`
	Capacity          int                 `json:"capacity"`
	QuotaFresh        int                 `json:"quotaFresh"`
	QuotaUnknown      int                 `json:"quotaUnknown"`
	QuotaExhausted    int                 `json:"quotaExhausted"`
	PolicyPaused      int                 `json:"policyPaused"`
	Egress            map[string]int      `json:"egress"`
	Bindings          pool.BindingSummary `json:"bindings"`
	Budget            goBudgetSummary     `json:"budget"`
	Quotas            []goQuotaAccount    `json:"quotas"`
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
	b.TotalUSD = math.Round(b.TotalUSD*100) / 100
	b.UsedUSD = math.Round(b.UsedUSD*100) / 100
	b.RemainingUSD = math.Round((b.TotalUSD-b.UsedUSD)*100) / 100
	if b.TotalUSD > 0 {
		b.UsedPercent = math.Round((b.UsedUSD/b.TotalUSD)*1000) / 10
	}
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
		} else {
			out.Budget.UnknownAccounts++
		}
		out.Quotas = append(out.Quotas, q)
	}
	finalizeGoWindowBudget(&out.Budget.Rolling)
	finalizeGoWindowBudget(&out.Budget.Weekly)
	finalizeGoWindowBudget(&out.Budget.Monthly)
	out.Bindings = s.pool.BindingSummaryFor(ids)
	return out
}
