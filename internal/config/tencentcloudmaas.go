package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"account-pool-balancer/internal/pricing"
	"account-pool-balancer/internal/rules"
)

const (
	// ProviderTencentCloudMaaS is the Tencent Cloud TokenHub (tencentcloudmaas)
	// account pool.
	ProviderTencentCloudMaaS = "tencentcloudmaas"

	// TencentCloudMaaSGroup is the reserved default group for this pool.
	TencentCloudMaaSGroup = ProviderTencentCloudMaaS

	// TencentCloudMaaSDefaultBase is TokenHub's Singapore (global) OpenAI &
	// Anthropic API base URL from product/1300/78941.
	TencentCloudMaaSDefaultBase = "https://tokenhub-intl.tencentcloudmaas.com/v1"

	// TencentCloudMaaSDefaultModel is the lightest Hunyuan flash model from
	// product/1300/78941 used as the fallback when the catalogue is empty.
	TencentCloudMaaSDefaultModel = "hy4-flash"

	// DefaultTencentCloudMaaSBindingCapacity is the independent session/cache
	// binding LRU capacity for TencentCloud MaaS, matching OpenCode Go.
	DefaultTencentCloudMaaSBindingCapacity = 8192

	// DefaultTencentCloudMaaSPromptCacheKeyPrefix is prepended to synthesized
	// conversation cache keys, matching product/1300/85047 ("conv-…").
	DefaultTencentCloudMaaSPromptCacheKeyPrefix = "conv-"
)

var tcmaasPrefixRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)

// TencentCloudMaaS holds the independent settings for the Tencent Cloud
// TokenHub (tencentcloudmaas) pool.
type TencentCloudMaaS struct {
	BaseURL                        string          `json:"baseUrl"`
	AnthropicBaseURL               string          `json:"anthropicBaseUrl,omitempty"`
	InjectPromptCacheKey           *bool           `json:"injectPromptCacheKey,omitempty"`
	InjectPromptCacheKeyOnMessages bool            `json:"injectPromptCacheKeyOnMessages,omitempty"`
	InjectSessionHeader            *bool           `json:"injectSessionHeader,omitempty"`
	PromptCacheKeyPrefix           string          `json:"promptCacheKeyPrefix,omitempty"`
	BindingCapacity                *int            `json:"bindingCapacity,omitempty"`
	ModelSyncSec                   int             `json:"modelSyncSec"`
	Routing                        *Routing        `json:"routing,omitempty"`
	Quota                          *Quota          `json:"quota,omitempty"`
	Pricing                        *pricing.Config `json:"pricing,omitempty"`
	DetailLog                      bool            `json:"detailLog"`
	RequestLog                     *bool           `json:"requestLog,omitempty"`
	ErrorLog                       *bool           `json:"errorLog,omitempty"`
}

func DefaultTencentCloudMaaS() TencentCloudMaaS {
	injectCache := true
	injectSess := true
	cap := DefaultTencentCloudMaaSBindingCapacity
	return TencentCloudMaaS{
		BaseURL:              TencentCloudMaaSDefaultBase,
		InjectPromptCacheKey: &injectCache,
		InjectSessionHeader:  &injectSess,
		PromptCacheKeyPrefix: DefaultTencentCloudMaaSPromptCacheKeyPrefix,
		BindingCapacity:      &cap,
		ModelSyncSec:         600,
	}
}

var tcmaasRoutingDefaults, tcmaasQuotaDefaults = func() (Routing, Quota) {
	c := Default()
	c.Routing.Strategy = "least-connections"
	c.Routing.Sticky = true
	c.Routing.FallbackHash = true
	c.Routing.ExplicitTTLSec = 3600
	c.Routing.FallbackTTLSec = 1800
	c.Routing.OnBindingBusy = "overflow"
	c.Routing.ConcurrencyWaitMs = 0
	c.Routing.HealthFilter = false
	c.Routing.MinimumHealth = 0
	c.Routing.WalletFallback = false
	c.Routing.IgnoreCatalog = true
	c.Routing.FirstEventSec = 600
	c.Routing.IdleSec = 3600
	c.Routing.RequestSec = 7200
	c.Routing.MaxBodyMB = 256
	c.Routing.DirectMaxConns = 100000
	c.Routing.ProxyMaxConns = 10000
	c.Routing.HotPoolSize = 0
	c.Routing.HotPoolMaxConcurrency = 0
	c.Routing.HotPoolMaxRPM = 0
	c.Quota.Enabled = false
	c.Quota.IntervalSec = 600
	c.Quota.StaleSec = 1800
	return c.Routing, c.Quota
}()

func (t TencentCloudMaaS) EffectiveInjectPromptCacheKey() bool {
	return t.InjectPromptCacheKey == nil || *t.InjectPromptCacheKey
}

func (t TencentCloudMaaS) EffectiveInjectSessionHeader() bool {
	return t.InjectSessionHeader == nil || *t.InjectSessionHeader
}

func (t TencentCloudMaaS) EffectivePromptCacheKeyPrefix() string {
	if p := strings.TrimSpace(t.PromptCacheKeyPrefix); p != "" {
		return p
	}
	return DefaultTencentCloudMaaSPromptCacheKeyPrefix
}

func (t TencentCloudMaaS) EffectiveBindingCapacity() int {
	if t.BindingCapacity != nil {
		return *t.BindingCapacity
	}
	return DefaultTencentCloudMaaSBindingCapacity
}

func (t TencentCloudMaaS) RequestsEnabled() bool { return t.RequestLog == nil || *t.RequestLog }
func (t TencentCloudMaaS) ErrorsEnabled() bool   { return t.ErrorLog == nil || *t.ErrorLog }
func (t TencentCloudMaaS) ModelInterval() int    { return t.ModelSyncSec }

func (t TencentCloudMaaS) EffectiveRouting() Routing {
	if t.Routing != nil {
		return *t.Routing
	}
	return tcmaasRoutingDefaults
}

func (t TencentCloudMaaS) EffectiveQuota() Quota {
	if t.Quota != nil {
		return *t.Quota
	}
	return tcmaasQuotaDefaults
}

func DefaultTencentCloudMaaSPricing() pricing.Config {
	return pricing.Config{Models: []pricing.Entry{}, Holidays: []string{}}
}

func (t TencentCloudMaaS) EffectivePricing() pricing.Config {
	if t.Pricing != nil {
		return *t.Pricing
	}
	return DefaultTencentCloudMaaSPricing()
}

// EffectiveBaseURL returns the OpenAI / Models base URL.
func (t TencentCloudMaaS) EffectiveBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(t.BaseURL), "/"); v != "" {
		return v
	}
	return TencentCloudMaaSDefaultBase
}

// InferenceBase resolves the upstream root for the requested protocol.
// Standard TokenHub endpoints serve Chat, Responses, Messages and Models under
// the same "{origin}/v1" root; Token Plan endpoints use "{origin}/plan/v3" for
// OpenAI/Models and "{origin}/plan/anthropic/v1" for Anthropic Messages.
func (t TencentCloudMaaS) InferenceBase(protocol string) string {
	base := t.EffectiveBaseURL()
	if protocol == "messages" || protocol == "anthropic" {
		if ab := strings.TrimRight(strings.TrimSpace(t.AnthropicBaseURL), "/"); ab != "" {
			return ab
		}
		if strings.HasSuffix(base, "/plan/v3") {
			return strings.TrimSuffix(base, "/plan/v3") + "/plan/anthropic/v1"
		}
	}
	return base
}

func tcmaasValidURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 4096 || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Path != "" && u.Path != "/"
}

func (c *Config) normalizeTencentCloudMaaS() error {
	t := &c.TencentCloudMaaS
	if strings.TrimSpace(t.BaseURL) == "" {
		t.BaseURL = TencentCloudMaaSDefaultBase
	}
	t.BaseURL = strings.TrimRight(strings.TrimSpace(t.BaseURL), "/")
	if !tcmaasValidURL(t.BaseURL) {
		return fmt.Errorf("tencentcloudmaas.baseUrl must be an HTTP(S) URL with path (e.g. /v1 or /plan/v3) and without credentials, query or fragment")
	}
	if strings.TrimSpace(t.AnthropicBaseURL) != "" {
		t.AnthropicBaseURL = strings.TrimRight(strings.TrimSpace(t.AnthropicBaseURL), "/")
		if !tcmaasValidURL(t.AnthropicBaseURL) {
			return fmt.Errorf("tencentcloudmaas.anthropicBaseUrl must be an HTTP(S) URL with path (e.g. /v1 or /plan/anthropic/v1) and without credentials, query or fragment")
		}
	} else {
		t.AnthropicBaseURL = ""
	}
	t.PromptCacheKeyPrefix = strings.TrimSpace(t.PromptCacheKeyPrefix)
	if t.PromptCacheKeyPrefix == "" {
		t.PromptCacheKeyPrefix = DefaultTencentCloudMaaSPromptCacheKeyPrefix
	}
	if !tcmaasPrefixRe.MatchString(t.PromptCacheKeyPrefix) {
		return fmt.Errorf("tencentcloudmaas.promptCacheKeyPrefix must be 1–32 ASCII letters, digits, ., _ or -")
	}
	if t.BindingCapacity != nil {
		if *t.BindingCapacity != 0 && (*t.BindingCapacity < 256 || *t.BindingCapacity > 65536) {
			return fmt.Errorf("tencentcloudmaas.bindingCapacity must be 0 or 256–65536")
		}
	}
	if t.ModelSyncSec != 0 && (t.ModelSyncSec < 60 || t.ModelSyncSec > 86400) {
		return fmt.Errorf("tencentcloudmaas.modelSyncSec must be 0 or 60–86400")
	}
	if t.Quota != nil {
		if err := normalizeQuota(t.Quota); err != nil {
			return fmt.Errorf("tencentcloudmaas: %w", err)
		}
	}
	if t.Pricing != nil {
		if err := t.Pricing.Normalize(); err != nil {
			return fmt.Errorf("tencentcloudmaas: %w", err)
		}
	}
	if c.TencentCloudMaaSErrorRules == nil {
		c.TencentCloudMaaSErrorRules = rules.DefaultTencentCloudMaaSErrorRules()
	}
	if c.TencentCloudMaaSRetryRules == nil {
		c.TencentCloudMaaSRetryRules = rules.DefaultTencentCloudMaaSRetryRules()
	}
	for _, r := range c.TencentCloudMaaSErrorRules {
		if r.Scope == rules.ScopeFunding {
			return fmt.Errorf("tencentcloudmaas: use account or model scope; shared billing identity is not exposed by inference keys")
		}
	}
	if err := rules.ValidateErrorRules(c.TencentCloudMaaSErrorRules); err != nil {
		return fmt.Errorf("tencentcloudmaas: %w", err)
	}
	if err := rules.ValidateRetryRules(c.TencentCloudMaaSRetryRules); err != nil {
		return fmt.Errorf("tencentcloudmaas: %w", err)
	}
	return nil
}
