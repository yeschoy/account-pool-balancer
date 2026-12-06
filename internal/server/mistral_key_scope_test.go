package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/quota"
)

// The production 403 body of 2026-12-03 for a Vibe key calling zai-glm-5-4.
const mistralKeyScopeBody = `{"object":"error","message":"Model scoped-model is not available for API key with scope APIKeyScope.vibe","type":"api_key_scope_not_allowed","param":null,"code":"1912","raw_status_code":403}`

func newMistralKeyScopeEnv(t *testing.T) *mistralEnv {
	t.Helper()
	e := newMistralEnv(t)
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		// m3 is a second Vibe key ranked before the Studio key, so only the
		// scope-wide cooldown keeps the retry away from it.
		c.Accounts = []config.Account{
			{ID: "m1", RuntimeKey: "mstrl_mock_secret_1", Enabled: true, MaxConc: 1, Priority: 1},
			{ID: "m3", RuntimeKey: "mstrl_mock_secret_3", Enabled: true, MaxConc: 1, Priority: 2},
			{ID: "m2", RuntimeKey: "mstrl_mock_secret_2", Enabled: true, MaxConc: 1, Priority: 3},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.setMistralKeyType(t, "m1", "CHAT")
	e.setMistralKeyType(t, "m3", "CHAT")
	e.setMistralKeyType(t, "m2", "API")
	return e
}

func TestMistralKeyScopeDenialCoolsSameTypeKeysAndFailsOver(t *testing.T) {
	e := newMistralKeyScopeEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Authorization")
		if key != "Bearer mstrl_mock_secret_2" && strings.Contains(e.call(e.count()-1).body, `"model":"scoped-model"`) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(403)
			fmt.Fprint(w, mistralKeyScopeBody)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	body := `{"model":"scoped-model","messages":[]}`
	if st, b := e.post(t, "/v1/chat/completions", body, nil); st != 200 || e.count() != 2 || e.call(1).key != "Bearer mstrl_mock_secret_2" {
		t.Fatalf("key-scope denial did not fail over to the Studio key: status=%d calls=%d reply=%s", st, e.count(), b)
	}
	views := e.s.pool.Views(e.s.cfg.Get())
	for _, id := range []string{"m1", "m3"} {
		v := views[id]
		if v.State == nil || v.State.HardQuarantined || v.State.CooldownUntil.After(time.Now()) || v.Samples != 0 {
			t.Fatalf("%s: key-scope denial penalized the whole account: %+v", id, v)
		}
		ms := v.State.Models["scoped-model"]
		if ms == nil || ms.RuleID != mistralKeyScopeRule || ms.CooldownUntil.Before(time.Now().Add(23*time.Hour)) {
			t.Fatalf("%s: missing model cooldown: %+v", id, ms)
		}
	}
	if v := views["m2"]; v.State != nil && v.State.Models["scoped-model"] != nil {
		t.Fatalf("Studio key was cooled for a Vibe-scope refusal: %+v", v.State.Models)
	}
	if st, b := e.post(t, "/v1/chat/completions", body, nil); st != 200 || e.count() != 3 || e.call(2).key != "Bearer mstrl_mock_secret_2" {
		t.Fatalf("cooled Vibe keys were tried again: status=%d calls=%d reply=%s", st, e.count(), b)
	}
	if st, b := e.post(t, "/v1/chat/completions", `{"model":"other-model","messages":[]}`, nil); st != 200 || e.call(3).key != "Bearer mstrl_mock_secret_1" {
		t.Fatalf("model cooldown leaked to another model: status=%d reply=%s", st, b)
	}
	page, _ := e.s.logs.Query("errors", map[string]string{"provider": "mistral"}, time.Time{}, time.Time{}, 10, 0)
	if len(page.Items) != 1 {
		t.Fatalf("unexpected error count: %d", len(page.Items))
	}
	var rec errorLog
	if err := json.Unmarshal(page.Items[0], &rec); err != nil {
		t.Fatal(err)
	}
	if rec.RuleID != mistralKeyScopeRule || rec.RuleScope != "model:model" || rec.HealthAction != "none" || !rec.Switched || rec.PeersCooled != 1 {
		t.Fatalf("wrong key-scope decision: %s", page.Items[0])
	}
}

func TestMistralKeyScopeDenialExhaustedReturns503(t *testing.T) {
	e := newMistralKeyScopeEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(403)
		fmt.Fprint(w, mistralKeyScopeBody)
	})
	st, b := e.post(t, "/v1/chat/completions", `{"model":"m","messages":[]}`, nil)
	if st != 503 || !strings.Contains(b, `"code":"key_scope_not_allowed"`) || strings.Contains(b, "authentication") || strings.Contains(strings.ToLower(b), "mistral") {
		t.Fatalf("key-scope refusal surfaced as an auth failure or leaked the channel: status=%d calls=%d reply=%s", st, e.count(), b)
	}
}

func TestMistralKeyScopeUnreadTypeCoolsOnlyTheRefusingKey(t *testing.T) {
	e := newMistralKeyScopeEnv(t)
	e.s.quota.Load(map[string]*quota.Snapshot{"m1": {Mistral: &quota.MistralState{CheckedAt: time.Now()}}})
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer mstrl_mock_secret_1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(403)
			fmt.Fprint(w, mistralKeyScopeBody)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	if st, b := e.post(t, "/v1/chat/completions", `{"model":"m","messages":[]}`, nil); st != 200 {
		t.Fatalf("status=%d reply=%s", st, b)
	}
	views := e.s.pool.Views(e.s.cfg.Get())
	if views["m1"].State == nil || views["m1"].State.Models["m"] == nil {
		t.Fatal("refusing key was not cooled")
	}
	if v := views["m3"]; v.State != nil && v.State.Models["m"] != nil {
		t.Fatal("a key of unread type spread its cooldown to peers")
	}
}

// The production 403 body of 2026-12-05 for a Vibe key calling zai-glm-5-4
// over Responses: the same refusal, with the code nested under "error".
const mistralResponsesKeyScopeBody = `{"error":{"code":"1912","message":"Model scoped-model is not available for API key with scope APIKeyScope.vibe","param":null,"type":"api_key_scope_not_allowed"}}`

const mistralResponsesOK = `{"id":"reply","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1}}`

func TestMistralResponsesKeyScopeDenialFailsOver(t *testing.T) {
	e := newMistralKeyScopeEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer mstrl_mock_secret_2" {
			w.WriteHeader(403)
			fmt.Fprint(w, mistralResponsesKeyScopeBody)
			return
		}
		fmt.Fprint(w, mistralResponsesOK)
	})
	body := `{"model":"scoped-model","input":"hi"}`
	if st, b := e.post(t, "/v1/responses", body, nil); st != 200 || e.count() != 2 || e.call(1).key != "Bearer mstrl_mock_secret_2" {
		t.Fatalf("nested key-scope denial did not fail over to the Studio key: status=%d calls=%d reply=%s", st, e.count(), b)
	}
	views := e.s.pool.Views(e.s.cfg.Get())
	for _, id := range []string{"m1", "m3"} {
		if ms := views[id].State.Models["scoped-model"]; ms == nil || ms.RuleID != mistralKeyScopeRule {
			t.Fatalf("%s: missing model cooldown: %+v", id, views[id].State)
		}
	}
	if st, b := e.post(t, "/v1/responses", body, nil); st != 200 || e.count() != 3 || e.call(2).key != "Bearer mstrl_mock_secret_2" {
		t.Fatalf("cooled Vibe keys were tried again: status=%d calls=%d reply=%s", st, e.count(), b)
	}
}

func TestMistralResponsesKeyScopeExhaustedIsNotAuthFailure(t *testing.T) {
	e := newMistralKeyScopeEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(403)
		fmt.Fprint(w, mistralResponsesKeyScopeBody)
	})
	st, b := e.post(t, "/v1/responses", `{"model":"m","input":"hi"}`, nil)
	if st != 503 || !strings.Contains(b, `"code":"key_scope_not_allowed"`) || strings.Contains(b, "authentication") {
		t.Fatalf("nested key-scope refusal surfaced as an auth failure: status=%d calls=%d reply=%s", st, e.count(), b)
	}
}

func TestMistralRuleTextUnwrapsOnlyTheErrorEnvelope(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{mistralResponsesKeyScopeBody, `{"code":"1912","message":"Model scoped-model is not available for API key with scope APIKeyScope.vibe","param":null,"type":"api_key_scope_not_allowed"}`},
		{mistralKeyScopeBody, mistralKeyScopeBody},
		{`{"error":{"code":"1912"},"code":"1"}`, `{"error":{"code":"1912"},"code":"1"}`},
		{`{"error":"1912"}`, `{"error":"1912"}`},
		{`{"error":{"code":"19`, `{"error":{"code":"19`},
		{`not json`, `not json`},
	} {
		if got := mistralRuleText(tc.in); got != tc.want {
			t.Fatalf("mistralRuleText(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}
