package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
)

func TestGoOpenCodeSessionHeaderPriorityAndSafePassthrough(t *testing.T) {
	e := newGoGatewayEnv(t)
	var mu sync.Mutex
	var upstreamSessions []string
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamSessions = append(upstreamSessions, r.Header.Get("X-Opencode-Session"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, ocReply(opencode.Chat))
	}

	// 1. Caller sends a strong x-opencode-session alongside another session header:
	// x-opencode-session wins as the routing session key AND is preserved verbatim upstream.
	body := `{"model":"chat","messages":[{"role":"user","content":"turn 1"}],"max_tokens":16}`
	h1 := map[string]string{
		"X-Opencode-Session": "ses_real_client_01",
		"X-Session-Id":       "other-header-a",
	}
	if st, b, _ := e.post(t, config.ProviderOpenCodeGo, "/v1/chat/completions", body, h1); st != 200 {
		t.Fatalf("%d %s", st, b)
	}
	// Flip priorities so losing sticky binding would route to go2.
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.Accounts {
			if c.Accounts[i].ID == "go2" {
				c.Accounts[i].Priority = 0
			}
			if c.Accounts[i].ID == "go1" {
				c.Accounts[i].Priority = 90
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Same x-opencode-session with a DIFFERENT X-Session-Id must still hit go1 and send ses_real_client_01.
	h2 := map[string]string{
		"X-Opencode-Session": "ses_real_client_01",
		"X-Session-Id":       "other-header-b",
	}
	if st, b, _ := e.post(t, config.ProviderOpenCodeGo, "/v1/chat/completions", body, h2); st != 200 {
		t.Fatalf("%d %s", st, b)
	}

	// 2. Short/low-entropy x-opencode-session ("test") is NOT forwarded raw to upstream;
	// gateway synthesizes a scoped apb-... session ID instead.
	hShort := map[string]string{"X-Opencode-Session": "test"}
	if st, b, _ := e.post(t, config.ProviderOpenCodeGo, "/v1/chat/completions", body, hShort); st != 200 {
		t.Fatalf("%d %s", st, b)
	}

	e.mu.Lock()
	keys := append([]string(nil), e.keys...)
	e.mu.Unlock()
	if len(keys) != 3 || keys[0] != keys[1] {
		t.Fatalf("x-opencode-session did not take sticky priority over X-Session-Id: %v", keys)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(upstreamSessions) != 3 {
		t.Fatalf("unexpected upstream call count: %d", len(upstreamSessions))
	}
	if upstreamSessions[0] != "ses_real_client_01" || upstreamSessions[1] != "ses_real_client_01" {
		t.Fatalf("expected verbatim x-opencode-session passthrough, got %q and %q", upstreamSessions[0], upstreamSessions[1])
	}
	if upstreamSessions[2] == "test" || !strings.HasPrefix(upstreamSessions[2], "apb-") {
		t.Fatalf("expected short x-opencode-session to be hashed to apb-..., got %q", upstreamSessions[2])
	}
}

func TestHotPoolRoutingConfigValidationAndRoundTrip(t *testing.T) {
	c := config.Default()
	r := c.Routing
	r.HotPoolSize = 10
	r.HotPoolMaxConcurrency = 4
	r.HotPoolMaxRPM = 250
	c.OpenCode.GoRouting = &r
	if err := c.Normalize(); err != nil {
		t.Fatalf("valid hot-pool config rejected: %v", err)
	}
	got := c.ForProvider(config.ProviderOpenCodeGo).Routing
	if got.HotPoolSize != 10 || got.HotPoolMaxConcurrency != 4 || got.HotPoolMaxRPM != 250 {
		t.Fatalf("hot-pool fields lost: %+v", got)
	}
	bad := config.Default()
	bad.Routing.HotPoolMaxRPM = -1
	if err := bad.Normalize(); err == nil {
		t.Fatal("negative hotPoolMaxRpm accepted")
	}
}

func TestGoSettingsSaveQuotaIsolatedFromGlobal(t *testing.T) {
	e := newGoGatewayEnv(t)
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Quota = config.Quota{Enabled: false, IntervalSec: 60, Concurrency: 2, StaleSec: 900}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	e.s.apiSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings?provider=opencode-go", nil))
	if w.Code != 200 {
		t.Fatalf("GET settings failed: %d %s", w.Code, w.Body)
	}
	var resp struct {
		Settings settingsDoc `json:"settings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Settings.Quota.Enabled || resp.Settings.Quota.IntervalSec != 300 {
		t.Fatalf("expected default Go quota (enabled=true, intervalSec=300), got %+v", resp.Settings.Quota)
	}

	doc := resp.Settings
	doc.Quota = config.Quota{Enabled: true, IntervalSec: 600, Concurrency: 3, StaleSec: 1800}
	raw, _ := json.Marshal(doc)
	w = httptest.NewRecorder()
	e.s.apiSaveSettings(w, httptest.NewRequest(http.MethodPut, "/api/settings?provider=opencode-go", bytes.NewReader(raw)))
	if w.Code != 200 {
		t.Fatalf("PUT settings failed: %d %s", w.Code, w.Body)
	}

	after := e.s.cfg.Get()
	if after.Quota.Enabled || after.Quota.IntervalSec != 60 {
		t.Fatalf("saving opencode-go quota mutated global quota: %+v", after.Quota)
	}
	if got := after.ForProvider(config.ProviderOpenCodeGo).Quota; got != doc.Quota {
		t.Fatalf("saved Go quota mismatch: got=%+v want=%+v", got, doc.Quota)
	}

	// Saving opencode-zen without GoQuota must not erase OpenCode Go's quota block.
	w = httptest.NewRecorder()
	e.s.apiSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings?provider=opencode-zen", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	zenDoc := resp.Settings
	zenDoc.OpenCode.GoQuota = nil
	raw, _ = json.Marshal(zenDoc)
	w = httptest.NewRecorder()
	e.s.apiSaveSettings(w, httptest.NewRequest(http.MethodPut, "/api/settings?provider=opencode-zen", bytes.NewReader(raw)))
	if w.Code != 200 {
		t.Fatalf("PUT zen settings failed: %d %s", w.Code, w.Body)
	}
	if got := e.s.cfg.Get().ForProvider(config.ProviderOpenCodeGo).Quota; got != doc.Quota {
		t.Fatalf("saving opencode-zen erased Go quota: got=%+v want=%+v", got, doc.Quota)
	}
}
