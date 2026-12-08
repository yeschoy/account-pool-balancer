package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestMistralVIPIdentity(t *testing.T) {
	key := "mstrl_vipexample1234"
	if !KnownProvider(ProviderMistralVIP) || GroupForProvider(ProviderMistralVIP) != MistralVIPGroup || !WriteOnlyCredentials(ProviderMistralVIP) {
		t.Fatal("VIP pool not registered")
	}
	if !IsMistralFamily(ProviderMistralVIP) || !IsMistralFamily(ProviderMistral) || IsMistralFamily(ProviderDeploy) {
		t.Fatal("family check")
	}
	if ResolveProvider(ProviderMistralVIP, key) != ProviderMistralVIP || ResolveProvider("", key) != ProviderMistral {
		t.Fatal("only an explicit declaration may select the VIP pool")
	}
	if !ValidRuntimeKeyFor(ProviderMistralVIP, "opaque-mistral-key") || ValidRuntimeKeyFor(ProviderMistralVIP, "short") {
		t.Fatal("VIP keys follow the Mistral shape")
	}
	c := Default()
	if c.RuntimeBase(Account{Provider: ProviderMistralVIP}) != DefaultMistral().BaseURL {
		t.Fatal("VIP base")
	}
	c.MistralVIP.BaseURL = "https://vip.example/v1"
	if c.RuntimeBase(Account{Provider: ProviderMistralVIP}) != "https://vip.example/v1" || c.RuntimeBase(Account{Provider: ProviderMistral}) != DefaultMistral().BaseURL {
		t.Fatal("VIP base must be its own block")
	}
}

func TestMistralVIPRoutingDefaultsAndIsolation(t *testing.T) {
	c := Default()
	got := c.ForProvider(ProviderMistralVIP).Routing
	if !got.Sticky || got.OnBindingBusy != "wait-overflow" || got.ConcurrencyWaitMs != 30000 || got.ExplicitTTLSec != 3600 || got.FallbackTTLSec != 1800 {
		t.Fatalf("unsaved VIP routing = %+v", got)
	}
	if m := c.ForProvider(ProviderMistral).Routing; m.OnBindingBusy != "overflow" || m.ConcurrencyWaitMs != 2000 {
		t.Fatal("original Mistral routing changed")
	}
	r := c.Routing
	r.Strategy = "ordered"
	r.OnBindingBusy = "reject"
	c.MistralVIP.Routing = &r
	if got := c.ForProvider(ProviderMistralVIP).Routing; got.Strategy != "ordered" || got.OnBindingBusy != "reject" {
		t.Fatal("saved VIP routing ignored")
	}
	errR, retR := c.RulesFor(ProviderMistralVIP)
	mErr, mRet := c.RulesFor(ProviderMistral)
	if !reflect.DeepEqual(errR, mErr) || !reflect.DeepEqual(retR, mRet) {
		t.Fatal("VIP rules default to the Mistral lists")
	}
	c.MistralVIPRetryRules = c.MistralVIPRetryRules[:1]
	if _, ret := c.RulesFor(ProviderMistral); len(ret) == 1 {
		t.Fatal("VIP rule edit leaked into Mistral")
	}
}

func TestMistralVIPAccountsNeedOwnGroup(t *testing.T) {
	c := Default()
	c.Accounts = []Account{{ID: "v", Provider: ProviderMistralVIP, RuntimeKey: "mstrl_vipexample1234", Enabled: true}}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	if c.Accounts[0].Group != MistralVIPGroup || c.GroupPool(MistralVIPGroup) != ProviderMistralVIP {
		t.Fatalf("group %q", c.Accounts[0].Group)
	}
	c.Accounts = append(c.Accounts, Account{ID: "m", Provider: ProviderMistral, RuntimeKey: "mstrl_other1234567", Group: MistralVIPGroup, Enabled: true})
	if err := c.Normalize(); err == nil {
		t.Fatal("a Mistral account must not join the VIP group")
	}
	c.Accounts = []Account{{ID: "v", Provider: ProviderMistralVIP, RuntimeKey: "mstrl_vipexample1234", Group: MistralGroup, Enabled: true}}
	if err := c.Normalize(); err == nil {
		t.Fatal("a VIP account must not join the Mistral group")
	}
}

func TestMistralVIPCacheRangeConfig(t *testing.T) {
	c := Default()
	if d := c.MistralVIP.EffectiveCacheRange(); d.Enabled || d.WindowMin != 30 || d.MinRequests != 5 || d.RealRounds != 2 || d.LowPercent != 80 || d.HighPercent != 85 {
		t.Fatalf("defaults %+v", d)
	}
	if !c.MistralVIP.EffectiveDeprioritizeDropping() || c.MistralVIP.EffectiveMaxSessionsPerAccount() != 0 {
		t.Fatal("real-cache defaults")
	}
	for _, bad := range []MistralCacheRange{
		{WindowMin: 0, LowPercent: 80, HighPercent: 85},
		{WindowMin: 30, LowPercent: 86, HighPercent: 85},
		{WindowMin: 30, LowPercent: 80, HighPercent: 100},
		{WindowMin: 30, LowPercent: 0, HighPercent: 85},
		{WindowMin: 30, MinRequests: -1, LowPercent: 80, HighPercent: 85},
		{WindowMin: 30, LowPercent: 80, HighPercent: 85, MaxRoundPercent: 79},
		{WindowMin: 30, LowPercent: 80, HighPercent: 85, MaxRoundPercent: 101},
	} {
		c := Default()
		b := bad
		c.MistralVIP.CacheRange = &b
		if err := c.Normalize(); err == nil || !strings.Contains(err.Error(), "mistralVip.cacheRange") {
			t.Fatalf("%+v accepted: %v", bad, err)
		}
	}
	cr := DefaultMistralCacheRange()
	cr.Enabled = true
	n := 3
	c.MistralVIP.CacheRange, c.MistralVIP.MaxSessionsPerAccount = &cr, &n
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(c)
	var back Config
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if err := back.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !back.MistralVIP.EffectiveCacheRange().Enabled || back.MistralVIP.EffectiveMaxSessionsPerAccount() != 3 || back.Mistral.CacheRange != nil {
		t.Fatal("VIP settings did not round-trip in their own block")
	}
	// a config written before the VIP pool starts with its defaults
	var old Config
	if err := json.Unmarshal([]byte(`{"version":1}`), &old); err != nil {
		t.Fatal(err)
	}
	_ = old.normalizeMistral()
	if old.MistralVIP.BaseURL != DefaultMistral().BaseURL || len(old.MistralVIPErrorRules) == 0 || len(old.MistralVIPRetryRules) == 0 {
		t.Fatal("old config has no VIP defaults")
	}
}

func TestMistralVIPSharesKeysWithMistralOnce(t *testing.T) {
	const key = "mstrl_sharedexample1234"
	c := Default()
	c.Accounts = []Account{
		{ID: "m", Provider: ProviderMistral, RuntimeKey: key, Enabled: true},
		{ID: "v", Provider: ProviderMistralVIP, RuntimeKey: key, Enabled: true},
	}
	if err := c.Normalize(); err != nil {
		t.Fatalf("the VIP pool must be able to reuse a Mistral key: %v", err)
	}
	if c.Accounts[0].Provider != ProviderMistral || c.Accounts[1].Provider != ProviderMistralVIP || c.Accounts[1].Group != MistralVIPGroup {
		t.Fatalf("shared key moved pools: %+v", c.Accounts)
	}
	for _, p := range []string{ProviderMistral, ProviderMistralVIP} {
		c.Accounts = []Account{{ID: "a", Provider: p, RuntimeKey: key, Enabled: true}, {ID: "b", Provider: p, RuntimeKey: key, Enabled: true}}
		if err := c.Normalize(); err == nil {
			t.Fatalf("a key twice inside %s was accepted", p)
		}
	}
	c.Accounts = []Account{{ID: "a", RuntimeKey: key, Enabled: true}, {ID: "b", Provider: ProviderMistral, RuntimeKey: key, Enabled: true}}
	if err := c.Normalize(); err == nil {
		t.Fatal("an undeclared mstrl_ key resolves to Mistral and must still collide there")
	}
}
