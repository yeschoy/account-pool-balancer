package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"account-pool-balancer/internal/rules"
)

const (
	ProviderOpenCodeZen = "opencode-zen"
	ProviderOpenCodeGo  = "opencode-go"
)

func IsOpenCode(p string) bool { return p == ProviderOpenCodeZen || p == ProviderOpenCodeGo }

// OpenCode is additive to version 1. Anonymous access is deliberately absent.
// Bases include /v1, like every other API-key provider in this application.
type OpenCode struct {
	Enabled             bool              `json:"enabled"`
	Compatibility       bool              `json:"compatibility"`
	ZenBase             string            `json:"zenBase"`
	GoBase              string            `json:"goBase"`
	GoEgressCheckURL    string            `json:"goEgressCheckUrl"`
	GoEgressCheckSec    int               `json:"goEgressCheckSec"`
	GoPolicyCooldownSec int               `json:"goPolicyCooldownSec"`
	GoBindingCapacity   *int              `json:"goBindingCapacity,omitempty"` // nil: default 8192 independent LRU; 0: legacy shared 4096; 1–1000000: independent LRU
	CapabilitiesURL     string            `json:"capabilitiesUrl"`
	ZenDocsURL          string            `json:"zenDocsUrl"`
	GoDocsURL           string            `json:"goDocsUrl"`
	RefreshSec          int               `json:"refreshSec"`
	ZenRouting          *Routing          `json:"zenRouting,omitempty"`
	GoRouting           *Routing          `json:"goRouting,omitempty"`
	GoQuota             *Quota            `json:"goQuota,omitempty"`
	ZenFallbackGroup    string            `json:"zenFallbackGroup,omitempty"`
	GoFallbackGroup     string            `json:"goFallbackGroup,omitempty"`
	ZenProtocols        map[string]string `json:"zenProtocols"`
	GoProtocols         map[string]string `json:"goProtocols"`
	ZenProtocolBases    map[string]string `json:"zenProtocolBases"`
	GoProtocolBases     map[string]string `json:"goProtocolBases"`
	ZenErrorRules       []rules.ErrorRule `json:"zenErrorRules"`
	ZenRetryRules       []rules.RetryRule `json:"zenRetryRules"`
	GoErrorRules        []rules.ErrorRule `json:"goErrorRules"`
	GoRetryRules        []rules.RetryRule `json:"goRetryRules"`
}

// DefaultOpenCodeGoBindingCapacity gives OpenCode Go an independent session
// binding LRU so high-concurrency coding agents do not thrash the legacy
// shared 4096-entry LRU or evict other pools' bindings.
const DefaultOpenCodeGoBindingCapacity = 8192

func (o OpenCode) EffectiveGoBindingCapacity() int {
	if o.GoBindingCapacity != nil {
		return *o.GoBindingCapacity
	}
	return DefaultOpenCodeGoBindingCapacity
}

// DefaultOpenCodeGoQuota keeps OpenCode Go's /usage polling independent of the
// legacy global quota switch and defaults to a 5-minute interval so Go pools
// track 5h/weekly/monthly windows without hammering /usage every minute.
func DefaultOpenCodeGoQuota() Quota {
	return Quota{Enabled: true, IntervalSec: 300, Concurrency: 4, StaleSec: 900}
}

func (o OpenCode) EffectiveGoQuota() Quota {
	if o.GoQuota != nil {
		return *o.GoQuota
	}
	return DefaultOpenCodeGoQuota()
}

func DefaultOpenCode() OpenCode {
	return OpenCode{
		ZenBase: "https://opencode.ai/zen/v1", GoBase: "https://opencode.ai/inference/go/v1",
		CapabilitiesURL: "https://models.opencode.ai/api.json", RefreshSec: 600,
		GoEgressCheckSec: 60, GoPolicyCooldownSec: 300,
		ZenProtocols: map[string]string{}, GoProtocols: map[string]string{},
		ZenProtocolBases: map[string]string{}, GoProtocolBases: map[string]string{},
		ZenErrorRules: DefaultErrorRulesFor(ProviderOpenCodeZen), GoErrorRules: DefaultErrorRulesFor(ProviderOpenCodeGo),
		ZenRetryRules: DefaultRetryRulesFor(ProviderOpenCodeZen), GoRetryRules: DefaultRetryRulesFor(ProviderOpenCodeGo),
	}
}

func (o *OpenCode) normalize() error {
	d := DefaultOpenCode()
	for _, f := range []struct {
		p    *string
		def  string
		name string
	}{
		{&o.ZenBase, d.ZenBase, "zenBase"}, {&o.GoBase, d.GoBase, "goBase"},
		{&o.CapabilitiesURL, d.CapabilitiesURL, "capabilitiesUrl"},
		{&o.ZenDocsURL, "", "zenDocsUrl"}, {&o.GoDocsURL, "", "goDocsUrl"},
		{&o.GoEgressCheckURL, "", "goEgressCheckUrl"},
	} {
		if *f.p == "" {
			*f.p = f.def
		}
		if *f.p == "" {
			continue
		}
		*f.p = strings.TrimRight(*f.p, "/")
		if err := validateOpenCodeURL(*f.p, f.name); err != nil {
			return err
		}
	}
	if o.GoEgressCheckSec == 0 {
		o.GoEgressCheckSec = d.GoEgressCheckSec
	}
	if o.GoPolicyCooldownSec == 0 {
		o.GoPolicyCooldownSec = d.GoPolicyCooldownSec
	}
	if err := clampInt(&o.GoEgressCheckSec, 5, 3600, "opencode.goEgressCheckSec"); err != nil {
		return err
	}
	if err := clampInt(&o.GoPolicyCooldownSec, 1, 86400, "opencode.goPolicyCooldownSec"); err != nil {
		return err
	}
	if o.GoBindingCapacity != nil && (*o.GoBindingCapacity < 0 || *o.GoBindingCapacity > 1000000) {
		return errors.New("opencode.goBindingCapacity must be 0 (legacy shared) or 1–1000000")
	}
	for _, bases := range []*map[string]string{&o.ZenProtocolBases, &o.GoProtocolBases} {
		if *bases == nil {
			*bases = map[string]string{}
		}
		for protocol, base := range *bases {
			if protocol != "chat" && protocol != "responses" && protocol != "messages" && protocol != "generate" {
				return errors.New("opencode: unknown protocol base")
			}
			base = strings.TrimRight(base, "/")
			field := "protocolBases"
			if protocol == "generate" {
				field = "generateProtocolBase"
			}
			if err := validateOpenCodeURL(base, field); err != nil {
				return err
			}
			(*bases)[protocol] = base
		}
	}
	if o.RefreshSec == 0 {
		o.RefreshSec = d.RefreshSec
	}
	if err := clampInt(&o.RefreshSec, 60, 86400, "opencode.refreshSec"); err != nil {
		return err
	}
	if o.GoQuota != nil {
		if err := normalizeQuota(o.GoQuota); err != nil {
			return fmt.Errorf("opencode.goQuota: %w", err)
		}
	}
	for _, p := range []*map[string]string{&o.ZenProtocols, &o.GoProtocols} {
		if *p == nil {
			*p = map[string]string{}
		}
		if len(*p) > 10000 {
			return errors.New("opencode: too many protocol overrides")
		}
		for m, v := range *p {
			if strings.TrimSpace(m) == "" || len(m) > 256 || (v != "chat" && v != "responses" && v != "messages" && v != "generate") {
				return errors.New("opencode: protocol override requires a model and chat, responses, messages or generate")
			}
		}
	}
	if o.ZenErrorRules == nil {
		o.ZenErrorRules = d.ZenErrorRules
	}
	if o.GoErrorRules == nil {
		o.GoErrorRules = d.GoErrorRules
	}
	if o.ZenRetryRules == nil {
		o.ZenRetryRules = d.ZenRetryRules
	}
	if o.GoRetryRules == nil {
		o.GoRetryRules = d.GoRetryRules
	}
	for _, p := range []*[]rules.ErrorRule{&o.ZenErrorRules, &o.GoErrorRules} {
		if err := rules.ValidateErrorRules(*p); err != nil {
			return fmt.Errorf("opencode: %w", err)
		}
	}
	for _, p := range []*[]rules.RetryRule{&o.ZenRetryRules, &o.GoRetryRules} {
		if err := rules.ValidateRetryRules(*p); err != nil {
			return fmt.Errorf("opencode: %w", err)
		}
	}
	return nil
}

func validateOpenCodeURL(raw, field string) error {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 4096 || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("opencode.%s: invalid URL (credentials, query and fragment are forbidden)", field)
	}
	if (field == "zenBase" || field == "goBase" || field == "protocolBases") && !strings.HasSuffix(u.Path, "/v1") {
		return fmt.Errorf("opencode.%s: API base must include /v1", field)
	}
	if field == "generateProtocolBase" && !strings.HasSuffix(u.Path, "/v1") && !strings.HasSuffix(u.Path, "/v1beta") {
		return fmt.Errorf("opencode.protocolBases: generate API base must include /v1 or /v1beta")
	}
	return nil
}

func (o OpenCode) ProtocolBases(provider string) map[string]string {
	if provider == ProviderOpenCodeGo {
		return o.GoProtocolBases
	}
	return o.ZenProtocolBases
}

// InferenceBase uses only administrator-validated addresses. Public model
// metadata must never redirect credential-bearing requests to arbitrary URLs.
func (c *Config) InferenceBase(a Account, protocol string) string {
	if IsOpenCode(a.Provider) {
		if base := c.OpenCode.ProtocolBases(a.Provider)[protocol]; base != "" {
			return base
		}
	}
	// Model Studio serves Chat Completions and Anthropic Messages on
	// different roots of the same plan host (see ModelStudioEndpoint).
	if a.Provider == ProviderModelStudio {
		return c.ModelStudioInferenceBase(a, protocol)
	}
	if a.Provider == ProviderTencentCloudMaaS {
		return c.TencentCloudMaaS.InferenceBase(protocol)
	}
	if a.Provider == ProviderFactory {
		base := c.Factory.EffectiveInferenceBase()
		switch protocol {
		case "messages", "anthropic":
			return base + "/api/llm/a/v1"
		case "generate":
			return base + "/api/llm/g/v1"
		case "embeddings":
			return base + "/api/llm/o/v1"
		default:
			return base + "/api/llm/o/v1"
		}
	}
	return c.RuntimeBase(a)
}

// ForProvider keeps immutable account/config slices but selects independent
// routing settings. Nil means inherit the existing global routing contract.
func (c *Config) ForProvider(provider string) *Config {
	var r *Routing
	switch provider {
	case ProviderTencentCloudMaaS:
		out := *c
		out.Routing, out.Quota, out.Pricing = c.TencentCloudMaaS.EffectiveRouting(), c.TencentCloudMaaS.EffectiveQuota(), c.TencentCloudMaaS.EffectivePricing()
		return &out
	case ProviderX50:
		out := *c
		out.Routing, out.Quota, out.Pricing = c.X50.EffectiveRouting(), c.X50.EffectiveQuota(), c.X50.EffectivePricing()
		return &out
	case ProviderALTAPI:
		out := *c
		out.Routing, out.Quota = c.ALTAPI.EffectiveRouting(), c.ALTAPI.EffectiveQuota()
		out.Pricing = c.ALTAPI.EffectivePricing()
		return &out
	case ProviderFactory:
		out := *c
		out.Routing, out.Quota, out.Pricing = c.Factory.EffectiveRouting(), c.Factory.EffectiveQuota(), c.Factory.EffectivePricing()
		return &out
	case ProviderDeploy:
		out := *c
		out.Routing, out.Quota = c.Deploy.EffectiveRouting(), c.Deploy.EffectiveQuota()
		out.Pricing = c.Deploy.EffectivePricing()
		return &out
	case ProviderMistral:
		out := *c
		if c.Mistral.Routing != nil {
			out.Routing = *c.Mistral.Routing
		}
		if c.Mistral.Quota != nil {
			out.Quota = *c.Mistral.Quota
		}
		out.Pricing = c.Mistral.EffectivePricing()
		return &out
	case ProviderMistralVIP:
		// Until saved, the VIP pool keeps sessions on their account longer and
		// waits for a busy bound account before overflowing, because a moved
		// session loses its upstream prompt cache.
		//
		// The VIP block also takes the Mistral block's place, so the shared
		// adapters' cfg.Mistral reads see the VIP settings. A VIP-scoped
		// config therefore must never be used for an original-pool account.
		out := *c
		out.Mistral = c.MistralVIP
		if c.MistralVIP.Routing != nil {
			out.Routing = *c.MistralVIP.Routing
		} else {
			out.Routing.Sticky = true
			out.Routing.OnBindingBusy = "wait-overflow"
			out.Routing.ConcurrencyWaitMs = 30000
			out.Routing.ExplicitTTLSec = 3600
			out.Routing.FallbackTTLSec = 1800
		}
		if c.MistralVIP.Quota != nil {
			out.Quota = *c.MistralVIP.Quota
		}
		out.Pricing = c.MistralVIP.EffectivePricing()
		return &out
	case ProviderModelStudio:
		// Model Studio has its own routing and quota blocks. Until the
		// administrator saves them this pool inherits the global values,
		// which (unlike Token Harbor) is the plain legacy behaviour: nothing
		// here overrides sticky/busy policy.
		out := *c
		if c.ModelStudio.Routing != nil {
			out.Routing = *c.ModelStudio.Routing
		}
		if c.ModelStudio.Quota != nil {
			out.Quota = *c.ModelStudio.Quota
		}
		return &out
	case ProviderOpenCodeZen:
		r = c.OpenCode.ZenRouting
	case ProviderOpenCodeGo:
		out := *c
		if c.OpenCode.GoRouting != nil {
			out.Routing = *c.OpenCode.GoRouting
		}
		out.Quota = c.OpenCode.EffectiveGoQuota()
		return &out
	case ProviderTokenHarbor:
		r = c.TokenHarbor.Routing
		if r == nil {
			out := *c
			out.Routing.Sticky = true
			out.Routing.OnBindingBusy = "reject"
			return &out
		}
	}
	if r == nil {
		return c
	}
	out := *c
	out.Routing = *r
	return &out
}

// FallbackGroup is an explicit administrator-granted cross-tier route. Empty
// means strict tier isolation; caller-supplied group names are never used.
func (o OpenCode) FallbackGroup(provider string) string {
	if provider == ProviderOpenCodeZen {
		return o.ZenFallbackGroup
	}
	if provider == ProviderOpenCodeGo {
		return o.GoFallbackGroup
	}
	return ""
}

func (o OpenCode) Protocol(provider, model string) string {
	if provider == ProviderOpenCodeGo {
		return o.GoProtocols[model]
	}
	return o.ZenProtocols[model]
}
