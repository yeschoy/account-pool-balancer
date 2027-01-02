// Package pool is the runtime side of the account pool: which accounts can
// serve now, session bindings, the concurrency/RPM leases and the per-account
// states the error rules set. Everything that decides and reserves happens
// under one mutex with no I/O in between, so selection, admission, counting
// and binding are atomic within the process.
package pool

import (
	"container/list"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"
	"sync"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/quota"
	"account-pool-balancer/internal/routes"
)

// AccountState is set by error rules and cleared by the admin or by time.
type AccountState struct {
	CooldownUntil   time.Time              `json:"cooldownUntil,omitzero"`
	HardQuarantined bool                   `json:"hardQuarantined,omitempty"`
	StatusCode      int                    `json:"statusCode,omitempty"`
	Reason          string                 `json:"reason,omitempty"`
	RuleID          string                 `json:"ruleId,omitempty"`
	UpdatedAt       time.Time              `json:"updatedAt,omitzero"`
	Models          map[string]*ModelState `json:"models,omitempty"`
	// LearnedConcurrency / LearnedRPM are the membership limits the gateway
	// named in a tier_limit_exceeded refusal ("concurrency limit exceeded
	// 6/5"); they cap the account's own maxConcurrent / maxRpm until an
	// admin recovers the account.
	LearnedConcurrency int `json:"learnedConcurrency,omitempty"`
	LearnedRPM         int `json:"learnedRpm,omitempty"`
	// Classes are cooldowns of a whole funding class on the account
	// ("package": every 套餐模型), set when money ran out for one of them.
	Classes map[string]*ModelState `json:"classes,omitempty"`
	// Strikes count consecutive escalating cooldowns per key (plan,
	// package, model:<id>); a success clears them.
	Strikes map[string]int `json:"strikes,omitempty"`
}

// clone deep-copies a state for readers outside the lock.
func (st *AccountState) clone() *AccountState {
	cp := *st
	cp.Models = make(map[string]*ModelState, len(st.Models))
	for m, ms := range st.Models {
		c := *ms
		cp.Models[m] = &c
	}
	cp.Classes = make(map[string]*ModelState, len(st.Classes))
	for k, ms := range st.Classes {
		c := *ms
		cp.Classes[k] = &c
	}
	cp.Strikes = make(map[string]int, len(st.Strikes))
	for k, n := range st.Strikes {
		cp.Strikes[k] = n
	}
	return &cp
}

type ModelState struct {
	CooldownUntil time.Time `json:"cooldownUntil"`
	StatusCode    int       `json:"statusCode,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	RuleID        string    `json:"ruleId,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type Counter struct {
	Count          int64           `json:"count"`
	LastSelected   int64           `json:"lastSelected"`
	RecentRequests []RequestMinute `json:"recentRequests,omitempty"`
	pending        int             // unsent leases, never persisted
}

type Counters struct {
	Version  int                 `json:"version"`
	Sequence int64               `json:"sequence"`
	Accounts map[string]*Counter `json:"accounts"`
}

type rpmWindow struct {
	stamps       []time.Time
	reservations int
}

func (w *rpmWindow) prune(now time.Time) {
	cut := 0
	for cut < len(w.stamps) && now.Sub(w.stamps[cut]) >= time.Minute {
		cut++
	}
	if cut > 0 {
		w.stamps = append(w.stamps[:0], w.stamps[cut:]...)
	}
}

type binding struct {
	key        string
	accountID  string
	explicit   bool
	expiresAt  time.Time
	confirmed  bool
	generation uint64
	owner      string
	// source is set only for persisted OpenCode Responses bindings.
	source        string
	session       string // opaque gateway session, never a raw client identifier
	cache         bool   // model-scoped preference, not a conversation/response chain
	cacheSource   string
	mistral       bool   // ordinary persisted preference, not a strict response owner
	clientKeyID   string // Mistral downstream owner; source also pins its credential
	mistralPool   bool   // independent budget even before persistence confirmation
	vipPool       bool   // a mistralPool binding of the VIP pool, budgeted separately
	goPool        bool   // independent budget for OpenCode Go sessions, responses and cache hints
	tcmaasPool    bool   // independent budget for TencentCloud MaaS sessions, responses and cache hints
	budgetElement *list.Element
	expiryIndex   int
}

type healthSlot struct {
	minute     int64
	succ, degr int32
}

// HealthRing is 24h of per-minute success/degrade samples.
type HealthRing [1440]healthSlot

type decay struct {
	v  float64
	at time.Time
}

func (d *decay) value(now time.Time) float64 {
	if d == nil || d.at.IsZero() {
		return 0
	}
	return d.v * math.Pow(0.5, now.Sub(d.at).Hours())
}

// MinHealthSamples: fewer samples than this read as unknown health.
const MinHealthSamples = 20

const maxBindings = 4096

type Pool struct {
	mu              sync.Mutex
	states          map[string]*AccountState
	active          map[string]int
	rpm             map[string]*rpmWindow
	bindings        map[string]*list.Element
	lru             *list.List
	sharedLRU       *list.List
	mistralLRU      *list.List
	mistralCapacity int
	vipLRU          *list.List
	vipCapacity     int
	goLRU           *list.List
	goCapacity      int
	tcmaasLRU       *list.List
	tcmaasCapacity  int
	bindingConfig   *config.Config // latest publication; also tracks account group moves
	bindingCounts   map[string]int
	cacheBindings   int
	expiry          bindingExpiry
	healthCache     map[string]healthTotal
	waiters         map[string]*groupWaiters
	gen             uint64
	counters        Counters
	health          map[string]*HealthRing
	healthMask      map[string]*[23]uint64
	tokens          map[string]*decay
	changed         chan struct{}
	classes         map[string]classEntry
	cursor          int64
	scratchCands    []candidate
	scratchSeats    []routes.Seat
	quota           func(id string) *quota.Snapshot // read-only: may be the poller's own snapshot
	now             func() time.Time
	dirty           bool // states changed since the last export
	samplesDirty    bool // health samples changed since the last export
	cntDirty        bool
	OnRefresh       func(accountID string) // a rule asked to read quota again
}

func New(quotaFn func(string) *quota.Snapshot) *Pool {
	if quotaFn == nil {
		quotaFn = func(string) *quota.Snapshot { return nil }
	}
	return &Pool{
		states: map[string]*AccountState{}, active: map[string]int{}, rpm: map[string]*rpmWindow{},
		bindings: map[string]*list.Element{}, lru: list.New(), sharedLRU: list.New(), mistralLRU: list.New(), vipLRU: list.New(), goLRU: list.New(), goCapacity: config.DefaultOpenCodeGoBindingCapacity, tcmaasLRU: list.New(), tcmaasCapacity: config.DefaultTencentCloudMaaSBindingCapacity, bindingCounts: map[string]int{}, healthCache: map[string]healthTotal{}, waiters: map[string]*groupWaiters{},
		counters: Counters{Version: 1, Accounts: map[string]*Counter{}},
		health:   map[string]*HealthRing{}, healthMask: map[string]*[23]uint64{}, tokens: map[string]*decay{},
		changed: make(chan struct{}), quota: quotaFn, now: time.Now, classes: map[string]classEntry{},
	}
}

// SetClock replaces time.Now (tests).
func (p *Pool) SetClock(now func() time.Time) { p.now = now }

func (p *Pool) broadcastLocked() {
	for group := range p.waiters {
		p.notifyGroupLocked(group)
	}
	close(p.changed)
	p.changed = make(chan struct{})
}

// ---- errors returned by Acquire ----

// UnavailableError: no account of the group can serve (503).
type UnavailableError struct {
	Reason  string         // no-accounts | all-unavailable | health-filter
	Details map[string]int // why each excluded account was excluded
	// RetryAfter is set when every account is only cooling down (for this
	// model): the soonest one is back then, so the caller can answer 429.
	RetryAfter time.Duration
}

func (e *UnavailableError) Error() string { return "no available account: " + e.Reason }

// CapacityError: accounts exist but are all at their concurrency/RPM limit (429).
type CapacityError struct {
	BlockedBy  string // concurrency | rpm | mixed | binding
	RetryAfter time.Duration
	accountID  string // bound account being waited on (internal, for targeted wakeup)
}

func (e *CapacityError) Error() string { return "all accounts busy: " + e.BlockedBy }

// ---- selection ----

// BindingError means a stateful chain cannot safely be replayed elsewhere.
type BindingError struct{ Reason string }

func (e *BindingError) Error() string { return "stateful binding " + e.Reason }

type Request struct {
	// PinnedAccountID is set only after server-side owner-token validation.
	// It never bypasses group/eligibility/health/concurrency/RPM admission.
	PinnedAccountID string
	// RequireBinding forbids choosing a fresh account for server-side state.
	RequireBinding bool
	// PreserveBinding disallows temporary overflow when the bound account is busy.
	PreserveBinding bool
	Group           string
	Model           string
	RequestID       string
	// Affinity is the session fingerprint; "" when the request has none.
	Affinity      string
	CacheAffinity string // optional secondary preference; never overrides a session
	ClientKeyID   string // used only for ordinary Mistral binding persistence
	Explicit      bool
	Excluded      map[string]bool
	Wait          time.Duration
	MaxWaiters    int // 0: legacy caller has no additional queue-length cap
	// MaxBoundSessions (>0) moves accounts already holding this many bound
	// sessions behind the others when a new session is placed; when every
	// candidate is full the original order is kept, so it never refuses.
	MaxBoundSessions int
	// Deprioritized accounts go behind the others for a new session. The map
	// is shared and read-only.
	Deprioritized map[string]bool
}

type Decision struct {
	AccountID     string   `json:"accountId"`
	Reason        string   `json:"reason"`
	BindingResult string   `json:"bindingResult"`
	CacheResult   string   `json:"cacheAffinityResult,omitempty"`
	Overflow      bool     `json:"overflow"`
	Candidates    int      `json:"candidates"`
	Order         []string `json:"order,omitempty"`
}

type Lease struct {
	p            *Pool
	Account      config.Account
	Decision     Decision
	bindKey      string
	bindGen      uint64
	provisional  bool
	bindingOwner bool // only the creator may remove an unconfirmed preference
	permit       bool // an RPM permit reserved and not committed yet
	counter      *Counter
	sent         bool
	released     bool
}

// stateLocked returns the account's state, clearing expired cooldowns.
func (p *Pool) stateLocked(id string, now time.Time) *AccountState {
	st := p.states[id]
	if st == nil {
		return nil
	}
	if !st.CooldownUntil.IsZero() && !now.Before(st.CooldownUntil) {
		st.CooldownUntil = time.Time{}
		p.dirty = true
	}
	for m, ms := range st.Models {
		if !now.Before(ms.CooldownUntil) {
			delete(st.Models, m)
			p.dirty = true
		}
	}
	for c, ms := range st.Classes {
		if !now.Before(ms.CooldownUntil) {
			delete(st.Classes, c)
			p.dirty = true
		}
	}
	return st
}

type classEntry struct {
	class string
	at    time.Time
}

// classLocked says how model is paid for: "plan" (Design Plan model),
// "package" (套餐模型) or "unknown". Preflight on any account with a control
// key decides; else the built-in Design Plan list, a model only listed by
// some key's catalogue then being a 套餐模型.
func (p *Pool) classLocked(cfg *config.Config, model string, now time.Time) string {
	if model == "" {
		return "unknown"
	}
	if e, ok := p.classes[model]; ok && now.Sub(e.at) < time.Minute {
		return e.class
	}
	class := "unknown"
	inCatalog := false
	for _, a := range cfg.Accounts {
		if config.IsOpenCode(a.Provider) || a.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(a.Provider) || config.NativeGateway(a.Provider) {
			continue
		} // Independent catalogs must not teach OpenDesign funding classes
		snap := p.quota(a.ID)
		if c := snap.ModelClass(model); c != "unknown" {
			class = c
			break
		}
		if snap != nil && snap.Catalog[model] {
			inCatalog = true
		}
	}
	if class == "unknown" {
		switch {
		case quota.DefaultDesignPlanModels[model]:
			class = "plan"
		case inCatalog:
			class = "package"
		}
	}
	if len(p.classes) > 500 {
		p.classes = map[string]classEntry{}
	}
	p.classes[model] = classEntry{class, now}
	return class
}

// Class is classLocked for callers outside the pool.
func (p *Pool) Class(cfg *config.Config, model string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.classLocked(cfg, model, p.now())
}

// Strike counts one more consecutive escalating hit on key and returns it.
func (p *Pool) Strike(id, key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[id]
	if st == nil {
		st = &AccountState{}
		p.states[id] = st
	}
	if st.Strikes == nil {
		st.Strikes = map[string]int{}
	}
	st.Strikes[key]++
	p.dirty = true
	return st.Strikes[key]
}

// Succeeded clears the strikes a success on model disproves.
func (p *Pool) Succeeded(cfg *config.Config, id, model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.succeededLocked(cfg, id, model, p.now())
}

func (p *Pool) succeededLocked(cfg *config.Config, id, model string, now time.Time) {
	st := p.states[id]
	if st == nil || len(st.Strikes) == 0 {
		return
	}
	if a, ok := cfg.Account(id); ok && (config.IsOpenCode(a.Provider) || config.IsMistralFamily(a.Provider) || config.NativeGateway(a.Provider)) {
		delete(st.Strikes, "account")
	}
	delete(st.Strikes, "plan")
	delete(st.Strikes, "model:"+model)
	delete(st.Strikes, p.classLocked(cfg, model, now))
	p.dirty = true
}

// ClassCooldown cools a whole funding class on the account.
func (p *Pool) ClassCooldown(id, class string, until time.Time, status int, reason, ruleID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[id]
	if st == nil {
		st = &AccountState{}
		p.states[id] = st
	}
	if st.Classes == nil {
		st.Classes = map[string]*ModelState{}
	}
	if cur := st.Classes[class]; cur == nil || until.After(cur.CooldownUntil) {
		st.Classes[class] = &ModelState{CooldownUntil: until, StatusCode: status, Reason: reason, RuleID: ruleID, UpdatedAt: p.now()}
	}
	p.dirty = true
}

// Unavailability says why a can't be scheduled for model, "" when it can.
func (p *Pool) unavailableLocked(cfg *config.Config, a config.Account, model string, now time.Time) string {
	why, _, _ := p.unavailableWithSnapLocked(cfg, a, model, now)
	return why
}

func (p *Pool) unavailableWithSnapLocked(cfg *config.Config, a config.Account, model string, now time.Time) (string, *quota.Snapshot, string) {
	if !cfg.PoolEnabled(a.Provider) {
		return "provider-disabled", nil, ""
	}
	if !a.Enabled {
		return "disabled", nil, ""
	}
	if a.RuntimeKey == "" {
		return "no-key", nil, ""
	}
	if a.Provider == config.ProviderTencentCloudMaaS {
		// TokenHub runs without local pool gating (no cooldown, quarantine,
		// catalog, or quota rejection).
		return "", nil, ""
	}
	var ocSnap *quota.Snapshot
	if config.IsOpenCode(a.Provider) {
		if !cfg.OpenCode.Enabled {
			return "provider-disabled", nil, ""
		}
		// Check explicit ban / hard quarantine before catalog or quota gating so
		// a banned account is never masked as catalog-pending or quota-exhausted.
		if st := p.stateLocked(a.ID, now); st != nil && st.HardQuarantined {
			if st.RuleID == opencode.BanRuleID {
				return "banned", nil, ""
			}
			return "quarantined", nil, ""
		}
		ocSnap = p.quota(a.ID)
		if ocSnap != nil && ocSnap.OpenCode != nil && ocSnap.OpenCode.Source == quota.OpenCodeSource(cfg, a) && ocSnap.OpenCode.Banned {
			return "banned", nil, ""
		}
		if ocSnap == nil || ocSnap.OpenCode == nil || ocSnap.OpenCode.Source != quota.OpenCodeSource(cfg, a) || ocSnap.CatalogAt.IsZero() || now.Sub(ocSnap.CatalogAt) >= 24*time.Hour {
			return "catalog-pending", nil, ""
		}
		if model != "" && !ocSnap.Catalog[model] {
			return "not-entitled", nil, ""
		}
		if ocSnap.OpenCode.Exhausted(now, time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec)*time.Second) {
			return "quota-exhausted", nil, ""
		}
	}
	if a.Provider == config.ProviderTokenHarbor {
		snap := p.quota(a.ID)
		if snap == nil || snap.TokenHarbor == nil || snap.TokenHarbor.Source != quota.ResponseBindingSource(cfg, a) {
			return "plan-unknown", nil, ""
		}
		if why := snap.TokenHarbor.Gate(now); why != "" {
			return why, nil, ""
		}
		if model != "" && !snap.Catalog[model] {
			return "not-entitled", nil, ""
		}
	}
	if st := p.stateLocked(a.ID, now); st != nil {
		if st.HardQuarantined {
			if st.RuleID == opencode.BanRuleID || st.RuleID == "account-banned" || st.RuleID == "account-suspended" || st.RuleID == "ollama-account-suspended" {
				return "banned", nil, ""
			}
			return "quarantined", nil, ""
		}
		if !st.CooldownUntil.IsZero() {
			if a.Provider == config.ProviderOpenCodeGo && st.RuleID == "opencode-go-policy-refusal" {
				return "policy-paused", nil, ""
			}
			return "cooldown", nil, ""
		}
		if model != "" {
			if ms, ok := st.Models[model]; ok {
				// Factory's org tier refusing a model ID is an entitlement gap,
				// not a transient cooldown: report it as such so a request no
				// account can serve reads "not included in any plan" instead of
				// "cooling down, retry later".
				if a.Provider == config.ProviderFactory && ms.RuleID == "factory-model-id-rejected" {
					return "not-entitled", nil, ""
				}
				return "model-cooldown", nil, ""
			}
			if len(st.Classes) > 0 {
				if _, ok := st.Classes[p.classLocked(cfg, model, now)]; ok {
					return "funding-cooldown", nil, ""
				}
			}
		}
	}
	if config.IsOpenCode(a.Provider) {
		return "", ocSnap, ""
	}
	stale := time.Duration(cfg.Quota.StaleSec) * time.Second
	snap := p.quota(a.ID)
	var src string
	if config.IsMistralFamily(a.Provider) || config.NativeChatOnly(a.Provider) {
		if snap != nil {
			src = quota.ResponseBindingSource(cfg, a)
			if snap.CatalogSource != src {
				snap = nil // a changed key/base/proxy cannot reuse old permissions
			}
		}
	}
	if a.Provider == config.ProviderFactory {
		if model != "" {
			if _, ok := cfg.Factory.Model(model); !ok {
				return "not-entitled", nil, ""
			}
		}
		if model != "" && snap != nil && snap.CatalogSource == quota.ResponseBindingSource(cfg, a) && snap.Factory.Exhausted(cfg, model, now) {
			return "quota-exhausted", nil, ""
		}
		return "", snap, src // configured discovery / unknown quota never means OpenDesign funding
	}
	if a.Provider == config.ProviderDeploy {
		r := cfg.Deploy.EffectiveRouting()
		stale := time.Duration(cfg.Deploy.EffectiveQuota().StaleSec) * time.Second
		if !r.IgnoreCatalog && model != "" && snap.DeployDiagnosis(now, stale).CatalogFresh && !snap.Catalog[model] {
			return "not-entitled", nil, ""
		}
		return "", snap, src // Public model discovery is not OpenDesign funding or proof of permission.
	}

	if !cfg.Routing.IgnoreCatalog && snap.NotEntitled(model, now) {
		return "not-entitled", nil, "" // not on this account's plan
	}
	if config.IsMistralFamily(a.Provider) {
		return "", snap, src // Mistral budget ranks candidates; never apply OpenDesign funding or change PAYG
	}
	if a.Provider == config.ProviderOllama {
		// Ollama credits: the included allowance, then purchased credits
		if _, exhausted := snap.OllamaFunding(now, stale); exhausted {
			return "quota-exhausted", nil, ""
		}
		return "", snap, src
	}
	if snap.Fresh(now, stale) {
		if _, exhausted := snap.FundingFor(now, stale, model, cfg.Routing.WalletFallback); exhausted {
			return "quota-exhausted", nil, ""
		}
	}
	return "", snap, src
}

// cooldownEndLocked is when a's cooldown for model (of funding class) ends
// (zero if none).
func (p *Pool) cooldownEndLocked(id, model, class string) time.Time {
	st := p.states[id]
	if st == nil || st.HardQuarantined {
		return time.Time{} // a quarantined account is not coming back by itself
	}
	if !st.CooldownUntil.IsZero() {
		return st.CooldownUntil
	}
	if ms := st.Models[model]; ms != nil {
		return ms.CooldownUntil
	}
	if ms := st.Classes[class]; ms != nil {
		return ms.CooldownUntil
	}
	return time.Time{}
}

// limits are a's effective concurrency and RPM caps (0 = none): its own,
// lowered by what the gateway said the membership allows.
func (p *Pool) limitsLocked(a config.Account) (conc, rpm int) {
	if a.Provider == config.ProviderTencentCloudMaaS {
		return 0, 0
	}
	conc, rpm = a.MaxConc, a.MaxRPM
	if st := p.states[a.ID]; st != nil {
		if l := st.LearnedConcurrency; l > 0 && (conc == 0 || l < conc) {
			conc = l
		}
		if l := st.LearnedRPM; l > 0 && (rpm == 0 || l < rpm) {
			rpm = l
		}
	}
	return conc, rpm
}

// Learn records the membership limits a refusal named (0 leaves one as is).
func (p *Pool) Learn(id string, conc, rpm int) {
	if conc <= 0 && rpm <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[id]
	if st == nil {
		st = &AccountState{}
		p.states[id] = st
	}
	if conc > 0 {
		st.LearnedConcurrency = conc
	}
	if rpm > 0 {
		st.LearnedRPM = rpm
	}
	p.dirty = true
}

// HealthRate is the success share of the last 24h; ok is false below
// MinHealthSamples.
func (p *Pool) healthLocked(id string, now time.Time) (rate float64, samples int, ok bool) {
	r := p.health[id]
	if r == nil {
		return 0, 0, false
	}
	minute := now.Unix() / 60
	v, cached := p.healthCache[id]
	if !cached || v.minute != minute || v.ring != r {
		v = healthTotal{ring: r, minute: minute}
		cut := minute - 1440
		if mask := p.healthMask[id]; mask != nil {
			for wi, word := range mask {
				for word != 0 {
					bi := bits.TrailingZeros64(word)
					slot := r[wi*64+bi]
					if slot.minute > cut {
						v.success += int(slot.succ)
						v.degraded += int(slot.degr)
					} else {
						mask[wi] &^= uint64(1) << uint(bi)
					}
					word &= word - 1
				}
			}
		} else {
			for _, slot := range r {
				if slot.minute > cut {
					v.success += int(slot.succ)
					v.degraded += int(slot.degr)
				}
			}
		}
		p.healthCache[id] = v
	}
	s, d := v.success, v.degraded
	n := s + d
	if n < MinHealthSamples {
		return 0, n, false
	}
	return float64(s) / float64(n), n, true
}

// Recent-hour balancing always honors the configured health threshold. Other
// strategies keep their opt-in filter, and insufficient samples remain unknown.
func (p *Pool) healthExcludedLocked(cfg *config.Config, id string, now time.Time) bool {
	if a, ok := cfg.Account(id); ok && a.Provider == config.ProviderTencentCloudMaaS {
		return false
	}
	if !cfg.Routing.HealthFilter && cfg.Routing.Strategy != "least-requests-1h" {
		return false
	}
	rate, _, known := p.healthLocked(id, now)
	return known && rate < cfg.Routing.MinimumHealth
}

func (p *Pool) admitLocked(cfg *config.Config, a config.Account, now time.Time) (ok bool, blockedBy string, retry time.Duration) {
	maxConc, maxRPM := p.limitsLocked(a)
	if maxConc > 0 && p.active[a.ID] >= maxConc {
		return false, "concurrency", time.Second // concurrency is checked first and spends no RPM
	}
	trackRPM := maxRPM > 0 || (cfg != nil && cfg.Routing.HotPoolMaxRPM > 0)
	if trackRPM {
		w := p.rpm[a.ID]
		if w == nil {
			w = &rpmWindow{}
			p.rpm[a.ID] = w
		}
		w.prune(now)
		if maxRPM > 0 && len(w.stamps)+w.reservations >= maxRPM {
			retry = time.Second
			if len(w.stamps) > 0 {
				retry = max(w.stamps[0].Add(time.Minute).Sub(now), 100*time.Millisecond)
			}
			return false, "rpm", retry
		}
		w.reservations++
	}
	p.active[a.ID]++
	return true, "", 0
}

func (p *Pool) leaseLocked(cfg *config.Config, a config.Account, d Decision, counted bool) *Lease {
	c := p.counters.Accounts[a.ID]
	if c == nil {
		c = &Counter{}
		p.counters.Accounts[a.ID] = c
		p.cntDirty = true
	}
	c.pending++
	if counted {
		p.counters.Sequence++
		c.Count++
		c.LastSelected = p.counters.Sequence
		p.cntDirty = true
	}
	_, rpm := p.limitsLocked(a)
	trackRPM := rpm > 0 || (cfg != nil && cfg.Routing.HotPoolMaxRPM > 0)
	return &Lease{p: p, Account: a, Decision: d, permit: trackRPM, counter: c}
}

func (p *Pool) getBindingLocked(key string, now time.Time) *binding {
	el := p.bindings[key]
	if el == nil {
		return nil
	}
	b := el.Value.(*binding)
	if !now.Before(b.expiresAt) {
		p.deleteBindingLocked(key)
		return nil
	}
	return b
}

func (p *Pool) deleteBindingLocked(key string) {
	if el := p.bindings[key]; el != nil {
		if el.Value.(*binding).source != "" {
			p.dirty = true
		}
		b := el.Value.(*binding)
		p.budgetLocked(b).Remove(b.budgetElement)
		removeBindingExpiry(&p.expiry, b)
		if b.cache {
			p.cacheBindings--
		} else {
			p.bindingCounts[b.accountID]--
			if p.bindingCounts[b.accountID] == 0 {
				delete(p.bindingCounts, b.accountID)
			}
		}
		p.lru.Remove(el)
		delete(p.bindings, key)
	}
}

func (p *Pool) trimBindingsLocked() {
	for p.mistralCapacity > 0 && p.mistralLRU.Len() > p.mistralCapacity {
		p.deleteBindingLocked(p.mistralLRU.Back().Value.(*binding).key)
	}
	for p.vipCapacity > 0 && p.vipLRU.Len() > p.vipCapacity {
		p.deleteBindingLocked(p.vipLRU.Back().Value.(*binding).key)
	}
	for p.goCapacity > 0 && p.goLRU.Len() > p.goCapacity {
		p.deleteBindingLocked(p.goLRU.Back().Value.(*binding).key)
	}
	for p.tcmaasCapacity > 0 && p.tcmaasLRU.Len() > p.tcmaasCapacity {
		p.deleteBindingLocked(p.tcmaasLRU.Back().Value.(*binding).key)
	}
	for p.sharedLRU.Len() > maxBindings {
		// Evict through the common remover so persisted response-chain removal
		// marks metadata dirty as well; it must not reappear after a restart.
		p.deleteBindingLocked(p.sharedLRU.Back().Value.(*binding).key)
	}
}

func ttl(cfg *config.Config, explicit bool) time.Duration {
	if explicit {
		return time.Duration(cfg.Routing.ExplicitTTLSec) * time.Second
	}
	return time.Duration(cfg.Routing.FallbackTTLSec) * time.Second
}

func (p *Pool) putProvisionalLocked(cfg *config.Config, req Request, accountID string, now time.Time) (uint64, bool) {
	p.deleteBindingLocked(req.Affinity)
	p.gen++
	b := &binding{key: req.Affinity, accountID: accountID, explicit: req.Explicit,
		expiresAt: now.Add(ttl(cfg, req.Explicit)), generation: p.gen, owner: req.RequestID}
	if a, ok := cfg.Account(accountID); ok {
		switch {
		case config.IsMistralFamily(a.Provider):
			b.mistralPool, b.vipPool = true, a.Provider == config.ProviderMistralVIP
			b.source = mistralBindingSource(cfg, a, req.ClientKeyID)
			b.mistral, b.clientKeyID = b.source != "", req.ClientKeyID
		case a.Provider == config.ProviderOpenCodeGo:
			b.goPool = true
		case a.Provider == config.ProviderTencentCloudMaaS:
			b.tcmaasPool = true
		}
	}
	p.addBindingLocked(b, false)
	p.trimBindingsLocked()
	return p.gen, true
}

// Bind sets a confirmed binding for key, e.g. a Responses response id the
// account answered, so a follow-up naming it as previous_response_id lands
// on the same account.
func (p *Pool) Bind(cfg *config.Config, key, accountID string) {
	p.BindWithSession(cfg, key, accountID, "")
}

func (p *Pool) BindWithSession(cfg *config.Config, key, accountID, session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.deleteBindingLocked(key)
	p.gen++
	b := &binding{key: key, accountID: accountID, explicit: true, expiresAt: now.Add(ttl(cfg, true)), confirmed: true, generation: p.gen, session: session}
	if a, ok := cfg.Account(accountID); ok {
		if config.StrictResponses(a.Provider) {
			b.source = quota.ResponseBindingSource(cfg, a)
			p.dirty = true
		}
		if a.Provider == config.ProviderOpenCodeGo {
			b.goPool = true
		}
		if a.Provider == config.ProviderTencentCloudMaaS {
			b.tcmaasPool = true
		}
	}
	p.addBindingLocked(b, false)
	p.trimBindingsLocked()
}

type candidate struct {
	a      *config.Account
	snap   *quota.Snapshot
	source string
}

func (p *Pool) seatLocked(cfg *config.Config, a config.Account, model string, now time.Time) routes.Seat {
	s := p.seatWithSnapLocked(cfg, a, model, now, p.quota(a.ID), "")
	if len(s.Soon) == 0 && s.SoonCount > 0 {
		s.Soon = append([]time.Time(nil), s.SoonInline[:s.SoonCount]...)
	}
	return s
}

func (p *Pool) seatWithSnapLocked(cfg *config.Config, a config.Account, model string, now time.Time, snap *quota.Snapshot, source string) routes.Seat {
	s := routes.Seat{ID: a.ID, Priority: a.Priority, Weight: a.Weight, Active: p.active[a.ID]}
	if c := p.counters.Accounts[a.ID]; c != nil {
		s.Count, s.LastSelected = c.Count, c.LastSelected
		s.RecentRequests1H, s.PendingRequests = c.recentCount(now), c.pending
	}
	if cfg.Routing.Strategy == "least-requests-1h" {
		return s
	}
	s.Tokens = p.tokens[a.ID].value(now)
	stale := time.Duration(cfg.Quota.StaleSec) * time.Second
	if a.Provider == config.ProviderFactory {
		return s
	}
	if config.IsMistralFamily(a.Provider) {
		// Which window pays depends on the key and on the pool's plan-key mode.
		// Without the marker a CHAT key's traffic still bills api_budget; with
		// it, the same key bills vibe_budget (measured 2026-11-28). Ranking the
		// wrong window would either hide a usable Vibe account or prefer one
		// that is actually spent, so both this and the overview ask
		// UsableBudget rather than reading api_budget directly.
		if snap != nil {
			if source == "" {
				source = quota.ResponseBindingSource(cfg, a)
			}
			if snap.CatalogSource == source && snap.FreshMistral(now, stale) {
				if b := snap.Mistral.UsableBudget(cfg.MistralFor(a.Provider).PlanKeyForVibe()); b != nil {
					s.Known, s.Used = true, min(100, b.UsedPercent)
					s.AddSoon(b.ResetsAt)
					s.Pace = max(0, 100-s.Used) / max(b.ResetsAt.Sub(now).Hours(), 1)
				}
			}
		}
		return s // unknown/stale budgets are never invented zero balances
	}
	if config.IsOpenCode(a.Provider) {
		ocStale := time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec) * time.Second
		if snap != nil && snap.OpenCode.Fresh(now, ocStale) {
			s.Known = true
			for _, name := range [3]string{"monthly", "weekly", "rolling"} {
				w := snap.OpenCode.Usage[name]
				if now.Before(w.ResetsAt) {
					s.Used = max(s.Used, w.UsedPercent)
					s.AddSoon(w.ResetsAt)
				}
			}
			if w, ok := snap.OpenCode.Usage["weekly"]; ok && now.Before(w.ResetsAt) {
				s.Pace = w.RemainingPercent / max(w.ResetsAt.Sub(now).Hours(), 1)
			}
		}
		return s
	}
	if a.Provider == config.ProviderOllama {
		// the balance is the pace signal: included allowance first, purchased
		// credits only fill in behind it
		if snap.FreshOllama(now, stale) {
			s.Known = true
			switch src, _ := snap.OllamaFunding(now, stale); src {
			case "included":
				s.Used = snap.OllamaUsedShare(now)
				if b := snap.Ollama; b != nil {
					for _, t := range [3]time.Time{b.PeriodUntil, b.WeeklyResetsAt, b.SessionResetsAt} {
						if t.After(now) {
							s.AddSoon(t)
						}
					}
				}
			case "purchased":
				s.Fallback, s.Used = 2, 100
			default:
				s.Known = false
			}
		}
		return s
	}
	if snap.Fresh(now, stale) {
		s.Known = true
		switch src, _ := snap.FundingFor(now, stale, model, cfg.Routing.WalletFallback); src {
		case "plan":
			s.Used = snap.UsedShare(now)
			for _, w := range snap.Windows {
				s.AddSoon(w.ResetsAt)
			}
			s.Pace = snap.Pace(now)
		case "subscription":
			// 套餐模型额度 doesn't carry over: the period's end is its reset
			s.Fallback, s.Used = 1, 100
			if snap.Summary != nil && !snap.Summary.PeriodEnd.IsZero() {
				s.AddSoon(snap.Summary.PeriodEnd)
			}
		case "wallet":
			s.Fallback, s.Used = 2, 100
		default:
			s.Known = false
		}
	}
	return s
}

// tryLocked is one selection attempt. forceOverflow skips waiting on a busy
// bound account (wait-overflow after its budget).
func (p *Pool) tryLocked(cfg *config.Config, req Request, forceOverflow bool) (*Lease, error) {
	now := p.now()
	p.expireBindingsLocked(now, 64)
	if req.PinnedAccountID != "" {
		return p.ownerLeaseLocked(cfg, req, now)
	}
	if l, err, handled := p.mistralHitLocked(cfg, req, forceOverflow, now); handled {
		return l, err
	}
	if req.RequireBinding {
		if req.Affinity == "" || p.getBindingLocked(req.Affinity, now) == nil {
			return nil, &BindingError{Reason: "missing or expired; resend full history without previous_response_id"}
		}
	}
	if l, err, handled := p.openCodeGoHitLocked(cfg, req, forceOverflow, now); handled {
		return l, err
	}
	// TokenHarbor sticky hits need validate only their owner, not hash/read
	// every other account's entitlement on every turn. Busy overflow modes
	// still use the original full selection path below.
	if (cfg.Routing.Sticky || req.RequireBinding) && req.Affinity != "" && req.CacheAffinity == "" && cfg.GroupPool(req.Group) == config.ProviderTokenHarbor {
		if b := p.getBindingLocked(req.Affinity, now); b != nil && !req.Excluded[b.accountID] {
			if a, ok := cfg.Account(b.accountID); ok && a.Provider == config.ProviderTokenHarbor && a.Group == req.Group && p.unavailableLocked(cfg, a, req.Model, now) == "" && !p.healthExcludedLocked(cfg, a.ID, now) {
				if req.RequireBinding && b.source != "" && b.source != quota.ResponseBindingSource(cfg, a) {
					return nil, &BindingError{Reason: "credential or proxy changed"}
				}
				if ok, by, ra := p.admitLocked(cfg, a, now); ok {
					b.expiresAt = now.Add(ttl(cfg, b.explicit))
					if b.source != "" {
						p.dirty = true
					}
					p.moveBindingLocked(b)
					result := "hit"
					if !b.confirmed {
						result = "provisional"
					}
					return p.bindingLeaseLocked(cfg, a, Decision{AccountID: a.ID, Reason: "binding", BindingResult: result, Candidates: 1, Order: []string{a.ID}}, b), nil
				} else if req.PreserveBinding || req.RequireBinding || cfg.Routing.OnBindingBusy == "reject" {
					return nil, &CapacityError{BlockedBy: by, RetryAfter: ra}
				}
			}
		}
	}
	cands := p.scratchCands[:0]
	defer func() {
		clear(cands[:cap(cands)])
		if cap(cands) <= 16384 {
			p.scratchCands = cands[:0]
		} else {
			p.scratchCands = nil
		}
	}()
	var details map[string]int
	addDetail := func(reason string) {
		if details == nil {
			details = map[string]int{}
		}
		details[reason]++
	}
	inGroup := 0
	visitAccount := func(a *config.Account) {
		if a.Group != req.Group {
			return
		}
		inGroup++
		if req.Excluded[a.ID] {
			addDetail("excluded")
			return
		}
		why, snap, src := p.unavailableWithSnapLocked(cfg, *a, req.Model, now)
		if why != "" {
			addDetail(why)
			return
		}
		cands = append(cands, candidate{a: a, snap: snap, source: src})
	}
	groupIndices, hasIndex := cfg.GroupAccountIndices(req.Group)
	if hasIndex {
		if cap(cands) < len(groupIndices) {
			cands = make([]candidate, 0, len(groupIndices))
		}
		for _, i := range groupIndices {
			visitAccount(&cfg.Accounts[i])
		}
	} else {
		for i := range cfg.Accounts {
			visitAccount(&cfg.Accounts[i])
		}
	}
	if inGroup == 0 {
		if details == nil {
			details = map[string]int{}
		}
		return nil, &UnavailableError{Reason: "no-accounts", Details: details}
	}
	if len(cands) == 0 {
		if req.RequireBinding {
			return nil, &BindingError{Reason: "account unavailable"}
		}
		if details == nil {
			details = map[string]int{}
		}
		ue := &UnavailableError{Reason: "all-unavailable", Details: details}
		// Some are only cooling down or out of a spend window: say when the
		// soonest is back. A spent usage window (quota-exhausted) is counted
		// too: it is the case where the wait is long and measurable, and
		// reporting only cooldowns would either invent a short wait or none.
		if details["cooldown"]+details["model-cooldown"]+details["funding-cooldown"]+details["policy-paused"]+details["quota-exhausted"] > 0 {
			var soonest time.Time
			checkCooldown := func(a *config.Account) {
				if a.Group != req.Group || req.Excluded[a.ID] {
					return
				}
				t := p.cooldownEndLocked(a.ID, req.Model, p.classLocked(cfg, req.Model, now))
				if t.IsZero() && a.Provider == config.ProviderFactory {
					if s := p.quota(a.ID); s != nil && s.Factory != nil {
						t = s.Factory.ResetAt(cfg, req.Model, now)
					}
				}
				if !t.IsZero() && (soonest.IsZero() || t.Before(soonest)) {
					soonest = t
				}
			}
			if hasIndex {
				for _, i := range groupIndices {
					checkCooldown(&cfg.Accounts[i])
				}
			} else {
				for i := range cfg.Accounts {
					checkCooldown(&cfg.Accounts[i])
				}
			}
			if !soonest.IsZero() {
				ue.RetryAfter = max(soonest.Sub(now), time.Second)
			}
		}
		return nil, ue
	}
	kept := cands[:0]
	for _, c := range cands {
		if p.healthExcludedLocked(cfg, c.a.ID, now) {
			addDetail("health")
		} else {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		if details == nil {
			details = map[string]int{}
		}
		return nil, &UnavailableError{Reason: "health-filter", Details: details}
	}
	cands = kept

	d := Decision{BindingResult: "not-applicable", Candidates: len(cands)}
	if req.CacheAffinity != "" {
		d.CacheResult = "miss"
	}
	sticky := (cfg.Routing.Sticky || req.RequireBinding) && req.Affinity != ""
	overflow := false
	var blockedOne string
	blockedMixed := false
	recordBlocked := func(by string) {
		if blockedOne == "" {
			blockedOne = by
		} else if blockedOne != by {
			blockedMixed = true
		}
	}
	var retry time.Duration
	if sticky {
		d.BindingResult = "miss"
		b := p.getBindingLocked(req.Affinity, now)
		if b != nil && b.mistral && !p.validMistralBinding(cfg, b, req.ClientKeyID) {
			p.deleteBindingLocked(req.Affinity)
			b, d.BindingResult = nil, "invalidated"
		}
		if b != nil {
			idx := -1
			for i, c := range cands {
				if c.a.ID == b.accountID {
					idx = i
				}
			}
			if idx < 0 {
				if a, ok := cfg.Account(b.accountID); ok && a.Provider == config.ProviderOpenCodeGo {
					if st := p.stateLocked(a.ID, now); st != nil && st.RuleID == "opencode-go-policy-refusal" && now.Before(st.CooldownUntil) {
						return nil, &UnavailableError{Reason: "policy-paused", Details: map[string]int{"policy": 1}, RetryAfter: st.CooldownUntil.Sub(now)}
					}
				}
				if req.RequireBinding {
					return nil, &BindingError{Reason: "account unavailable"}
				}
				// the bound account left the schedulable set (or failed this request)
				p.deleteBindingLocked(req.Affinity)
				d.BindingResult = "invalidated"
			} else {
				a := *cands[idx].a
				if req.RequireBinding && b.source != "" && b.source != quota.ResponseBindingSource(cfg, a) {
					return nil, &BindingError{Reason: "credential or proxy changed"}
				}
				ok, by, ra := p.admitLocked(cfg, a, now)
				if ok {
					b.expiresAt = now.Add(ttl(cfg, b.explicit)) // sliding
					p.touchBindingLocked(b)
					p.moveBindingLocked(b)
					d.AccountID, d.Reason = a.ID, "binding"
					if req.CacheAffinity != "" {
						d.CacheResult = "session-preferred"
					}
					d.BindingResult = "hit"
					if !b.confirmed {
						d.BindingResult = "provisional"
					}
					return p.bindingLeaseLocked(cfg, a, d, b), nil
				}
				switch {
				case req.PreserveBinding || req.RequireBinding || cfg.Routing.OnBindingBusy == "reject":
					return nil, &CapacityError{BlockedBy: by, RetryAfter: ra, accountID: a.ID}
				case cfg.Routing.OnBindingBusy == "wait-overflow" && !forceOverflow:
					return nil, &CapacityError{BlockedBy: "binding", RetryAfter: ra, accountID: a.ID}
				}
				overflow = true
				d.BindingResult = "temporary-overflow"
				recordBlocked(by)
				retry = ra
				cands = append(cands[:idx:idx], cands[idx+1:]...)
			}
		}
	}

	seats := p.scratchSeats
	if cap(seats) < len(cands) {
		seats = make([]routes.Seat, len(cands))
	} else {
		seats = seats[:len(cands)]
	}
	defer func() {
		clear(seats)
		if cap(seats) <= 16384 {
			p.scratchSeats = seats[:0]
		} else {
			p.scratchSeats = nil
		}
	}()
	for i, c := range cands {
		seats[i] = p.seatWithSnapLocked(cfg, *c.a, req.Model, now, c.snap, c.source)
	}
	p.cursor++
	order := p.orderCandidatesLocked(cfg, cfg.Routing.Strategy, req.Group, cands, seats, p.cursor, now)
	if sticky && !overflow && (req.MaxBoundSessions > 0 || len(req.Deprioritized) > 0) {
		p.demoteLocked(cands, order, req)
	}
	preferred := ""
	if req.CacheAffinity != "" {
		if b := p.getBindingLocked(req.CacheAffinity, now); b != nil && b.cache {
			d.CacheResult = "unavailable"
			for pos, i := range order {
				if cands[i].a.ID == b.accountID && b.cacheSource != cacheSourceFor(cfg, *cands[i].a) {
					p.deleteBindingLocked(req.CacheAffinity)
					d.CacheResult = "invalidated"
					break
				}
				if cands[i].a.ID == b.accountID {
					preferred, d.CacheResult = b.accountID, "hit"
					copy(order[1:pos+1], order[:pos])
					order[0] = i
					break
				}
			}
		}
	}
	d.Order = make([]string, 0, min(len(order), 8))
	for _, i := range order {
		d.Order = append(d.Order, cands[i].a.ID)
		if len(d.Order) >= 8 {
			break
		}
	}
	for _, i := range order {
		a := *cands[i].a
		ok, by, ra := p.admitLocked(cfg, a, now)
		if !ok {
			if a.ID == preferred {
				d.CacheResult = "busy-fallback"
			}
			recordBlocked(by)
			if retry == 0 || ra < retry {
				retry = ra
			}
			continue
		}
		d.AccountID, d.Overflow = a.ID, overflow
		d.Reason = "strategy:" + cfg.Routing.Strategy
		if a.ID == preferred {
			d.Reason = "cache-affinity"
		}
		if overflow {
			d.Reason = "overflow"
		}
		l := p.leaseLocked(cfg, a, d, true)
		if sticky && !overflow {
			l.bindGen, l.provisional = p.putProvisionalLocked(cfg, req, a.ID, now)
			l.bindKey = req.Affinity
			l.bindingOwner = true
		}
		return l, nil
	}
	by := "mixed"
	if !blockedMixed && blockedOne != "" {
		by = blockedOne
	}
	if retry <= 0 {
		retry = time.Second
	}
	return nil, &CapacityError{BlockedBy: by, RetryAfter: retry}
}

// Acquire selects and leases an account, waiting up to req.Wait for
// capacity. It returns *UnavailableError or *CapacityError when it can't.
func (p *Pool) Acquire(ctx context.Context, cfg *config.Config, req Request) (*Lease, error) {
	deadline := time.Now().Add(req.Wait)
	forceOverflow := false
	var registered *groupWaiters
	defer func() {
		if registered != nil {
			p.mu.Lock()
			registered.count--
			if registered.count == 0 {
				delete(p.waiters, req.Group)
			}
			p.mu.Unlock()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		l, err := p.tryLocked(cfg, req, forceOverflow)
		var ce *CapacityError
		if err == nil || !errors.As(err, &ce) {
			p.mu.Unlock()
			return l, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			p.mu.Unlock()
			if ce.BlockedBy == "binding" && !forceOverflow {
				forceOverflow = true
				continue
			}
			if ce.BlockedBy == "binding" {
				ce.BlockedBy = "concurrency"
			}
			return nil, ce
		}
		w := p.waiters[req.Group]
		if w == nil {
			w = &groupWaiters{changed: make(chan struct{})}
			p.waiters[req.Group] = w
		}
		if registered == nil {
			if req.MaxWaiters > 0 && w.count >= req.MaxWaiters {
				p.mu.Unlock()
				return nil, &CapacityError{BlockedBy: "wait-queue", RetryAfter: time.Second}
			}
			w.count++
			registered = w
		}
		ticket := w.enqueue(ce.accountID)
		p.mu.Unlock()
		t := time.NewTimer(min(left, max(ce.RetryAfter, 50*time.Millisecond)))
		var timedOut, cancelled bool
		select {
		case <-ctx.Done():
			cancelled = true
		case <-ticket.ch:
		case <-t.C:
			timedOut = true
		}
		t.Stop()
		if timedOut || cancelled {
			p.mu.Lock()
			w.remove(ticket)
			// If a release woke this ticket right as we timed out or cancelled,
			// pass the wakeup to the next waiter so no capacity signal is lost.
			select {
			case <-ticket.ch:
				w.wakeReleased(ticket.accountID)
			default:
			}
			p.mu.Unlock()
			if cancelled {
				return nil, ctx.Err()
			}
		}
	}
}

// Preview ranks the candidates without reserving anything.
func (p *Pool) Preview(cfg *config.Config, group, model string) (cands []string, excluded map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	excluded = map[string]string{}
	var accs []candidate
	visit := func(a *config.Account) {
		if a.Group != group {
			return
		}
		why, snap, src := p.unavailableWithSnapLocked(cfg, *a, model, now)
		if why != "" {
			excluded[a.ID] = why
			return
		}
		if p.healthExcludedLocked(cfg, a.ID, now) {
			excluded[a.ID] = "health"
			return
		}
		accs = append(accs, candidate{a: a, snap: snap, source: src})
	}
	if groupIndices, ok := cfg.GroupAccountIndices(group); ok {
		accs = make([]candidate, 0, len(groupIndices))
		for _, i := range groupIndices {
			visit(&cfg.Accounts[i])
		}
	} else {
		for i := range cfg.Accounts {
			visit(&cfg.Accounts[i])
		}
	}
	seats := make([]routes.Seat, len(accs))
	for i, c := range accs {
		seats[i] = p.seatWithSnapLocked(cfg, *c.a, model, now, c.snap, c.source)
	}
	// a copy of the round so preview doesn't advance weighted rotation
	strategy := cfg.Routing.Strategy
	if strategy == "weighted" {
		strategy = "ordered"
	}
	for _, i := range p.orderCandidatesLocked(cfg, strategy, "preview/"+group, accs, seats, p.cursor+1, now) {
		cands = append(cands, accs[i].a.ID)
	}
	return cands, excluded
}

// MarkSent is called once the request has been written upstream: the RPM
// permit is spent for good and a provisional binding becomes confirmed.
func (l *Lease) MarkSent() {
	p := l.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if l.released || l.sent {
		return
	} // an asynchronous transport trace may arrive after cancellation
	l.sent = true
	if c := l.counter; c != nil {
		c.pending--
		if p.counters.Accounts[l.Account.ID] == c {
			c.recordRequest(p.now())
			p.cntDirty = true
		}
	}
	if l.permit {
		l.permit = false
		w := p.rpm[l.Account.ID]
		if w != nil {
			w.reservations--
			w.stamps = append(w.stamps, p.now())
		}
	}
	if l.provisional {
		l.provisional = false
		if el := p.bindings[l.bindKey]; el != nil {
			if b := el.Value.(*binding); b.generation == l.bindGen {
				b.confirmed = true
				p.touchBindingLocked(b)
			}
		}
	}
}

// Release frees the lease once; a permit never spent is given back and a
// binding this request created but never confirmed is removed.
func (l *Lease) Release() {
	p := l.p
	p.mu.Lock()
	defer p.mu.Unlock()
	l.releaseLocked()
}

// Complete coalesces lease release with end-of-request accounting (optional
// cache affinity, health sample, strike clear, and decayed token accounting)
// into one Pool.mu acquisition.
func (l *Lease) Complete(cfg *config.Config, model string, recordSample, sampleSuccess, markSucceeded bool, tokens int64, cacheAffinity string) {
	p := l.p
	var cacheAcct config.Account
	var cacheSrc string
	if cacheAffinity != "" {
		if a, ok := cfg.Account(l.Account.ID); ok && cacheAffinityProvider(a.Provider) {
			cacheAcct = a
			cacheSrc = cacheSourceFor(cfg, a)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if l.released {
		return
	}
	l.releaseLocked()
	now := p.now()
	if cacheSrc != "" {
		p.rememberCacheLocked(cfg, cacheAcct, cacheSrc, cacheAffinity, model, now)
	}
	if recordSample {
		p.sampleLocked(l.Account.ID, sampleSuccess, now)
	}
	if markSucceeded {
		p.succeededLocked(cfg, l.Account.ID, model, now)
	}
	if tokens > 0 {
		p.addTokensLocked(l.Account.ID, tokens, now)
	}
}

func (l *Lease) releaseLocked() {
	p := l.p
	if l.released {
		return
	}
	l.released = true
	if !l.sent && l.counter != nil {
		l.counter.pending--
	}
	if p.active[l.Account.ID] > 0 {
		p.active[l.Account.ID]--
	}
	if l.permit {
		l.permit = false
		if w := p.rpm[l.Account.ID]; w != nil && w.reservations > 0 {
			w.reservations--
		}
	}
	if l.provisional {
		l.provisional = false
		if el := p.bindings[l.bindKey]; l.bindingOwner && el != nil {
			if b := el.Value.(*binding); b.generation == l.bindGen && b.owner != "" && !b.confirmed {
				p.deleteBindingLocked(l.bindKey)
			}
		}
	}
	p.notifyAccountReleasedLocked(l.Account.Group, l.Account.ID)
	if p.bindingConfig != nil {
		if a, ok := p.bindingConfig.Account(l.Account.ID); ok && a.Group != l.Account.Group {
			p.notifyAccountReleasedLocked(a.Group, l.Account.ID)
		}
	}
}

// ---- outcomes ----

// Sample records one attempt's health sample: success or degrade.
func (p *Pool) Sample(id string, success bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sampleLocked(id, success, p.now())
}

func (p *Pool) sampleLocked(id string, success bool, now time.Time) {
	r := p.health[id]
	if r == nil {
		r = &HealthRing{}
		p.health[id] = r
	}
	mask := p.healthMask[id]
	if mask == nil {
		mask = &[23]uint64{}
		p.healthMask[id] = mask
	}
	m := now.Unix() / 60
	idx := int(m % 1440)
	if idx < 0 {
		idx += 1440
	}
	slot := &r[idx]
	if slot.minute != m {
		*slot = healthSlot{minute: m}
	}
	if success {
		slot.succ++
	} else {
		slot.degr++
	}
	mask[idx/64] |= uint64(1) << uint(idx%64)
	if v, ok := p.healthCache[id]; ok && v.minute == m && v.ring == r {
		if success {
			v.success++
		} else {
			v.degraded++
		}
		p.healthCache[id] = v
	}
	p.samplesDirty = true
}

func (p *Pool) AddTokens(id string, n int64) {
	if n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addTokensLocked(id, n, p.now())
}

func (p *Pool) addTokensLocked(id string, n int64, now time.Time) {
	d := p.tokens[id]
	if d == nil {
		d = &decay{}
		p.tokens[id] = d
	}
	d.v = d.value(now) + float64(n)
	d.at = now
}

// Cooldown sets an account (model == "") or account×model cooldown.
func (p *Pool) Cooldown(id, model string, until time.Time, status int, reason, ruleID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	st := p.states[id]
	if st == nil {
		st = &AccountState{}
		p.states[id] = st
	}
	if model == "" {
		if st.HardQuarantined {
			return
		}
		if until.After(st.CooldownUntil) {
			st.CooldownUntil = until
		}
		st.StatusCode, st.Reason, st.RuleID, st.UpdatedAt = status, reason, ruleID, now
	} else {
		if st.Models == nil {
			st.Models = map[string]*ModelState{}
		}
		ms := st.Models[model]
		if ms == nil || until.After(ms.CooldownUntil) {
			st.Models[model] = &ModelState{CooldownUntil: until, StatusCode: status, Reason: reason, RuleID: ruleID, UpdatedAt: now}
		}
	}
	p.dirty = true
}

func (p *Pool) Quarantine(id string, status int, reason, ruleID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[id]
	if st == nil {
		st = &AccountState{}
		p.states[id] = st
	}
	st.HardQuarantined = true
	st.StatusCode, st.Reason, st.RuleID, st.UpdatedAt = status, reason, ruleID, p.now()
	p.dirty = true
}

// RecoverQuarantine clears a quarantine only if its current reason matches.
func (p *Pool) RecoverQuarantine(id, ruleID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[id]
	if st == nil || !st.HardQuarantined || st.RuleID != ruleID {
		return false
	}
	delete(p.states, id)
	p.dirty = true
	p.broadcastLocked()
	return true
}

// Recover clears cooldowns and quarantine.
func (p *Pool) Recover(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.states, id)
	p.dirty = true
	p.broadcastLocked()
}

func (p *Pool) ResetHealth(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.health, id)
	delete(p.healthMask, id)
	delete(p.healthCache, id)
	p.dirty = true
}

// Invalidate drops what depends on an account's key or proxy: its
// bindings and RPM window (and its states when full).
func (p *Pool) Invalidate(id string, full bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, el := range p.bindings {
		if el.Value.(*binding).accountID == id {
			p.deleteBindingLocked(key)
		}
	}
	delete(p.rpm, id)
	if full {
		delete(p.states, id)
		delete(p.health, id)
		delete(p.healthMask, id)
		delete(p.healthCache, id)
		delete(p.tokens, id)
		if _, ok := p.counters.Accounts[id]; ok {
			delete(p.counters.Accounts, id)
			p.cntDirty = true
		}
	}
	p.dirty = true
	p.broadcastLocked()
}

func (p *Pool) ResetCounts() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.counters = Counters{Version: 1, Accounts: map[string]*Counter{}}
	p.cntDirty = true
}

// ---- views ----

type View struct {
	State            *AccountState `json:"state,omitempty"`
	Active           int           `json:"active"`
	RPM              int           `json:"rpm"`
	Health           *float64      `json:"health"`
	Samples          int           `json:"samples"`
	Selections       int64         `json:"selections"`
	RecentRequests1H int64         `json:"recentRequests1h"`
	PendingRequests  int           `json:"pendingRequests"`
	Bindings         int           `json:"bindings"`
	Status           string        `json:"status"` // ok | disabled | cooldown | quarantined | quota-exhausted | …
}

func (p *Pool) Views(cfg *config.Config) map[string]View {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.expireBindingsLocked(now, 0)
	perAccount := p.bindingCounts
	out := map[string]View{}
	for _, a := range cfg.Accounts {
		v := View{Active: p.active[a.ID], Bindings: perAccount[a.ID]}
		if st := p.stateLocked(a.ID, now); st != nil {
			v.State = st.clone()
		}
		if w := p.rpm[a.ID]; w != nil {
			w.prune(now)
			v.RPM = len(w.stamps)
		}
		if rate, n, ok := p.healthLocked(a.ID, now); ok {
			v.Health = &rate
			v.Samples = n
		} else {
			v.Samples = n
		}
		if c := p.counters.Accounts[a.ID]; c != nil {
			v.Selections = c.Count
			v.RecentRequests1H, v.PendingRequests = c.recentCount(now), c.pending
		}
		v.Status = p.unavailableLocked(cfg, a, "", now)
		if v.Status == "" {
			v.Status = "ok"
		}
		out[a.ID] = v
	}
	return out
}

// BoundAccount is read-only affinity inspection for choosing between explicitly
// authorized OpenCode primary/fallback groups. It never admits or reserves.
func (p *Pool) BoundAccount(key string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.getBindingLocked(key, p.now())
	if b == nil {
		return "", false
	}
	return b.accountID, true
}

// BindingLimit is the global shared LRU capacity, not a per-account allowance.
func (p *Pool) BindingLimit() int { return maxBindings }

func (p *Pool) BindingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.bindings)
}

// ---- persistence ----

type HealthExport map[string]map[int64][2]int32

type PersistedBinding struct {
	Key       string    `json:"key"`
	AccountID string    `json:"accountId"`
	Source    string    `json:"source"`
	ExpiresAt time.Time `json:"expiresAt"`
	Session   string    `json:"session,omitempty"`
}

type Export struct {
	States          map[string]*AccountState  `json:"accountStates"`
	Health          HealthExport              `json:"health"`
	Bindings        []PersistedBinding        `json:"responseBindings,omitempty"`
	MistralBindings []PersistedMistralBinding `json:"mistralBindings,omitempty"`
}

// Dirty says, without clearing anything, whether the states or the health
// samples changed since the last ExportState.
func (p *Pool) Dirty() (states, samples bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dirty, p.samplesDirty
}

type healthExportChunk struct {
	id    string
	slots []healthSlot
}

// ExportState returns the persisted part and whether it changed since the
// last call. Heavy map construction runs after releasing Pool.mu so periodic
// metadata persistence never stalls hot-path admission.
func (p *Pool) ExportState() (Export, bool) {
	p.mu.Lock()
	now := p.now()
	p.expireBindingsLocked(now, 0)
	changed := p.dirty || p.samplesDirty
	p.dirty, p.samplesDirty = false, false
	e := Export{
		States: make(map[string]*AccountState, len(p.states)),
		Health: make(HealthExport, len(p.health)),
	}
	if n := p.mistralLRU.Len() + p.vipLRU.Len(); n > 0 {
		e.MistralBindings = make([]PersistedMistralBinding, 0, n)
	}
	for el := p.lru.Front(); el != nil; el = el.Next() {
		b := el.Value.(*binding)
		if b.confirmed && b.source != "" && now.Before(b.expiresAt) {
			if b.mistral {
				e.MistralBindings = append(e.MistralBindings, PersistedMistralBinding{Key: b.key, AccountID: b.accountID, ClientKeyID: b.clientKeyID, Source: b.source, Explicit: b.explicit, ExpiresAt: b.expiresAt})
			} else {
				e.Bindings = append(e.Bindings, PersistedBinding{Key: b.key, AccountID: b.accountID, Source: b.source, ExpiresAt: b.expiresAt, Session: b.session})
			}
		}
	}
	for id, st := range p.states {
		e.States[id] = st.clone()
	}
	cut := now.Unix()/60 - 1440
	chunks := make([]healthExportChunk, 0, len(p.health))
	for id, r := range p.health {
		var slots []healthSlot
		if mask := p.healthMask[id]; mask != nil {
			for wi, word := range mask {
				for word != 0 {
					bi := bits.TrailingZeros64(word)
					s := r[wi*64+bi]
					if s.minute > cut && s.succ+s.degr > 0 {
						slots = append(slots, s)
					} else {
						mask[wi] &^= uint64(1) << uint(bi)
					}
					word &= word - 1
				}
			}
		} else {
			for _, s := range r {
				if s.minute > cut && s.succ+s.degr > 0 {
					slots = append(slots, s)
				}
			}
		}
		if len(slots) > 0 {
			chunks = append(chunks, healthExportChunk{id: id, slots: slots})
		}
	}
	p.mu.Unlock()

	for _, c := range chunks {
		m := make(map[int64][2]int32, len(c.slots))
		for _, s := range c.slots {
			m[s.minute] = [2]int32{s.succ, s.degr}
		}
		e.Health[c.id] = m
	}
	return e, changed
}

func (p *Pool) ImportState(e Export, valid map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range e.Bindings {
		if !valid[b.AccountID] || len(b.Key) != 64 || len(b.Source) != 64 || !p.now().Before(b.ExpiresAt) || p.bindings[b.Key] != nil {
			continue
		}
		goPool, tcmaasPool := false, false
		if p.bindingConfig != nil {
			if a, ok := p.bindingConfig.Account(b.AccountID); ok {
				goPool = a.Provider == config.ProviderOpenCodeGo
				tcmaasPool = a.Provider == config.ProviderTencentCloudMaaS
			}
		}
		if goPool && p.goCapacity > 0 {
			if p.goLRU.Len() >= p.goCapacity {
				continue
			}
		} else if tcmaasPool && p.tcmaasCapacity > 0 {
			if p.tcmaasLRU.Len() >= p.tcmaasCapacity {
				continue
			}
		} else if p.sharedLRU.Len() >= maxBindings {
			continue
		}
		p.gen++
		session := b.Session
		if len(session) != 68 || !strings.HasPrefix(session, "apb-") {
			session = ""
		} else if _, err := hex.DecodeString(session[4:]); err != nil {
			session = ""
		}
		v := &binding{key: b.Key, accountID: b.AccountID, source: b.Source, expiresAt: b.ExpiresAt, explicit: true, confirmed: true, generation: p.gen, session: session, goPool: goPool, tcmaasPool: tcmaasPool}
		p.addBindingLocked(v, true)
	}
	for id, st := range e.States {
		if valid[id] && st != nil {
			p.states[id] = st
		}
	}
	for id, m := range e.Health {
		if !valid[id] {
			continue
		}
		r := &HealthRing{}
		mask := &[23]uint64{}
		for minute, v := range m {
			idx := int(minute % 1440)
			if idx < 0 {
				idx += 1440
			}
			r[idx] = healthSlot{minute: minute, succ: v[0], degr: v[1]}
			if v[0]+v[1] > 0 {
				mask[idx/64] |= uint64(1) << uint(idx%64)
			}
		}
		p.health[id] = r
		p.healthMask[id] = mask
		delete(p.healthCache, id)
	}
}

func (p *Pool) ExportCounters(force bool) (Counters, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.cntDirty && !force {
		return Counters{}, false
	}
	p.cntDirty = false
	c := Counters{Version: 1, Sequence: p.counters.Sequence, Accounts: map[string]*Counter{}}
	for id, v := range p.counters.Accounts {
		cp := *v
		cp.pending = 0
		cp.RecentRequests = v.recentSnapshot(p.now())
		c.Accounts[id] = &cp
	}
	return c, true
}

// ImportCounters validates and loads a counters snapshot; an invalid one is
// a startup error.
func (p *Pool) ImportCounters(c Counters, valid map[string]bool) error {
	if c.Version != 1 || c.Sequence < 0 || c.Accounts == nil {
		return fmt.Errorf("invalid selection counters")
	}
	out := Counters{Version: 1, Sequence: c.Sequence, Accounts: map[string]*Counter{}}
	for id, v := range c.Accounts {
		if v == nil || v.Count < 0 || v.LastSelected < 0 || v.LastSelected > c.Sequence {
			return fmt.Errorf("invalid selection counter for %s", id)
		}
		if err := validateRecentRequests(v.RecentRequests); err != nil {
			return fmt.Errorf("invalid recent requests for %s: %w", id, err)
		}
		if valid[id] {
			cp := *v
			cp.pending = 0
			cp.RecentRequests = v.recentSnapshot(p.now())
			out.Accounts[id] = &cp
		}
	}
	p.mu.Lock()
	p.counters = out
	p.mu.Unlock()
	return nil
}

// SortedIDs is a helper for stable output.
func SortedIDs[M ~map[string]V, V any](m M) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
