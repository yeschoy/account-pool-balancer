package config

import (
	"testing"

	"account-pool-balancer/internal/rules"
)

func TestTencentCloudMaaSDefaultsAndInferenceBase(t *testing.T) {
	c := Default()
	if err := c.Normalize(); err != nil {
		t.Fatalf("default config failed normalize: %v", err)
	}
	if c.TencentCloudMaaS.EffectiveBaseURL() != TencentCloudMaaSDefaultBase {
		t.Fatalf("unexpected default baseUrl: %q", c.TencentCloudMaaS.EffectiveBaseURL())
	}
	if !c.TencentCloudMaaS.EffectiveInjectPromptCacheKey() {
		t.Fatal("expected InjectPromptCacheKey default true")
	}
	if c.TencentCloudMaaS.InjectPromptCacheKeyOnMessages {
		t.Fatal("expected InjectPromptCacheKeyOnMessages default false")
	}
	if !c.TencentCloudMaaS.EffectiveInjectSessionHeader() {
		t.Fatal("expected InjectSessionHeader default true")
	}
	if c.TencentCloudMaaS.EffectivePromptCacheKeyPrefix() != "conv-" {
		t.Fatalf("unexpected prefix: %q", c.TencentCloudMaaS.EffectivePromptCacheKeyPrefix())
	}
	if c.TencentCloudMaaS.EffectiveBindingCapacity() != DefaultTencentCloudMaaSBindingCapacity {
		t.Fatalf("unexpected bindingCapacity: %d", c.TencentCloudMaaS.EffectiveBindingCapacity())
	}
	if c.ForProvider(ProviderTencentCloudMaaS).Routing.Strategy != "least-connections" {
		t.Fatalf("unexpected strategy: %q", c.ForProvider(ProviderTencentCloudMaaS).Routing.Strategy)
	}
	if c.ForProvider(ProviderTencentCloudMaaS).Routing.MaxBodyMB != 256 {
		t.Fatalf("unexpected default maxBodyMB: %d", c.ForProvider(ProviderTencentCloudMaaS).Routing.MaxBodyMB)
	}
	tcRouting := c.ForProvider(ProviderTencentCloudMaaS).Routing
	if !tcRouting.IgnoreCatalog || tcRouting.ConcurrencyWaitMs != 0 || tcRouting.HealthFilter || tcRouting.MinimumHealth != 0 || tcRouting.FirstEventSec != 600 || tcRouting.IdleSec != 3600 || tcRouting.RequestSec != 7200 {
		t.Fatalf("unexpected unconstrained tencentcloudmaas routing defaults: %+v", tcRouting)
	}
	if c.ForProvider(ProviderTencentCloudMaaS).Quota.Enabled {
		t.Fatal("expected Quota.Enabled default false for tencentcloudmaas")
	}

	// Standard /v1 serves both OpenAI and Anthropic on the same base.
	if got := c.TencentCloudMaaS.InferenceBase("chat"); got != TencentCloudMaaSDefaultBase {
		t.Fatalf("chat base = %q", got)
	}
	if got := c.TencentCloudMaaS.InferenceBase("anthropic"); got != TencentCloudMaaSDefaultBase {
		t.Fatalf("anthropic base = %q", got)
	}

	// Token Plan /plan/v3 automatically derives /plan/anthropic/v1 for Anthropic.
	c.TencentCloudMaaS.BaseURL = "https://tokenhub-intl.tencentcloudmaas.com/plan/v3"
	if got := c.TencentCloudMaaS.InferenceBase("chat"); got != "https://tokenhub-intl.tencentcloudmaas.com/plan/v3" {
		t.Fatalf("plan chat base = %q", got)
	}
	if got := c.TencentCloudMaaS.InferenceBase("anthropic"); got != "https://tokenhub-intl.tencentcloudmaas.com/plan/anthropic/v1" {
		t.Fatalf("plan anthropic base = %q", got)
	}

	// Explicit AnthropicBaseURL overrides auto-derivation.
	c.TencentCloudMaaS.AnthropicBaseURL = "https://custom.example.com/anthropic/v1"
	if got := c.TencentCloudMaaS.InferenceBase("messages"); got != "https://custom.example.com/anthropic/v1" {
		t.Fatalf("override anthropic base = %q", got)
	}
}

func TestTencentCloudMaaSValidation(t *testing.T) {
	badURL := Default()
	badURL.TencentCloudMaaS.BaseURL = "https://tokenhub-intl.tencentcloudmaas.com"
	if err := badURL.Normalize(); err == nil {
		t.Fatal("expected error for baseUrl without path")
	}

	badAnthropic := Default()
	badAnthropic.TencentCloudMaaS.AnthropicBaseURL = "ftp://tokenhub-intl.tencentcloudmaas.com/v1"
	if err := badAnthropic.Normalize(); err == nil {
		t.Fatal("expected error for non-http anthropicBaseUrl")
	}

	badPrefix := Default()
	badPrefix.TencentCloudMaaS.PromptCacheKeyPrefix = "bad prefix!"
	if err := badPrefix.Normalize(); err == nil {
		t.Fatal("expected error for invalid promptCacheKeyPrefix")
	}

	badCap := Default()
	capVal := 64
	badCap.TencentCloudMaaS.BindingCapacity = &capVal
	if err := badCap.Normalize(); err == nil {
		t.Fatal("expected error for out-of-range bindingCapacity")
	}

	badScope := Default()
	badScope.TencentCloudMaaSErrorRules = []rules.ErrorRule{{
		ID: "bad-funding", Scope: rules.ScopeFunding, Action: rules.ActionCooldown, When: rules.Match{Statuses: []int{403}}, Reset: &rules.Reset{Fallback: "60s"},
	}}
	if err := badScope.Normalize(); err == nil {
		t.Fatal("expected error for funding scope on tencentcloudmaas")
	}

	// Reserved group isolation: foreign account cannot enter tencentcloudmaas group.
	foreignGroup := Default()
	foreignGroup.Accounts = []Account{{
		ID: "a1", Provider: ProviderOpenDesign, Group: TencentCloudMaaSGroup, RuntimeKey: "sk-amr-1234567890", Enabled: true,
	}}
	if err := foreignGroup.Normalize(); err == nil {
		t.Fatal("expected error when non-tencentcloudmaas account uses reserved group")
	}
}
