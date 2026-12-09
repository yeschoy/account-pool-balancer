package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/pricing"
)

func TestMistralPoolsPriceTheirOwnModels(t *testing.T) {
	e := newMistralEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000000,"completion_tokens":1000000,"total_tokens":2000000,"prompt_tokens_details":{"cached_tokens":500000}}}`)
	})
	if st, b := e.post(t, "/v1/chat/completions", `{"model":"zai-glm-5-4","messages":[]}`, nil); st != 200 {
		t.Fatalf("%d %s", st, b)
	}
	logs, _ := e.s.logs.Query("requests", map[string]string{"provider": "mistral"}, time.Time{}, time.Time{}, 10, 0)
	if len(logs.Items) != 1 {
		t.Fatal("missing request log")
	}
	var rec requestLog
	_ = json.Unmarshal(logs.Items[0], &rec)
	// 0.5M uncached × 1.40 + 0.5M cached × 0.14 + 1M output × 4.40
	if rec.Cost == nil || math.Abs(*rec.Cost-5.17) > 1e-9 || rec.Currency != "USD" {
		t.Fatalf("GLM 5.4 request not priced from the Mistral table: cost=%v currency=%q", rec.Cost, rec.Currency)
	}
	sum := e.s.stats.SummaryFor(config.ProviderMistral)
	if math.Abs(sum.Total.CostUSD-5.17) > 1e-9 {
		t.Fatalf("overview cost = %v, want 5.17", sum.Total.CostUSD)
	}
}

func TestMistralPricingSettingsAreIndependent(t *testing.T) {
	e := newMistralEnv(t)
	before := e.s.cfg.Get()
	for _, prov := range []string{config.ProviderMistral, config.ProviderMistralVIP} {
		w := httptest.NewRecorder()
		e.s.apiSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings?provider="+prov, nil))
		var got struct {
			Settings settingsDoc `json:"settings"`
			Defaults struct {
				Pricing []pricing.Entry `json:"pricing"`
			} `json:"defaults"`
		}
		if json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatal("invalid settings")
		}
		want := config.DefaultMistralPricing().Models
		if !reflect.DeepEqual(got.Settings.Pricing.Models, want) || !reflect.DeepEqual(got.Defaults.Pricing, want) {
			t.Fatalf("%s does not show the Mistral price table", prov)
		}
	}
	w := httptest.NewRecorder()
	e.s.apiSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings?provider=mistral-vip", nil))
	var resp struct {
		Settings settingsDoc `json:"settings"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	doc := resp.Settings
	doc.Pricing.Models = []pricing.Entry{{Model: "zai-glm-5-3-flash", Currency: "USD", Input: 9, CachedInput: 1, Output: 9}}
	raw, _ := json.Marshal(doc)
	w = httptest.NewRecorder()
	e.s.apiSaveSettings(w, httptest.NewRequest(http.MethodPut, "/api/settings?provider=mistral-vip", bytes.NewReader(raw)))
	if w.Code != 200 {
		t.Fatalf("save failed: %s", w.Body)
	}
	check := func() {
		t.Helper()
		c := e.s.cfg.Get()
		if !reflect.DeepEqual(c.Pricing, before.Pricing) {
			t.Fatal("VIP price save replaced the global table")
		}
		if !reflect.DeepEqual(c.ForProvider(config.ProviderMistral).Pricing, config.DefaultMistralPricing()) {
			t.Fatal("VIP price save changed the original Mistral pool")
		}
		vip := c.ForProvider(config.ProviderMistralVIP).Pricing
		if len(vip.Models) != 1 || vip.Models[0].Input != 9 {
			t.Fatal("VIP price table not saved")
		}
	}
	check()
	if err := e.s.cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestEstimateLogCostsFillsOnlyUnpricedUsage(t *testing.T) {
	cfg := config.Default()
	n := func(v int64) *int64 { return &v }
	priced := 1.0
	ts := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	recs := []requestLog{
		{TS: ts, Provider: config.ProviderMistralVIP, Model: "zai-glm-5-3-flash", InboundProtocol: "openai", InputTokens: n(1000000), CachedTokens: n(1000000), OutputTokens: n(0)},
		{TS: ts, Provider: config.ProviderMistral, Model: "zai-glm-5-4", InputTokens: n(10), Cost: &priced, Currency: "USD"},
		{TS: ts, Provider: config.ProviderMistral, Model: "zai-glm-5-4"},
		{TS: ts, Provider: config.ProviderMistral, Model: "unknown-model", InputTokens: n(10)},
	}
	items := make([]json.RawMessage, len(recs))
	for i := range recs {
		items[i], _ = json.Marshal(recs[i])
	}
	estimateLogCosts(cfg, items)
	var out []map[string]any
	for _, it := range items {
		var m map[string]any
		_ = json.Unmarshal(it, &m)
		out = append(out, m)
	}
	if c, _ := out[0]["cost"].(float64); math.Abs(c-0.03) > 1e-9 || out[0]["currency"] != "USD" || out[0]["costEstimated"] != true {
		t.Fatalf("unpriced Flash record not estimated: %v", out[0])
	}
	if out[1]["cost"] != 1.0 || out[1]["costEstimated"] != nil {
		t.Fatal("record priced when served was re-priced")
	}
	if out[2]["cost"] != nil || out[3]["cost"] != nil {
		t.Fatal("record without usage or price got a cost")
	}
}
