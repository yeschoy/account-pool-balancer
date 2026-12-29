package stats

import (
	"encoding/json"
	"testing"
	"time"
)

func TestLifetimeCountsMeasuredRequestsAndSurvivesResetAndExpiry(t *testing.T) {
	s := New()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	in, cached := int64(100), int64(80)
	s.Record(Sample{Provider: "mistral", AccountID: "a1", Model: "m", Input: &in, Cached: &cached, Prompt: 100})
	s.Record(Sample{Provider: "mistral", AccountID: "a1", Model: "m", Input: &in, Prompt: 100}) // no cache measurement
	s.Record(Sample{Provider: "river", AccountID: "r1", Model: "m", Input: &in, Cached: &cached, Prompt: 200})
	s.ResetCacheRates("mistral")
	now = now.Add(48 * time.Hour) // every 24h ring expired
	if got := s.SummaryFor("mistral").Total.CacheKnownRequests; got != 0 {
		t.Fatalf("24h counters not expired: %d", got)
	}
	m := s.LifetimeFor("mistral")
	if m.Total != (CacheTally{Prompt: 100, Cached: 80, Requests: 1}) || m.Models["m"] != m.Total || m.Accounts["a1"] != m.Total {
		t.Fatalf("mistral lifetime: %+v", m)
	}
	if !m.Since.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("since: %v", m.Since)
	}
	all := s.LifetimeFor("")
	if all.Total != (CacheTally{Prompt: 300, Cached: 160, Requests: 2}) || all.Models["m"] != all.Total {
		t.Fatalf("all lifetime: %+v", all)
	}
	// Persisted through Export/Import (metadata.json) unchanged.
	b, err := json.Marshal(s.Export())
	if err != nil {
		t.Fatal(err)
	}
	var e Export
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatal(err)
	}
	restored := New()
	restored.Import(e)
	if !restored.HasLifetime() || restored.LifetimeFor("mistral").Total != m.Total || restored.LifetimeFor("").Total != all.Total {
		t.Fatal("lifetime not restored")
	}
	restored.Forget("a1")
	if _, ok := restored.LifetimeFor("mistral").Accounts["a1"]; ok || restored.LifetimeFor("mistral").Total != m.Total {
		t.Fatal("forget must drop the account entry but keep pool totals")
	}
}

func TestLifetimeMissingInOldMetadataAndSeedMerge(t *testing.T) {
	s := New()
	s.Import(Export{})
	if s.HasLifetime() {
		t.Fatal("old metadata must request a seed")
	}
	in, cached := int64(10), int64(5)
	s.Record(Sample{Provider: "x50", Model: "m", Input: &in, Cached: &cached, Prompt: 10})
	seed := NewLifetime()
	seed.Add(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "x50", "a", "m", 100, 50)
	s.SetLifetime(seed)
	got := s.LifetimeFor("x50")
	if got.Total != (CacheTally{Prompt: 110, Cached: 55, Requests: 2}) || got.Since.Year() != 2026 || got.Since.Month() != 1 {
		t.Fatalf("seed merge: %+v", got)
	}
	if s.LifetimeFor("unknown").Total != (CacheTally{}) {
		t.Fatal("unknown provider must be empty")
	}
}

func TestLifetimeModelCap(t *testing.T) {
	l := NewLifetime()
	at := time.Now()
	for i := 0; i < maxLifetimeModels+5; i++ {
		l.Add(at, "p", "", string(rune('a'+i%26))+string(rune(i)), 10, 1)
	}
	if n := len(l.Providers["p"].Models); n != maxLifetimeModels {
		t.Fatalf("models: %d", n)
	}
	if l.Providers["p"].Total.Requests != int64(maxLifetimeModels+5) {
		t.Fatal("capped models must still count in the total")
	}
}
