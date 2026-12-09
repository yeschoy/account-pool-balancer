package config

import (
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"account-pool-balancer/internal/pricing"
	"account-pool-balancer/internal/rules"
)

const (
	ProviderMistral  = "mistral"
	MistralGroup     = ProviderMistral
	MistralKeyPrefix = "mstrl_"
	// ProviderMistralVIP is a second, fully separate Mistral pool (its own
	// accounts, routing, rules, quota and settings) served by the same
	// adapters. Its keys share the Mistral shape, so it is only selected by an
	// explicit declaration; the mstrl_ prefix keeps inferring the original pool.
	ProviderMistralVIP = "mistral-vip"
	MistralVIPGroup    = ProviderMistralVIP
)

// RuntimeKeyScope is the identity a runtime key must be unique under. The VIP
// pool deliberately reuses the original pool's upstream keys, so one key may
// sit once in each pool but never twice inside the same pool.
func RuntimeKeyScope(provider, key string) string {
	if provider == ProviderMistralVIP {
		return ProviderMistralVIP + "\x00" + key
	}
	return key
}

// IsMistralFamily reports whether provider is served by the Mistral adapters.
func IsMistralFamily(provider string) bool {
	return provider == ProviderMistral || provider == ProviderMistralVIP
}

// MistralFor is the settings block of a Mistral-family pool. Any other
// provider gets the original pool's block, which is what callers that predate
// the VIP pool always read.
func (c *Config) MistralFor(provider string) Mistral {
	if provider == ProviderMistralVIP {
		return c.MistralVIP
	}
	return c.Mistral
}

// Mistral uses the existing scheduler. An absent override inherits the same
// routing and busy-binding policy as OpenDesign, without sharing its rules.
type Mistral struct {
	BaseURL         string   `json:"baseUrl"`
	Routing         *Routing `json:"routing,omitempty"`
	Quota           *Quota   `json:"quota,omitempty"` // nil inherits the shared polling settings
	ModelSyncSec    *int     `json:"modelSyncSec,omitempty"`
	DetailLog       *bool    `json:"detailLog,omitempty"`       // nil retains the shared legacy switch
	BindingCapacity *int     `json:"bindingCapacity,omitempty"` // nil/0: legacy shared4096; positive: independent ordinary sessions
	// WorkspaceQuotaTTLSec is how long one successful budget read serves every
	// key of the same workspace. Mistral bills per workspace, not per key, so a
	// second key's read would return the same numbers while still costing
	// requests: keys sharing a workspace coalesce onto one read for this long.
	// 0 uses the default; it is never unbounded, so usage still tracks.
	WorkspaceQuotaTTLSec *int                `json:"workspaceQuotaTtlSec,omitempty"`
	Performance          *MistralPerformance `json:"performance,omitempty"`
	// ChatMetadata (plan-key mode) makes Chat generation calls that carry no
	// metadata object of their own look like a first-party Vibe client, so a
	// subscription key's usage is routed to the workspace's Vibe allowance
	// instead of a spent developer API budget. "off" (default) sends exactly
	// what the caller sent. Keys that already send a metadata object are never
	// touched. Values are constrained so a typo cannot silently send an
	// unknown call_source that Mistral might bill as API traffic.
	ChatMetadata *MistralChatMetadata `json:"chatMetadata,omitempty"`
	// CacheRange, MaxSessionsPerAccount and DeprioritizeDropping are read only
	// for the VIP pool.
	CacheRange *MistralCacheRange `json:"cacheRange,omitempty"`
	// MaxSessionsPerAccount caps how many live bound sessions a new session
	// may join on one account; nil/0 is unlimited. When every account is full
	// the cap is ignored rather than refusing service.
	MaxSessionsPerAccount *int `json:"maxSessionsPerAccount,omitempty"`
	// DeprioritizeDropping moves accounts that recently dropped a warm cache
	// to the end of a new session's order; nil means on.
	DeprioritizeDropping *bool `json:"deprioritizeDropping,omitempty"`
	// Pricing is this pool's own price table; nil uses DefaultMistralPricing.
	Pricing *pricing.Config `json:"pricing,omitempty"`
}

// MistralCacheRange keeps the session-total cache rate a session reports to
// its client within [LowPercent, HighPercent]: RealRounds real rounds, then a
// ramp that reaches the range by round MinRequests. WindowMin is the idle
// limit after which a session starts over. Only the reported
// cached_tokens of the final usage change; the prompt/completion/total
// numbers, internal statistics, quota and logs stay real. A reported value is
// never below the real one unless LowerAbove is on.
type MistralCacheRange struct {
	Enabled     bool    `json:"enabled"`
	WindowMin   int     `json:"windowMin"`
	MinRequests int     `json:"minRequests"`
	RealRounds  int     `json:"realRounds"`
	LowPercent  float64 `json:"lowPercent"`
	HighPercent float64 `json:"highPercent"`
	// IncludeFallback is ignored: inferred sessions are always covered. Kept
	// so configs saved with it still round-trip.
	IncludeFallback bool `json:"includeFallback,omitempty"`
	// LowerAbove pulls a session whose cache is above the range back down to
	// HighPercent (each response stays at least LowPercent of its prompt).
	// Off by default: above the range the real value is reported.
	LowerAbove bool `json:"lowerAbove"`
	// MaxRoundPercent caps a raised response at this share of its prompt; a
	// response whose real cache is already higher is still reported as is.
	// 0 (configs saved before the field existed) means 98.
	MaxRoundPercent float64 `json:"maxRoundPercent"`
}

const defaultCacheRangeMaxRoundPercent = 98

// RoundCap is the effective MaxRoundPercent.
func (r MistralCacheRange) RoundCap() float64 {
	if r.MaxRoundPercent > 0 {
		return r.MaxRoundPercent
	}
	return defaultCacheRangeMaxRoundPercent
}

// DefaultMistralCacheRange is what an unsaved VIP pool uses (disabled).
func DefaultMistralCacheRange() MistralCacheRange {
	return MistralCacheRange{WindowMin: 30, MinRequests: 5, RealRounds: 2, LowPercent: 80, HighPercent: 85, MaxRoundPercent: defaultCacheRangeMaxRoundPercent}
}

// EffectiveCacheRange is the saved range, or the disabled defaults.
func (m Mistral) EffectiveCacheRange() MistralCacheRange {
	if m.CacheRange != nil {
		return *m.CacheRange
	}
	return DefaultMistralCacheRange()
}

// EffectiveMaxSessionsPerAccount is the bound-session cap; 0 is unlimited.
func (m Mistral) EffectiveMaxSessionsPerAccount() int {
	if m.MaxSessionsPerAccount != nil && *m.MaxSessionsPerAccount > 0 {
		return *m.MaxSessionsPerAccount
	}
	return 0
}

// EffectiveDeprioritizeDropping defaults to on.
func (m Mistral) EffectiveDeprioritizeDropping() bool {
	return m.DeprioritizeDropping == nil || *m.DeprioritizeDropping
}

func cacheRangeError(name string, r *MistralCacheRange) error {
	if r == nil {
		return nil
	}
	switch {
	case r.WindowMin < 1 || r.WindowMin > 1440:
		return fmt.Errorf("%s.cacheRange.windowMin must be 1–1440", name)
	case r.MinRequests < 0 || r.MinRequests > 1000:
		return fmt.Errorf("%s.cacheRange.minRequests must be 0–1000", name)
	case r.RealRounds < 0 || r.RealRounds > 100:
		return fmt.Errorf("%s.cacheRange.realRounds must be 0–100", name)
	case !(r.LowPercent > 0 && r.LowPercent <= r.HighPercent && r.HighPercent < 100):
		return fmt.Errorf("%s.cacheRange needs 0 < lowPercent ≤ highPercent < 100", name)
	case r.MaxRoundPercent != 0 && (r.MaxRoundPercent < r.LowPercent || r.MaxRoundPercent > 100):
		return fmt.Errorf("%s.cacheRange.maxRoundPercent must be lowPercent–100", name)
	}
	return nil
}

// MistralChatMetadata is the plan-key metadata template. CallSource must be
// "vibe_code" (Mistral routes any present metadata.call_source to the Vibe
// allowance; the observed first-party value is preserved rather than
// invented) and ClientName must be empty or "vibe_programmatic".
type MistralChatMetadata struct {
	Mode       string `json:"mode"`
	CallSource string `json:"callSource,omitempty"`
	ClientName string `json:"clientName,omitempty"`
}

// Mistral Chat metadata modes. "chat-key" only prepares calls actually sent
// with a CHAT (Vibe) key; "all-keys" prepares every key of the pool. Both are
// prepared before admission so the prepared body identifies the payload.
const (
	MistralChatMetadataOff     = "off"
	MistralChatMetadataChatKey = "chat-key"
	MistralChatMetadataAllKeys = "all-keys"
)

const (
	MistralCallSourceVibeCode       = "vibe_code"
	MistralClientNameVibeProgrammat = "vibe_programmatic"
)

// EffectiveChatMetadata validates the template and reports whether it may be
// applied. "off"/absent means no injection at all.
func (m Mistral) EffectiveChatMetadata() (MistralChatMetadata, bool) {
	c := m.ChatMetadata
	if c == nil || c.Mode == "" || c.Mode == MistralChatMetadataOff {
		return MistralChatMetadata{}, false
	}
	return *c, true
}

// PlanKeyForVibe reports whether the pool sends the Vibe client marker to
// Chat/Responses with Vibe keys, i.e. whether a CHAT key's usage is billed to
// vibe_budget rather than api_budget. Ranking, totals and the console read this
// one function so they cannot disagree about which window is the real balance.
func (m Mistral) PlanKeyForVibe() bool {
	_, on := m.EffectiveChatMetadata()
	return on
}

// chatMetadataError validates a submitted template. It is separate from
// normalization so a bad value is reported to the administrator rather than
// silently reset to off.
func chatMetadataError(c *MistralChatMetadata) error {
	if c == nil {
		return nil
	}
	switch c.Mode {
	case "", MistralChatMetadataOff:
		return nil
	case MistralChatMetadataChatKey, MistralChatMetadataAllKeys:
	default:
		return fmt.Errorf("mistral.chatMetadata.mode must be off, chat-key or all-keys")
	}
	if s := c.CallSource; s != "" && s != MistralCallSourceVibeCode {
		return fmt.Errorf("mistral.chatMetadata.callSource must be empty or %q", MistralCallSourceVibeCode)
	}
	if s := c.ClientName; s != "" && s != MistralClientNameVibeProgrammat {
		return fmt.Errorf("mistral.chatMetadata.clientName must be empty or %q", MistralClientNameVibeProgrammat)
	}
	return nil
}

// MistralPerformance bounds local resources, not upstream token throughput.
// An absent object preserves full detail sampling and supplies safety defaults.
type MistralPerformance struct {
	MaxBufferedMB       int `json:"maxBufferedMB"`
	MaxWaitingRequests  int `json:"maxWaitingRequests"`
	UploadTimeoutSec    int `json:"uploadTimeoutSec"`
	WriteTimeoutSec     int `json:"writeTimeoutSec"`
	DetailSamplePercent int `json:"detailSamplePercent"`
}

func (m Mistral) EffectivePerformance() MistralPerformance {
	if m.Performance != nil {
		return *m.Performance
	}
	return MistralPerformance{MaxBufferedMB: 2048, MaxWaitingRequests: 1024, UploadTimeoutSec: 60, WriteTimeoutSec: 30, DetailSamplePercent: 100}
}

func DefaultMistral() Mistral { return Mistral{BaseURL: "https://api.mistral.ai/v1"} }

// DefaultMistralPricing is what an unsaved Mistral-family pool prices with.
// Mistral serves Z.ai models under its own ids, so the global Z.ai rows
// (glm-5.x) never match these requests.
func DefaultMistralPricing() pricing.Config {
	const note = "Mistral 官方价格（2026-12-09），仅估算，非账单"
	return pricing.Config{Models: []pricing.Entry{
		{Model: "zai-glm-5-4", Currency: "USD", Input: 1.40, CachedInput: 0.14, Output: 4.40, Note: note},
		{Model: "zai-glm-5-3", Currency: "USD", Input: 1.40, CachedInput: 0.14, Output: 4.40, Note: "Mistral 公布 GLM 5.4 与 GLM 5.3 同价（2026-12-09），仅估算，非账单"},
		{Model: "zai-glm-5-3-flash", Currency: "USD", Input: 0.15, CachedInput: 0.03, Output: 0.50, Note: note},
		{Model: "deepseek-v4-1-flash-1017", Currency: "USD", Input: 0.30, CachedInput: 0.007, Output: 1.20, Note: "未在 Mistral 官方页核对，数值来自第三方价格站（2026-11-30），请核对"},
	}, Holidays: []string{}}
}

// EffectivePricing is the pool's saved price table, or the Mistral defaults.
func (m Mistral) EffectivePricing() pricing.Config {
	if m.Pricing != nil {
		return *m.Pricing
	}
	return DefaultMistralPricing()
}

// DefaultWorkspaceQuotaTTLSec is how long one workspace's successful budget
// read is reused by its other keys when nothing is configured.
const DefaultWorkspaceQuotaTTLSec = 600

// WorkspaceQuotaTTL is the effective coalescing window for workspace budgets.
func (m Mistral) WorkspaceQuotaTTL() time.Duration {
	if v := m.WorkspaceQuotaTTLSec; v != nil && *v > 0 {
		return time.Duration(*v) * time.Second
	}
	return time.Duration(DefaultWorkspaceQuotaTTLSec) * time.Second
}

func (c *Config) normalizeMistral() error {
	if err := normalizeMistralBlock("mistral", &c.Mistral); err != nil {
		return err
	}
	if err := normalizeMistralRules("mistral", &c.MistralErrorRules, &c.MistralRetryRules); err != nil {
		return err
	}
	if err := normalizeMistralBlock("mistralVip", &c.MistralVIP); err != nil {
		return err
	}
	return normalizeMistralRules("mistralVip", &c.MistralVIPErrorRules, &c.MistralVIPRetryRules)
}

func normalizeMistralBlock(name string, m *Mistral) error {
	if m.BaseURL == "" {
		m.BaseURL = DefaultMistral().BaseURL
	}
	m.BaseURL = strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	u, err := url.Parse(m.BaseURL)
	if err != nil || len(m.BaseURL) > 4096 || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !strings.HasSuffix(u.Path, "/v1") {
		return fmt.Errorf("%s.baseUrl: HTTP(S) API base must include /v1, without credentials, query or fragment", name)
	}
	if m.Quota != nil {
		if err := normalizeQuota(m.Quota); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if m.ModelSyncSec != nil && (*m.ModelSyncSec < 0 || *m.ModelSyncSec > 86400 || *m.ModelSyncSec > 0 && *m.ModelSyncSec < 60) {
		return fmt.Errorf("%s.modelSyncSec must be 0 or 60–86400", name)
	}
	if m.BindingCapacity != nil && (*m.BindingCapacity < 0 || *m.BindingCapacity > 1000000) {
		return fmt.Errorf("%s.bindingCapacity must be 0 (legacy shared) or 1–1000000", name)
	}
	switch v := m.WorkspaceQuotaTTLSec; {
	case v == nil || *v == 0:
	case *v < 0 || *v > 86400:
		return fmt.Errorf("%s.workspaceQuotaTtlSec must be 0 (default) or 1–86400", name)
	}
	if v := m.MaxSessionsPerAccount; v != nil && (*v < 0 || *v > 100000) {
		return fmt.Errorf("%s.maxSessionsPerAccount must be 0 (unlimited) or 1–100000", name)
	}
	if err := cacheRangeError(name, m.CacheRange); err != nil {
		return err
	}
	if m.Pricing != nil {
		if err := m.Pricing.Normalize(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if c := m.ChatMetadata; c != nil {
		c.Mode = strings.TrimSpace(c.Mode)
		c.CallSource = strings.TrimSpace(c.CallSource)
		c.ClientName = strings.TrimSpace(c.ClientName)
		if c.Mode == "" {
			c.Mode = MistralChatMetadataOff
		}
		// An unset call_source means the documented default, not the empty
		// string: an empty key would produce a metadata object that sends the
		// request back to the API budget it was meant to escape.
		if c.CallSource == "" {
			c.CallSource = MistralCallSourceVibeCode
		}
	}
	if err := chatMetadataError(m.ChatMetadata); err != nil {
		return err
	}
	if p := m.Performance; p != nil {
		for _, v := range []struct {
			n, lo, hi int
			name      string
		}{
			{p.MaxBufferedMB, 1, 65536, "maxBufferedMB"}, {p.MaxWaitingRequests, 0, 100000, "maxWaitingRequests"},
			{p.UploadTimeoutSec, 1, 3600, "uploadTimeoutSec"}, {p.WriteTimeoutSec, 1, 600, "writeTimeoutSec"}, {p.DetailSamplePercent, 0, 100, "detailSamplePercent"},
		} {
			if v.n < v.lo || v.n > v.hi {
				return fmt.Errorf("%s.performance.%s must be %d–%d", name, v.name, v.lo, v.hi)
			}
		}
	}
	return nil
}

func normalizeMistralRules(name string, errorRules *[]rules.ErrorRule, retryRules *[]rules.RetryRule) error {
	errors, retries := rules.DefaultMistralErrorRules(), rules.DefaultMistralRetryRules()
	// Five factory error lists have shipped: the original one (no 3800
	// service rule), the tier/capacity one (3800 first), the one that also
	// cools a spent api_budget to its reset (2303), the same list with that
	// rule in its final place, and now the one with the 1912 key-scope rule.
	// Only an exact, unmodified older list is
	// replaced; any administrator edit (notes/order/items/disabled/empty
	// included) is kept as it is.
	if *errorRules == nil || !reflect.DeepEqual(*errorRules, errors) && isShippedMistralErrorList(*errorRules) {
		*errorRules = errors
	}
	if *retryRules == nil || isShippedMistralRetryList(*retryRules) {
		*retryRules = retries
	}
	if err := rules.ValidateErrorRules(*errorRules); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := rules.ValidateRetryRules(*retryRules); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (m Mistral) ModelInterval() int {
	if m.ModelSyncSec == nil {
		return 600
	}
	return *m.ModelSyncSec
}

// WriteOnlyCredentials retains the native-key import isolation/deduplication
// marker. It no longer governs administrator display, which the user explicitly
// enabled; Mistral Responses remains stateless and has no server-side bindings.
func WriteOnlyCredentials(provider string) bool {
	return StrictResponses(provider) || IsMistralFamily(provider) || provider == ProviderDeploy
}

// The factory lists that have shipped, written out rather than derived from
// the current defaults: a derived copy would silently follow a new default
// and upgrade itself. Each was captured from the release that shipped it.
func shippedMistralErrorLists() [][]rules.ErrorRule {
	// The original list, and the same list once the service rule was
	// prepended (shipping as shippedMistralRules "before-service").
	original := []rules.ErrorRule{
		{ID: "mistral-invalid-key", Scope: rules.ScopeAccount, Action: rules.ActionHardQuarantine, DownstreamStatus: 502,
			When: rules.Match{Statuses: []int{401}}, Note: "Mistral API Key 无效或已撤销，更换后恢复"},
		{ID: "mistral-insufficient-credits", Scope: rules.ScopeAccount, Action: rules.ActionCooldown, DownstreamStatus: 503,
			When: rules.Match{Statuses: []int{402}}, Reset: &rules.Reset{Fallback: "10m", Max: "6h", Escalate: true}, Note: "余额或支出上限不足，冷却后恢复；余额未知"},
		{ID: "mistral-rate-limited", Scope: rules.ScopeAccount, Action: rules.ActionCooldown,
			When: rules.Match{Statuses: []int{429}}, Reset: &rules.Reset{Header: "Retry-After", Format: "retry-after", Fallback: "30s"}, Note: "遵守完整 Retry-After；同工作区的 Key 可能共享限额"},
		{ID: "mistral-server-error", Scope: rules.ScopeAccount, Action: rules.ActionCooldown,
			When: rules.Match{Statuses: []int{500, 502, 503, 504}}, Reset: &rules.Reset{Header: "Retry-After", Format: "retry-after", Fallback: "5s"}, Note: "上游暂时故障，短暂冷却后换号"},
	}
	service := rules.ErrorRule{ID: "mistral-service-unavailable", Scope: rules.ScopeModel, Action: rules.ActionIgnore,
		When: rules.Match{Statuses: []int{503}, BodyCodes: []string{"3800"}}, Note: "上游模型服务暂不可用，不扣账号健康；停止无收益换号，由客户端稍后重试"}
	tier := rules.ErrorRule{ID: "mistral-tier-not-allowed", Scope: rules.ScopeModel, Action: rules.ActionCooldown, DownstreamStatus: 503,
		When: rules.Match{Statuses: []int{403}, BodyCodes: []string{"1910"}}, Reset: &rules.Reset{Fallback: "24h"}, Note: "套餐不包含此模型：仅该账号×模型冷却24小时后复查，不隔离整号、不扣全局健康；资格变更后可手动恢复"}
	capacity := rules.ErrorRule{ID: "mistral-backend-out-of-capacity", Scope: rules.ScopeModel, Action: rules.ActionIgnore,
		When: rules.Match{Statuses: []int{429}, BodyCodes: []string{"3505"}}, Note: "上游后端容量不足，不是账号RPM或余额不足；不扣健康、不换号，保留429及Retry-After，由客户端退避"}
	// The tier/capacity release put 3800, 1910 and 3505 first. The api_budget
	// rule then shipped first (DefaultMistralErrorRules before the list was
	// ordered as it is now). Both orders of the four leading rules shipped.
	tierFirst := append([]rules.ErrorRule{service, tier, capacity}, original...)
	budgetFirst := append([]rules.ErrorRule{
		{ID: "mistral-api-budget-exhausted", Scope: rules.ScopeAccount, Action: rules.ActionCooldown, DownstreamStatus: 503,
			When:  rules.Match{Statuses: []int{402}, BodyCodes: []string{"2303"}},
			Reset: &rules.Reset{Fallback: "10m", Max: "24h", BudgetReset: true},
			Note:  "api_budget 用尽（402/2303）：冷却到该工作区 api_budget 的重置时间后自动恢复，不隔离账号、不扣全局健康；未读到重置时间时按最长 24 小时冷却并标注为估计值"},
	}, tierFirst...)
	budgetInPlace := append([]rules.ErrorRule{service, tier, capacity, budgetFirst[0]}, original...)
	return [][]rules.ErrorRule{{service, original[0], original[1], original[2], original[3]}, original, tierFirst, budgetFirst, budgetInPlace}
}

func isShippedMistralErrorList(rs []rules.ErrorRule) bool {
	for _, shipped := range shippedMistralErrorLists() {
		if reflect.DeepEqual(rs, shipped) {
			return true
		}
	}
	return false
}

func isShippedMistralRetryList(rs []rules.RetryRule) bool {
	request := rules.RetryRule{ID: "mistral-request-error", Decision: rules.DecisionStop,
		When: rules.Match{Statuses: []int{400, 403, 404, 405, 409, 413, 422}}, Note: "请求、模型或权限错误停止，不遍历账号"}
	service := rules.RetryRule{ID: "mistral-service-unavailable", Decision: rules.DecisionStop,
		When: rules.Match{Statuses: []int{503}, BodyCodes: []string{"3800"}}, Note: "明确的上游服务故障停止换号，避免同一失败重复等待；429保留原策略"}
	capacity := rules.RetryRule{ID: "mistral-backend-out-of-capacity", Decision: rules.DecisionStop,
		When: rules.Match{Statuses: []int{429}, BodyCodes: []string{"3505"}}, Note: "明确的后端容量不足停止本次换号；保留其他账号限流429的原有恢复策略"}
	for _, shipped := range [][]rules.RetryRule{{request}, {service, request}, {service, capacity, request}} {
		if reflect.DeepEqual(rs, shipped) {
			return true
		}
	}
	return false
}
