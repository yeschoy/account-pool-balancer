package quota

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
)

// Mistral base_model_id describes a model's ancestry. In particular a
// fine-tuned model must never be silently replaced with its base model.
func FetchMistralCatalog(ctx context.Context, hc *http.Client, base, key, seed string) (*Catalog, error) {
	cat, err := FetchCatalogFull(ctx, opencode.NoRedirect(hc), base, key, seed)
	if err != nil {
		return nil, err
	}
	for id, m := range cat.Models {
		m.Base = ""
		cat.Models[id] = m
	}
	return cat, nil
}

// MistralState records the budget this key's gateway traffic actually spends
// and, separately, the Vibe budget the official products spend. Identity
// details returned by whoami are never kept.
type MistralState struct {
	Source string `json:"source"`
	// Org is whoami's customer_id: the billing workspace behind the key. Two
	// keys of one workspace report the same value and spend the same
	// api_budget/vibe_budget, so callers may deduplicate on it. It is an
	// organization identifier, not a key secret.
	Org     string `json:"org,omitempty"`
	KeyType string `json:"keyType,omitempty"`
	Plan    string `json:"plan,omitempty"`
	// Budget is the pool's usable balance: api_budget's reset window, for
	// CHAT (Vibe) and API keys alike. Mistral charges usage made by a
	// third-party tool or gateway calling /v1/chat/completions to api_budget
	// whether the key is a Vibe or a Studio key, so vibe_budget is left 0%
	// while this one empties. Only this budget ranks candidates, feeds pace
	// and reaches the overview total.
	Budget *MistralBudget `json:"budget,omitempty"`
	// VibeBudget is the same reset window read from vibe_budget. It is shown
	// so the workspace's two allowances are both visible, but the official
	// product budget pays for Vibe CLI/Web usage only and is never spent by
	// this pool: it never ranks an account, never feeds pace and never joins
	// a total. Its absence is normal (a workspace with no Vibe plan).
	VibeBudget   *MistralBudget       `json:"vibeBudget,omitempty"`
	Subscription *MistralSubscription `json:"subscription,omitempty"`
	At           time.Time            `json:"at,omitzero"`
	CheckedAt    time.Time            `json:"checkedAt,omitzero"`
	Error        string               `json:"error,omitempty"`
	Failures     int                  `json:"failures,omitempty"`
	// ReusedFromWorkspace records that the most recent read for this key was
	// answered from the shared workspace record instead of by spending the
	// three upstream requests. CheckedAt then belongs to the key that actually
	// read, so it can precede a manual refresh and must not be read as a
	// timeout. In memory only: after a restart the next read establishes it.
	ReusedFromWorkspace bool `json:"-"`
	// ReusedAt is when the reuse happened, i.e. when the workspace read was
	// adopted. It is newer than CheckedAt and proves the refresh did run.
	ReusedAt time.Time `json:"-"`
}

type MistralBudget struct {
	Total       float64   `json:"total"`
	UsedPercent float64   `json:"usedPercent"`
	Remaining   float64   `json:"remaining"` // estimate derived from the percentage
	Currency    string    `json:"currency"`
	ResetsAt    time.Time `json:"resetsAt"`
	PAYG        *bool     `json:"payg,omitempty"`
}

// Subscription describes the organization's billing plan, which can differ
// from whoami's access plan for this specific API key (e.g. Free versus EDU).
// Its optional read must not invalidate a successfully measured budget.
type MistralSubscription struct {
	Plan      string    `json:"plan,omitempty"`
	PAYG      *bool     `json:"payg,omitempty"`
	VibePAYG  *bool     `json:"vibePayg,omitempty"`
	At        time.Time `json:"at,omitzero"`
	CheckedAt time.Time `json:"checkedAt,omitzero"`
	Error     string    `json:"error,omitempty"`
}

func (m *MistralState) clone() *MistralState {
	if m == nil {
		return nil
	}
	c := *m
	if m.Subscription != nil {
		v := *m.Subscription
		c.Subscription = &v
		if v.PAYG != nil {
			b := *v.PAYG
			c.Subscription.PAYG = &b
		}
		if v.VibePAYG != nil {
			b := *v.VibePAYG
			c.Subscription.VibePAYG = &b
		}
	}
	if m.Budget != nil {
		b := *m.Budget
		c.Budget = &b
		if b.PAYG != nil {
			v := *b.PAYG
			b.PAYG = &v
		}
	}
	if m.VibeBudget != nil {
		b := *m.VibeBudget
		c.VibeBudget = &b
		if b.PAYG != nil {
			v := *b.PAYG
			b.PAYG = &v
		}
	}
	return &c
}

// UsableBudget is the allowance this pool's traffic actually draws on, given
// the key type the workspace reported and whether the pool sends the Vibe
// client marker (the plan-key mode).
//
// A Vibe (CHAT) key with that marker on is billed to vibe_budget — measured
// 2026-11-28: a CHAT key whose api_budget was 100% spent returned 200 and moved
// vibe_budget by 5e-6% while api_budget stayed put. So for those keys api_budget
// says nothing about what is left, and ranking or totalling it would make a
// usable account look empty.
//
// It returns nil when neither window is a usable reading, which callers must
// surface as unknown rather than as zero: an unread or stale key is not a
// spent one.
func (m *MistralState) UsableBudget(planKeyForVibe bool) *MistralBudget {
	if m == nil {
		return nil
	}
	api, vibe := m.Budget, m.VibeBudget
	if planKeyForVibe && m.KeyType == "CHAT" && vibe != nil && vibe.Currency != "" && vibe.Total > 0 {
		return vibe
	}
	if api != nil && api.Currency != "" && api.Total > 0 {
		return api
	}
	return nil
}

// UsableBudgetKind names the window UsableBudget picked, so a view can say
// which allowance its number describes instead of implying api_budget.
func (m *MistralState) UsableBudgetKind(planKeyForVibe bool) string {
	b := m.UsableBudget(planKeyForVibe)
	switch {
	case b == nil:
		return ""
	case planKeyForVibe && m.KeyType == "CHAT" && b == m.VibeBudget:
		return "vibe"
	default:
		return "api"
	}
}

// ApiBudgetReset is when the workspace's api_budget resets, or the zero time
// when no usable read holds one. It is the deadline a
// billing_api_budget_exhausted (402/2303) refusal lasts until.
func (s *MistralState) ApiBudgetReset() time.Time {
	if s == nil || s.Budget == nil {
		return time.Time{}
	}
	return s.Budget.ResetsAt
}

func (s *Snapshot) FreshMistral(now time.Time, stale time.Duration) bool {
	return s != nil && s.Mistral != nil && s.Mistral.Error == "" && s.Mistral.Budget != nil &&
		!s.Mistral.At.IsZero() && now.Sub(s.Mistral.At) < stale && now.Before(s.Mistral.Budget.ResetsAt)
}

func FetchMistralBudget(ctx context.Context, hc *http.Client, base, key, seed string) (*MistralState, error) {
	base = strings.TrimRight(base, "/")
	whoBase := strings.TrimSuffix(base, "/v1")
	if base == config.DefaultMistral().BaseURL {
		whoBase = "https://console.mistral.ai"
	}
	client := &Client{Base: whoBase, HTTP: opencode.NoRedirect(hc)}
	var who struct {
		Type     string `json:"plan_type"`
		Plan     string `json:"plan_name"`
		Customer string `json:"customer_id"`
	}
	if err := client.get(ctx, key, "/api/vibe/whoami", "", seed, &who); err != nil {
		return nil, fmt.Errorf("Mistral 账号类型读取失败: %w", err)
	}
	kind := strings.ToUpper(strings.TrimSpace(who.Type))
	if kind != "API" && kind != "CHAT" {
		return nil, errors.New("Mistral Key 类型未知，不能选择套餐预算")
	}
	client.Base = base
	// /billing/budget and /billing/subscription are independent reads on the
	// same base URL; run them concurrently to save one round trip per refresh.
	subCtx, subCancel := context.WithCancel(ctx)
	subCh := make(chan *MistralSubscription, 1)
	subClient := *client
	go func() {
		subCh <- fetchMistralSubscription(subCtx, &subClient, key, seed)
	}()
	var budgets struct {
		API  *mistralBudgetWindow `json:"api_budget"`
		Vibe *mistralBudgetWindow `json:"vibe_budget"`
	}
	if err := client.get(ctx, key, "/billing/budget", "", seed, &budgets); err != nil {
		subCancel()
		<-subCh
		return nil, fmt.Errorf("Mistral 套餐读取失败: %w", err)
	}
	// Both key types are billed from api_budget for traffic that comes from a
	// third party or gateway calling /v1/chat/completions; vibe_budget only
	// covers the official Vibe products. So the pool's balance is always
	// api_budget, and using vibe_budget for a CHAT key showed an allowance this
	// pool never spends.
	api, err := mistralReadBudget(budgets.API)
	if err != nil {
		subCancel()
		<-subCh
		return nil, err
	}
	// vibe_budget is display-only. A missing or invalid one must not fail the
	// read: a workspace without a Vibe plan is the normal case.
	vibe, _ := mistralReadBudget(budgets.Vibe)
	sub := <-subCh
	subCancel()
	return &MistralState{Org: mistralOrgID(who.Customer), KeyType: kind, Plan: mistralPlanName(who.Plan), Subscription: sub, Budget: api, VibeBudget: vibe}, nil
}

// mistralBudgetWindow is one of /v1/billing/budget's reset windows
// (api_budget, vibe_budget).
type mistralBudgetWindow struct {
	Total    *float64  `json:"initial_budget"`
	Used     *float64  `json:"usage_percentage"`
	Currency string    `json:"currency"`
	Reset    time.Time `json:"reset_at"`
	PAYG     *bool     `json:"payg_enabled"`
}

// mistralReadBudget validates one reset window. total/used must be present,
// finite and non-negative, the currency a three-letter code, and the reset
// time in the future: an expired window says nothing about what is left now,
// and a missing field is unknown rather than zero.
func mistralReadBudget(b *mistralBudgetWindow) (*MistralBudget, error) {
	if b == nil || b.Total == nil || b.Used == nil || math.IsNaN(*b.Total) || math.IsInf(*b.Total, 0) ||
		math.IsNaN(*b.Used) || math.IsInf(*b.Used, 0) || *b.Total < 0 || *b.Used < 0 {
		return nil, errors.New("Mistral 套餐额度字段缺失或无效")
	}
	if len(b.Currency) != 3 || strings.IndexFunc(b.Currency, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
		return nil, errors.New("Mistral 套餐币种未知")
	}
	if b.Reset.IsZero() || !b.Reset.After(time.Now()) {
		return nil, errors.New("Mistral 套餐重置时间未知或已过期")
	}
	return &MistralBudget{
		Total: *b.Total, UsedPercent: *b.Used, Remaining: *b.Total * math.Max(0, 1-*b.Used/100),
		Currency: b.Currency, ResetsAt: b.Reset, PAYG: b.PAYG,
	}, nil
}

// mistralOrgID keeps whoami's customer_id only in a shape that is safe to
// store and compare. An unexpected value is dropped rather than approximated:
// a wrong organization would merge two budgets or split one.
func mistralOrgID(value string) string {
	value = strings.TrimSpace(value)
	if len(value) < 8 || len(value) > 64 {
		return ""
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return ""
		}
	}
	return value
}

func mistralPlanName(value string) string {
	value = strings.TrimSpace(value)
	switch strings.ToUpper(value) {
	case "FREE":
		return "Free"
	case "INDIVIDUAL":
		return "Pro"
	case "EDU":
		return "Student"
	case "TEAM":
		return "Team"
	case "ENTERPRISE":
		return "Enterprise"
	}
	if len(value) <= 64 && strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) < 0 {
		return value
	}
	return ""
}

func fetchMistralSubscription(ctx context.Context, client *Client, key, seed string) *MistralSubscription {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s := &MistralSubscription{CheckedAt: time.Now()}
	var reply struct {
		Plan     string `json:"plan_name"`
		PAYG     *bool  `json:"payg_enabled"`
		VibePAYG *bool  `json:"vibe_payg_enabled"`
	}
	if err := client.get(ctx, key, "/billing/subscription", "", seed, &reply); err != nil {
		s.Error = "Mistral 订阅信息读取失败: " + err.Error()
		return s
	}
	if s.Plan = mistralPlanName(reply.Plan); s.Plan == "" {
		s.Error = "Mistral 订阅名称缺失或无效"
		return s
	}
	s.PAYG, s.VibePAYG, s.At = reply.PAYG, reply.VibePAYG, time.Now()
	return s
}

func (p *Poller) fetchMistral(ctx context.Context, cfg *config.Config, a config.Account, force bool) error {
	cfg = cfg.ForProvider(a.Provider)
	catalogErr := p.fetchCatalogOnlyForce(ctx, cfg, a, force)
	source := ResponseBindingSource(cfg, a)
	// Take the snapshot under the lock, as the catalogue read does: p.Get on
	// an account that has never been stored returns nil and used to be read as
	// "source changed", so a brand-new account could never record a budget.
	p.mu.Lock()
	s := p.snaps[a.ID].clone()
	p.mu.Unlock()
	if s == nil {
		s = &Snapshot{CatalogSource: source}
	}
	if s.CatalogSource != source {
		return errors.New("Mistral 账号来源已变化，请重新刷新")
	}
	now := time.Now()
	interval := time.Duration(cfg.Quota.IntervalSec) * time.Second
	schedule := func(next time.Time) time.Time {
		if catalogErr != nil {
			if retry := now.Add(backoff(max(s.Failures, 1))); retry.Before(next) {
				next = retry
			}
		} else if every := cfg.MistralFor(a.Provider).ModelInterval(); every > 0 && !s.CatalogAt.IsZero() {
			if due := s.CatalogAt.Add(time.Duration(every) * time.Second); due.Before(next) {
				next = due
			}
		}
		return next
	}
	retryInterval := interval
	if s.Mistral != nil && s.Mistral.Error != "" {
		retryInterval = backoff(s.Mistral.Failures)
	}
	if !force && s.Mistral != nil && s.Mistral.Source == source && now.Sub(s.Mistral.CheckedAt) < retryInterval {
		s.NextAt = schedule(s.Mistral.CheckedAt.Add(retryInterval))
		p.store(a.ID, s)
		return catalogErr
	}
	// A manual refresh asks the same question of the same workspace, so a key
	// that already holds a read as new as the workspace record is answered
	// from it rather than by spending the three requests again. The value is
	// never older than what this key already had.
	if s.Mistral != nil && s.Mistral.Source == source {
		if adopted, ok := p.adoptFreshWorkspace(a.ID, cfg, source, s.Mistral, now); ok {
			s.Mistral = adopted
			s.NextAt = schedule(now.Add(interval))
			if catalogErr == nil {
				s.LastError, s.Failures, s.LastOKAt = "", 0, now
			}
			p.store(a.ID, s)
			return catalogErr
		}
	}
	m, err := p.mistralBudgetFor(ctx, cfg, a, source)
	if err != nil {
		if s.Mistral == nil {
			s.Mistral = &MistralState{Source: source}
		}
		s.Mistral.CheckedAt, s.Mistral.Error = now, err.Error()
		// A failed read is this key's own attempt, not an adopted result.
		s.Mistral.ReusedFromWorkspace, s.Mistral.ReusedAt = false, time.Time{}
		s.LastError, s.LastErrorAt = err.Error(), now
		s.Mistral.Failures++
		s.Failures = max(s.Failures, s.Mistral.Failures)
		s.NextAt = schedule(now.Add(backoff(s.Mistral.Failures)))
	} else {
		if m.Subscription != nil && m.Subscription.Error != "" && s.Mistral != nil && s.Mistral.Subscription != nil {
			previous := s.Mistral.clone().Subscription
			previous.CheckedAt, previous.Error = m.Subscription.CheckedAt, m.Subscription.Error
			m.Subscription = previous
		}
		if m.ReusedFromWorkspace && !m.At.IsZero() {
			m.Source, m.CheckedAt = source, m.At
		} else {
			m.Source, m.At, m.CheckedAt = source, now, now
		}
		s.Mistral = m
		// The next round for this account is one full interval away. It may
		// still be decided by the shared workspace read before then, which is
		// cheaper and can only refresh a stale value, never reuse an older one.
		s.NextAt = schedule(now.Add(interval))
		if catalogErr == nil {
			s.LastError, s.Failures, s.LastOKAt = "", 0, now
		}
	}
	// Billing permission failures do not invalidate an otherwise working API key.
	p.store(a.ID, s)
	return errors.Join(catalogErr, err)
}
