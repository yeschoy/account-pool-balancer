package config

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestOpenCodeMigrationAndIsolation(t *testing.T) {
	old := Default()
	old.OpenCode = OpenCode{}
	old.Accounts = []Account{{ID: "old", RuntimeKey: "sk-amr-old-key", Group: "default", Enabled: true}}
	b, _ := json.Marshal(old)
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	if c.OpenCode.Enabled || c.OpenCode.Compatibility || c.OpenCode.GoBase != "https://opencode.ai/inference/go/v1" || c.Accounts[0].Provider != ProviderOpenDesign {
		t.Fatalf("migration changed old semantics: %+v", c.OpenCode)
	}
	for _, p := range []string{ProviderOpenCodeZen, ProviderOpenCodeGo} {
		if ResolveProvider(p, "sk-overlapping-prefix") != p || ResolveProvider(p, "rv_overlapping-prefix") != p {
			t.Fatal("opaque key overridden by prefix")
		}
		if !ValidRuntimeKeyFor(p, "opaque-key") || ValidRuntimeKeyFor(p, "opaque key") {
			t.Fatal("invalid token acceptance")
		}
		c.Accounts = append(c.Accounts, Account{ID: p, Provider: p, RuntimeKey: "sk-" + p, Enabled: true})
		c.ClientKeys = append(c.ClientKeys, ClientKey{ID: p, Group: p, Provider: p, KeyHash: HashKey(p), Enabled: true})
	}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	for _, a := range c.Accounts[1:] {
		if a.Group != a.Provider {
			t.Fatalf("not isolated %+v", a)
		}
	}
	c.Accounts[2].Group = c.Accounts[1].Group
	if c.Normalize() == nil {
		t.Fatal("mixed tier group accepted")
	}
}

func TestOpenCodeValidatedSettingsAndIndependentRouting(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	before := s.Get()
	if _, err := s.Update(-1, func(c *Config) error { c.OpenCode.GoBase = "https://user:secret@example.com/v1"; return nil }); err == nil {
		t.Fatal("credentialed URL accepted")
	}
	if s.Get() != before {
		t.Fatal("invalid update changed config")
	}
	for _, base := range []string{"https://example.com", "https://example.com/v1beta", "https://user:secret@example.com/v1", "https://example.com/v1?key=secret"} {
		if _, err := s.Update(-1, func(c *Config) error { c.OpenCode.GoProtocolBases = map[string]string{"messages": base}; return nil }); err == nil {
			t.Fatal("invalid protocol base accepted")
		}
	}
	if _, err := s.Update(-1, func(c *Config) error {
		c.OpenCode.GoProtocolBases = map[string]string{"generate": "https://opencode.ai/inference/go/google/v1beta"}
		c.OpenCode.GoProtocols = map[string]string{"gemini-4-argon": "generate"}
		return nil
	}); err != nil {
		t.Fatalf("valid generate v1beta base rejected: %v", err)
	}
	if _, err := s.Update(-1, func(c *Config) error {
		c.OpenCode.GoProtocolBases = map[string]string{"generate": "https://opencode.ai/inference/go/google/v2"}
		return nil
	}); err == nil {
		t.Fatal("invalid generate protocol base accepted")
	}
	_, err = s.Update(-1, func(c *Config) error { r := c.Routing; r.Strategy = "ordered"; c.OpenCode.GoRouting = &r; return nil })
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	if c.Routing.Strategy != "smart" || c.ForProvider(ProviderOpenCodeGo).Routing.Strategy != "ordered" || c.ForProvider(ProviderOpenCodeZen).Routing.Strategy != "smart" {
		t.Fatal("routing leaked")
	}
	if _, err := s.Update(-1, func(c *Config) error { c.OpenCode.GoRouting.Strategy = "not-a-strategy"; return nil }); err == nil {
		t.Fatal("invalid independent routing accepted")
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if s.Get().ForProvider(ProviderOpenCodeGo).Routing.Strategy != "ordered" {
		t.Fatal("routing not persisted")
	}
}

func TestOpenCodeSourceIndexMatchesAndDetectsMutations(t *testing.T) {
	c := Default()
	c.OpenCode.Enabled = true
	c.OpenCode.GoEgressCheckURL = "https://example.com/egress"
	c.OpenCode.GoProtocolBases = map[string]string{
		"chat":     "https://opencode.ai/inference/go/v1",
		"generate": "https://opencode.ai/inference/go/google/v1beta",
	}
	c.Accounts = []Account{{
		ID:         "go1",
		Provider:   ProviderOpenCodeGo,
		RuntimeKey: "go-key-1",
		ProxyURL:   "http://127.0.0.1:8080",
		EgressIP:   "203.0.113.10",
		Enabled:    true,
	}}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	base := c.OpenCodeSource(c.Accounts[0])
	if base == "" {
		t.Fatal("empty OpenCodeSource")
	}
	// Clone has no index until Normalize; output must match indexed version identically.
	unindexed := c.Clone()
	if got := unindexed.OpenCodeSource(unindexed.Accounts[0]); got != base {
		t.Fatalf("indexed=%s unindexed=%s", base, got)
	}

	// Mutating any source-affecting field in place (as tests do) must invalidate the cached digest.
	mutations := []struct {
		name string
		fn   func(*Config)
	}{
		{"RuntimeKey", func(x *Config) { x.Accounts[0].RuntimeKey = "go-key-2" }},
		{"ProxyURL", func(x *Config) { x.Accounts[0].ProxyURL = "http://127.0.0.1:8081" }},
		{"EgressIP", func(x *Config) { x.Accounts[0].EgressIP = "203.0.113.11" }},
		{"GoBase", func(x *Config) { x.OpenCode.GoBase = "https://example.com/v1" }},
		{"GoProtocolBases", func(x *Config) { x.OpenCode.GoProtocolBases["generate"] = "https://example.com/v1beta" }},
		{"CapabilitiesURL", func(x *Config) { x.OpenCode.CapabilitiesURL = "https://example.com/cap" }},
		{"GoDocsURL", func(x *Config) { x.OpenCode.GoDocsURL = "https://example.com/docs" }},
		{"GoEgressCheckURL", func(x *Config) { x.OpenCode.GoEgressCheckURL = "https://example.com/ip" }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			mut := c.Clone()
			if err := mut.Normalize(); err != nil {
				t.Fatal(err)
			}
			tc.fn(mut)
			got := mut.OpenCodeSource(mut.Accounts[0])
			want := computeOpenCodeSource(mut, mut.Accounts[0]).hash
			if got != want || got == base {
				t.Fatalf("mutation %s not detected: got=%s want=%s base=%s", tc.name, got, want, base)
			}
		})
	}
}

func TestOpenCodeGoQuotaIndependentDefaultsAndPersistence(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(-1, func(c *Config) error {
		c.Quota = Quota{Enabled: false, IntervalSec: 60, Concurrency: 2, StaleSec: 900}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	goQ := c.ForProvider(ProviderOpenCodeGo).Quota
	if !goQ.Enabled || goQ.IntervalSec != 300 || goQ.Concurrency != 4 || goQ.StaleSec != 900 {
		t.Fatalf("unexpected default OpenCode Go quota: %+v", goQ)
	}
	if c.Quota.Enabled || c.ForProvider(ProviderOpenCodeZen).Quota.Enabled {
		t.Fatal("default Go quota leaked into global or Zen quota")
	}

	custom := Quota{Enabled: true, IntervalSec: 600, Concurrency: 3, StaleSec: 1800}
	if _, err := s.Update(-1, func(c *Config) error {
		q := custom
		c.OpenCode.GoQuota = &q
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(-1, func(c *Config) error {
		q := Quota{Enabled: true, IntervalSec: 5, Concurrency: 2, StaleSec: 900}
		c.OpenCode.GoQuota = &q
		return nil
	}); err == nil {
		t.Fatal("invalid opencode.goQuota.intervalSec accepted")
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	reloaded := s.Get()
	if reloaded.ForProvider(ProviderOpenCodeGo).Quota != custom {
		t.Fatalf("reloaded Go quota mismatch: %+v", reloaded.ForProvider(ProviderOpenCodeGo).Quota)
	}
	if reloaded.Quota.Enabled || reloaded.Quota.IntervalSec != 60 {
		t.Fatalf("global quota mutated: %+v", reloaded.Quota)
	}
}
