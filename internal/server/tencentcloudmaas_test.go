package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/quota"
)

type tcCall struct {
	path, auth, apiKey, anthVer, sessionID, body string
	header                                       http.Header
}

type tcEnv struct {
	s         *Server
	front, up *httptest.Server
	mu        sync.Mutex
	calls     []tcCall
	handler   http.HandlerFunc
}

func newTCEnv(t testing.TB) *tcEnv {
	t.Helper()
	e := &tcEnv{}
	e.up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.calls = append(e.calls, tcCall{
			path:      r.URL.Path,
			auth:      r.Header.Get("Authorization"),
			apiKey:    r.Header.Get("X-Api-Key"),
			anthVer:   r.Header.Get("Anthropic-Version"),
			sessionID: r.Header.Get("X-Session-ID"),
			body:      string(b),
			header:    r.Header.Clone(),
		})
		h := e.handler
		e.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Tc-Requestid", "tc-req-trace-42")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			fmt.Fprint(w, `{"object":"list","data":[{"id":"hy4-flash"},{"id":"deepseek-v3.2"}]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			fmt.Fprint(w, `{"id":"msg_tc_1","type":"message","role":"assistant","model":"hy4-flash","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":12,"cache_read_input_tokens":80,"cache_creation_input_tokens":20}}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			fmt.Fprint(w, `{"id":"resp_tc_1","object":"response","status":"completed","model":"hy4-flash","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":100,"output_tokens":10,"input_tokens_details":{"cached_tokens":75}}}`)
		default:
			fmt.Fprint(w, `{"id":"chatcmpl-tc-1","object":"chat.completion","model":"hy4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"cache_read_tokens":64,"cache_write_tokens":36}}`)
		}
	}))
	t.Cleanup(e.up.Close)

	var err error
	e.s, err = New(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.closeDetails(); e.s.logs.Close() })

	_, err = e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Quota.Enabled = false
		c.TencentCloudMaaS.BaseURL = e.up.URL + "/v1"
		q := c.TencentCloudMaaS.EffectiveQuota()
		q.Enabled = false
		c.TencentCloudMaaS.Quota = &q
		r := c.TencentCloudMaaS.EffectiveRouting()
		r.IgnoreCatalog = true
		c.TencentCloudMaaS.Routing = &r
		c.Accounts = []config.Account{
			{ID: "tc1", Name: "tc-1", Provider: config.ProviderTencentCloudMaaS, Group: config.TencentCloudMaaSGroup, RuntimeKey: "sk-tcmaas-secret-key-0001", Enabled: true, Priority: 1, MaxConc: 4},
			{ID: "tc2", Name: "tc-2", Provider: config.ProviderTencentCloudMaaS, Group: config.TencentCloudMaaSGroup, RuntimeKey: "sk-tcmaas-secret-key-0002", Enabled: true, Priority: 2, MaxConc: 4},
		}
		c.ClientKeys = []config.ClientKey{
			{ID: "ck1", Name: "client-1", Provider: config.ProviderTencentCloudMaaS, Group: config.TencentCloudMaaSGroup, KeyHash: config.HashKey("downstream-tc-1"), Enabled: true},
			{ID: "ck2", Name: "client-2", Provider: config.ProviderTencentCloudMaaS, Group: config.TencentCloudMaaSGroup, KeyHash: config.HashKey("downstream-tc-2"), Enabled: true},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.front = httptest.NewServer(e.s.Handler())
	t.Cleanup(e.front.Close)
	for !e.s.logs.Ready() {
		time.Sleep(time.Millisecond)
	}
	return e
}

func (e *tcEnv) doAs(t *testing.T, token, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.front.URL+path, bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *tcEnv) snapshot() []tcCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]tcCall(nil), e.calls...)
}

func (e *tcEnv) resetCalls() {
	e.mu.Lock()
	e.calls = nil
	e.mu.Unlock()
}

func extractJSONField(t *testing.T, body, key string) (string, bool) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("invalid json %q: %v", body, err)
	}
	v, ok := m[key]
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return s, true
}

// 1. Claude Code session header -> injected into prompt_cache_key & X-Session-ID,
//    original body bytes preserved, sticky to same account, trace header forwarded.
func TestTencentCloudMaaSClaudeCodeSessionInjection(t *testing.T) {
	e := newTCEnv(t)
	rawBody := `{"model":"hy4-flash","seed":9007199254740993,"messages":[{"role":"system","content":"You are a coding assistant."},{"role":"user","content":"Fix bug A"}]}`
	hdr := map[string]string{
		"User-Agent":                "claude-cli/1.0.42",
		"X-Claude-Code-Session-Id":  "claude-sess-99887766",
	}

	resp1, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", rawBody, hdr)
	if resp1.StatusCode != 200 {
		t.Fatalf("turn 1 status = %d", resp1.StatusCode)
	}
	if got := resp1.Header.Get("X-Upstream-Request-Id"); got != "tc-req-trace-42" {
		t.Fatalf("expected X-Tc-Requestid forwarded as X-Upstream-Request-Id, got %q", got)
	}
	resp2, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", rawBody, hdr)
	if resp2.StatusCode != 200 {
		t.Fatalf("turn 2 status = %d", resp2.StatusCode)
	}

	calls := e.snapshot()
	if len(calls) != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", len(calls))
	}
	for i, c := range calls {
		ck, ok := extractJSONField(t, c.body, "prompt_cache_key")
		if !ok || ck != "claude-sess-99887766" {
			t.Fatalf("call %d prompt_cache_key = (%q, %v), want claude-sess-99887766", i, ck, ok)
		}
		if c.sessionID != "claude-sess-99887766" {
			t.Fatalf("call %d X-Session-ID = %q, want claude-sess-99887766", i, c.sessionID)
		}
		// Original prefix bytes including 53-bit+ integer must be byte-preserved.
		if !strings.HasPrefix(c.body, rawBody[:len(rawBody)-1]+`,"prompt_cache_key":`) {
			t.Fatalf("call %d body was re-marshaled instead of byte-spliced: %s", i, c.body)
		}
	}
	if calls[0].auth != calls[1].auth {
		t.Fatalf("sticky Claude session bounced accounts: %q vs %q", calls[0].auth, calls[1].auth)
	}
}

// 2. Claude Code metadata.user_id session extraction.
func TestTencentCloudMaaSClaudeMetadataUserID(t *testing.T) {
	e := newTCEnv(t)
	body := `{"model":"hy4-flash","metadata":{"user_id":"user_abc_account_def_session_11112222-3333-4444-5555-666677778888"},"messages":[{"role":"user","content":"hi"}]}`
	resp, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	calls := e.snapshot()
	ck, ok := extractJSONField(t, calls[0].body, "prompt_cache_key")
	if !ok || ck != "11112222-3333-4444-5555-666677778888" {
		t.Fatalf("got prompt_cache_key=(%q,%v)", ck, ok)
	}
	if calls[0].sessionID != "11112222-3333-4444-5555-666677778888" {
		t.Fatalf("got X-Session-ID=%q", calls[0].sessionID)
	}
}

// 3. Codex session header on /v1/responses + previous_response_id continuation
//    reuses the exact same prompt_cache_key, X-Session-ID, and account.
func TestTencentCloudMaaSCodexResponsesAndContinuation(t *testing.T) {
	e := newTCEnv(t)
	codexID := "0195c1b8-7e2a-7c90-9f1a-1234567890ab"
	turn1 := `{"model":"hy4-flash","input":[{"role":"user","content":"analyze repo"}]}`
	resp1, _ := e.doAs(t, "downstream-tc-1", "/v1/responses", turn1, map[string]string{
		"User-Agent": "codex-cli/0.1.0",
		"Session_id": codexID,
	})
	if resp1.StatusCode != 200 {
		t.Fatalf("turn 1 status = %d", resp1.StatusCode)
	}

	// Continuation without Session_id header, referencing previous_response_id.
	turn2 := `{"model":"hy4-flash","previous_response_id":"resp_tc_1","input":[{"role":"user","content":"next step"}]}`
	resp2, _ := e.doAs(t, "downstream-tc-1", "/v1/responses", turn2, map[string]string{
		"User-Agent": "codex-cli/0.1.0",
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("turn 2 status = %d", resp2.StatusCode)
	}

	calls := e.snapshot()
	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	for i, c := range calls {
		ck, _ := extractJSONField(t, c.body, "prompt_cache_key")
		if ck != codexID {
			t.Fatalf("call %d prompt_cache_key = %q, want %q", i, ck, codexID)
		}
		if c.sessionID != codexID {
			t.Fatalf("call %d X-Session-ID = %q, want %q", i, c.sessionID, codexID)
		}
	}
	if calls[0].auth != calls[1].auth {
		t.Fatalf("previous_response_id bounced accounts: %q vs %q", calls[0].auth, calls[1].auth)
	}
}

// 4. Headerless client fallback: deterministically synthesizes conv-<hash>,
//    stays stable across multi-turn appends, isolates distinct conversations
//    and distinct downstream client keys.
func TestTencentCloudMaaSAutoGeneratedCacheKey(t *testing.T) {
	e := newTCEnv(t)
	turn1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Explain KV cache"}]}`
	turn2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Explain KV cache"},{"role":"assistant","content":"KV cache stores keys and values."},{"role":"user","content":"How does prefix matching work?"}]}`
	otherConv := `{"model":"hy4-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Write a poem about clouds"}]}`

	for _, req := range []struct {
		key, body string
	}{
		{"downstream-tc-1", turn1},
		{"downstream-tc-1", turn2},
		{"downstream-tc-1", otherConv},
		{"downstream-tc-2", turn1},
	} {
		resp, out := e.doAs(t, req.key, "/v1/chat/completions", req.body, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d body=%s", resp.StatusCode, out)
		}
	}

	calls := e.snapshot()
	if len(calls) != 4 {
		t.Fatalf("expected 4 calls, got %d", len(calls))
	}
	k1, _ := extractJSONField(t, calls[0].body, "prompt_cache_key")
	k2, _ := extractJSONField(t, calls[1].body, "prompt_cache_key")
	kOther, _ := extractJSONField(t, calls[2].body, "prompt_cache_key")
	kTenant2, _ := extractJSONField(t, calls[3].body, "prompt_cache_key")

	if !strings.HasPrefix(k1, "conv-") || len(k1) < 20 {
		t.Fatalf("expected conv- prefixed generated key, got %q", k1)
	}
	if k1 != k2 {
		t.Fatalf("multi-turn conversation generated different keys: %q vs %q", k1, k2)
	}
	if calls[0].sessionID != k1 || calls[1].sessionID != k2 {
		t.Fatalf("X-Session-ID not aligned with generated prompt_cache_key: %q vs %q", calls[0].sessionID, k1)
	}
	if calls[0].auth != calls[1].auth {
		t.Fatalf("multi-turn fallback did not stick to same account")
	}
	if kOther == k1 {
		t.Fatalf("distinct conversation collided on key %q", k1)
	}
	if kTenant2 == k1 {
		t.Fatalf("distinct client keys collided on key %q", k1)
	}
}

// 5. Caller-provided prompt_cache_key is preserved verbatim (body untouched).
func TestTencentCloudMaaSPreservesExplicitPromptCacheKey(t *testing.T) {
	e := newTCEnv(t)
	rawBody := `{"model":"hy4-flash","prompt_cache_key":"caller-explicit-key-777","messages":[{"role":"user","content":"hi"}]}`
	resp, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", rawBody, map[string]string{
		"X-Claude-Code-Session-Id": "should-not-overwrite-body-key",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	calls := e.snapshot()
	if calls[0].body != rawBody {
		t.Fatalf("expected body untouched:\n got: %s\nwant: %s", calls[0].body, rawBody)
	}
	if calls[0].sessionID != "caller-explicit-key-777" {
		t.Fatalf("X-Session-ID = %q, want caller-explicit-key-777", calls[0].sessionID)
	}
}

// 6. Anthropic /v1/messages auth, Token Plan base derivation, X-Session-ID, and
//    opt-in prompt_cache_key injection on /v1/messages.
func TestTencentCloudMaaSAnthropicMessagesAndPlanBase(t *testing.T) {
	e := newTCEnv(t)
	_, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.TencentCloudMaaS.BaseURL = e.up.URL + "/plan/v3"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	msgBody := `{"model":"hy4-flash","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
	resp, out := e.doAs(t, "downstream-tc-1", "/v1/messages", msgBody, map[string]string{
		"X-Claude-Code-Session-Id": "claude-anthropic-1234",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, out)
	}
	calls := e.snapshot()
	c := calls[0]
	if c.path != "/plan/anthropic/v1/messages" {
		t.Fatalf("expected auto-derived plan anthropic path, got %q", c.path)
	}
	if c.auth != "" {
		t.Fatalf("expected Authorization stripped on /v1/messages, got %q", c.auth)
	}
	if !strings.HasPrefix(c.apiKey, "sk-tcmaas-secret-key-") {
		t.Fatalf("expected X-Api-Key set to upstream runtime key, got %q", c.apiKey)
	}
	if c.anthVer != "2023-06-01" {
		t.Fatalf("expected Anthropic-Version 2023-06-01, got %q", c.anthVer)
	}
	if c.sessionID != "claude-anthropic-1234" {
		t.Fatalf("expected X-Session-ID on /v1/messages, got %q", c.sessionID)
	}
	if _, has := extractJSONField(t, c.body, "prompt_cache_key"); has {
		t.Fatalf("prompt_cache_key should NOT be injected on /v1/messages by default")
	}

	// Enable opt-in injection on /v1/messages.
	_, err = e.s.cfg.Update(-1, func(c *config.Config) error {
		c.TencentCloudMaaS.InjectPromptCacheKeyOnMessages = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.resetCalls()
	resp2, _ := e.doAs(t, "downstream-tc-1", "/v1/messages", msgBody, map[string]string{
		"X-Claude-Code-Session-Id": "claude-anthropic-1234",
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("status=%d", resp2.StatusCode)
	}
	ck, has := extractJSONField(t, e.snapshot()[0].body, "prompt_cache_key")
	if !has || ck != "claude-anthropic-1234" {
		t.Fatalf("expected opt-in prompt_cache_key on /v1/messages, got (%q, %v)", ck, has)
	}
}

// 7. TokenHub top-level cache_read_tokens / cache_write_tokens usage capture &
//    detail log redaction.
func TestTencentCloudMaaSUsageAndDetailRedaction(t *testing.T) {
	e := newTCEnv(t)
	_, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.TencentCloudMaaS.DetailLog = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"hy4-flash","messages":[{"role":"user","content":"check cache stats"}]}`
	resp, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, map[string]string{
		"X-Claude-Code-Session-Id": "secret-session-abcdef12",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	e.s.waitDetails()

	sum := e.s.stats.SummaryFor(config.ProviderTencentCloudMaaS)
	if sum.Total.Cached != 64 || sum.Total.CacheWrite != 36 {
		t.Fatalf("expected cached=64 cacheWrite=36 from top-level TokenHub fields, got cached=%d cacheWrite=%d", sum.Total.Cached, sum.Total.CacheWrite)
	}

	details := goLogRows(t, e.s, "details", map[string]string{"provider": config.ProviderTencentCloudMaaS}, 1)
	raw, _ := json.Marshal(details[0])
	if strings.Contains(string(raw), "secret-session-abcdef12") {
		t.Fatalf("detail log leaked session identifier: %s", raw)
	}
	if strings.Contains(string(raw), "sk-tcmaas-secret-key") {
		t.Fatalf("detail log leaked runtime API key: %s", raw)
	}
}

// 8. Admin settings round-trip, independent binding capacity, honest unknown
//    quota state, and cross-pool isolation.
func TestTencentCloudMaaSSettingsRoundTripAndIsolation(t *testing.T) {
	e := newTCEnv(t)
	if limit, ind := e.s.pool.BindingCapacityFor(config.ProviderTencentCloudMaaS); limit != 8192 || !ind {
		t.Fatalf("initial BindingCapacityFor = (%d, %v), want (8192, true)", limit, ind)
	}

	before := e.s.cfg.Get()
	beforeOpenDesignStrategy := before.Routing.Strategy
	beforeGoCap := before.OpenCode.EffectiveGoBindingCapacity()

	// Refresh catalogue for tc1 and check honest unknown quota diagnosis.
	acct, _ := before.Account("tc1")
	if err := e.s.quota.RefreshNow(t.Context(), acct); err != nil {
		t.Fatalf("RefreshNow failed: %v", err)
	}
	snap := e.s.quota.Get("tc1")
	diag := snap.TencentCloudMaaSDiagnosis(time.Now(), 30*time.Minute)
	if diag.QuotaState != quota.TencentCloudMaaSQuotaNotConnected || !diag.CatalogFresh || diag.Models != 2 {
		t.Fatalf("unexpected diagnosis: %+v", diag)
	}

	// Round-trip GET/PUT /api/settings?provider=tencentcloudmaas.
	getReq := httptest.NewRequest(http.MethodGet, "/api/settings?provider=tencentcloudmaas", nil)
	getW := httptest.NewRecorder()
	e.s.apiSettings(getW, getReq)
	if getW.Code != 200 {
		t.Fatalf("GET settings status = %d: %s", getW.Code, getW.Body.String())
	}
	var got struct {
		Settings settingsDoc `json:"settings"`
	}
	if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Settings.TencentCloudMaaS == nil || got.Settings.TencentCloudMaaS.QuotaState != quota.TencentCloudMaaSQuotaNotConnected {
		t.Fatalf("unexpected tencentCloudMaaS settings payload: %+v", got.Settings.TencentCloudMaaS)
	}

	// Mutate TencentCloudMaaS settings + routing + bindingCapacity and save.
	newCap := 16384
	injectOff := false
	got.Settings.Routing.Strategy = "ordered"
	got.Settings.TencentCloudMaaS.BindingCapacity = &newCap
	got.Settings.TencentCloudMaaS.PromptCacheKeyPrefix = "thub-"
	got.Settings.TencentCloudMaaS.InjectPromptCacheKey = &injectOff

	payload, _ := json.Marshal(got.Settings)
	putReq := httptest.NewRequest(http.MethodPut, "/api/settings?provider=tencentcloudmaas", bytes.NewReader(payload))
	putReq.Header.Set("Content-Type", "application/json")
	putW := httptest.NewRecorder()
	e.s.apiSaveSettings(putW, putReq)
	if putW.Code != 200 {
		t.Fatalf("PUT settings status = %d: %s", putW.Code, putW.Body.String())
	}

	// Verify persistence across disk reload and zero cross-pool drift.
	if err := e.s.Reload(); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	after := e.s.cfg.Get()
	if after.ForProvider(config.ProviderTencentCloudMaaS).Routing.Strategy != "ordered" {
		t.Fatalf("routing strategy did not persist: %q", after.ForProvider(config.ProviderTencentCloudMaaS).Routing.Strategy)
	}
	if after.TencentCloudMaaS.EffectivePromptCacheKeyPrefix() != "thub-" || after.TencentCloudMaaS.EffectiveInjectPromptCacheKey() {
		t.Fatalf("tencentCloudMaaS fields did not persist: %+v", after.TencentCloudMaaS)
	}
	if limit, ind := e.s.pool.BindingCapacityFor(config.ProviderTencentCloudMaaS); limit != 16384 || !ind {
		t.Fatalf("updated BindingCapacityFor = (%d, %v), want (16384, true)", limit, ind)
	}
	if after.Routing.Strategy != beforeOpenDesignStrategy {
		t.Fatalf("cross-pool leak: OpenDesign strategy changed from %q to %q", beforeOpenDesignStrategy, after.Routing.Strategy)
	}
	if after.OpenCode.EffectiveGoBindingCapacity() != beforeGoCap {
		t.Fatalf("cross-pool leak: OpenCode Go binding capacity changed")
	}

	// Verify cache rate reset endpoint accepts tencentcloudmaas.
	resetReq := httptest.NewRequest(http.MethodPost, "/api/overview/reset-cache-rate?provider=tencentcloudmaas", nil)
	resetW := httptest.NewRecorder()
	e.s.apiResetCacheRate(resetW, resetReq)
	if resetW.Code != 200 {
		t.Fatalf("reset-cache-rate status = %d: %s", resetW.Code, resetW.Body.String())
	}
}

// 9. HTTP 410 / 410001 (CodeSessionExpired) automatically rotates X-Session-ID
//    generation, retries once on the same account without losing prompt_cache_key
//    or penalizing health, and keeps the new generation on follow-up turns.
func TestTencentCloudMaaS410001AutoSessionRebuild(t *testing.T) {
	e := newTCEnv(t)
	var mu sync.Mutex
	n := 0
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		cur := n
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if cur == 1 {
			w.WriteHeader(http.StatusGone)
			fmt.Fprint(w, `{"error":{"code":"410001","message":"session expired: provider offline"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"chatcmpl-rebuilt","object":"chat.completion","model":"hy4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":8,"total_tokens":108,"cache_read_tokens":50}}`)
	}

	body := `{"model":"hy4-flash","messages":[{"role":"user","content":"turn 1"}]}`
	hdr := map[string]string{"X-Claude-Code-Session-Id": "claude-sess-410001"}
	resp1, raw1 := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, hdr)
	if resp1.StatusCode != 200 {
		t.Fatalf("expected 410001 auto-recovery to succeed with 200, got %d: %s", resp1.StatusCode, raw1)
	}

	// Follow-up turn must immediately send -g1 on the first attempt without hitting 410 again.
	body2 := `{"model":"hy4-flash","messages":[{"role":"user","content":"turn 1"},{"role":"assistant","content":"recovered"},{"role":"user","content":"turn 2"}]}`
	resp2, raw2 := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body2, hdr)
	if resp2.StatusCode != 200 {
		t.Fatalf("follow-up turn status = %d: %s", resp2.StatusCode, raw2)
	}

	calls := e.snapshot()
	if len(calls) != 3 {
		t.Fatalf("expected 3 upstream calls (410 + auto-retry + follow-up), got %d", len(calls))
	}
	if calls[0].sessionID != "claude-sess-410001" {
		t.Fatalf("call 0 X-Session-ID = %q, want claude-sess-410001", calls[0].sessionID)
	}
	if calls[1].sessionID != "claude-sess-410001-g1" {
		t.Fatalf("call 1 (retry) X-Session-ID = %q, want claude-sess-410001-g1", calls[1].sessionID)
	}
	if calls[2].sessionID != "claude-sess-410001-g1" {
		t.Fatalf("call 2 (follow-up) X-Session-ID = %q, want claude-sess-410001-g1", calls[2].sessionID)
	}
	if calls[0].auth != calls[1].auth {
		t.Fatalf("410001 rebuild should retry on the same account, got %q then %q", calls[0].auth, calls[1].auth)
	}
	ck0, _ := extractJSONField(t, calls[0].body, "prompt_cache_key")
	ck1, _ := extractJSONField(t, calls[1].body, "prompt_cache_key")
	if ck0 != "claude-sess-410001" || ck1 != "claude-sess-410001" {
		t.Fatalf("prompt_cache_key should remain stable across 410001 session rebuild: got %q then %q", ck0, ck1)
	}
	if got := e.s.tcmaasSessions.rebuildCount(); got != 1 {
		t.Fatalf("sessionRebuilds = %d, want 1", got)
	}
}

// 10. Parent-child alignment: X-Parent-Session-Id and metadata.parent_session_id
//     override child X-Session-Id so parent & sub-agent hit the same TokenHub node.
func TestTencentCloudMaaSParentSessionAlignment(t *testing.T) {
	e := newTCEnv(t)

	body := `{"model":"hy4-flash","messages":[{"role":"user","content":"subagent task"}]}`
	resp1, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, map[string]string{
		"X-Parent-Session-Id": "parent-sess-999999",
		"X-Session-Id":        "child-sess-111111",
	})
	if resp1.StatusCode != 200 {
		t.Fatalf("status1 = %d", resp1.StatusCode)
	}

	bodyMeta := `{"model":"hy4-flash","metadata":{"parent_session_id":"body-parent-888888"},"messages":[{"role":"user","content":"subagent meta"}]}`
	resp2, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", bodyMeta, map[string]string{
		"X-Session-Id": "child-sess-222222",
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("status2 = %d", resp2.StatusCode)
	}

	calls := e.snapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	ck0, _ := extractJSONField(t, calls[0].body, "prompt_cache_key")
	if ck0 != "parent-sess-999999" || calls[0].sessionID != "parent-sess-999999" {
		t.Fatalf("header parent alignment failed: ck=%q session=%q", ck0, calls[0].sessionID)
	}
	ck1, _ := extractJSONField(t, calls[1].body, "prompt_cache_key")
	if ck1 != "body-parent-888888" || calls[1].sessionID != "body-parent-888888" {
		t.Fatalf("metadata.parent_session_id alignment failed: ck=%q session=%q", ck1, calls[1].sessionID)
	}
}

// 11. CamelCase promptCacheKey lossless normalization, conflict rejection,
//     Claude Code JSON metadata.user_id aliases, and detail redaction.
func TestTencentCloudMaaSCamelAliasAndClaudeMetadataJSON(t *testing.T) {
	e := newTCEnv(t)

	// Valid camelCase alias is losslessly renamed to prompt_cache_key.
	camelBody := `{"model":"hy4-flash","promptCacheKey":"camel-cache-key-777","tools":[{"big":9007199254740993}],"messages":[{"role":"user","content":"hi"}]}`
	resp, raw := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", camelBody, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("camel alias status = %d: %s", resp.StatusCode, raw)
	}
	c0 := e.snapshot()[0]
	if strings.Contains(c0.body, "promptCacheKey") {
		t.Fatalf("camelCase alias was not removed from wire body: %s", c0.body)
	}
	ck, ok := extractJSONField(t, c0.body, "prompt_cache_key")
	if !ok || ck != "camel-cache-key-777" || c0.sessionID != "camel-cache-key-777" {
		t.Fatalf("normalized prompt_cache_key=%q (ok=%v) session=%q", ck, ok, c0.sessionID)
	}
	if !strings.Contains(c0.body, "9007199254740993") {
		t.Fatalf("53-bit+ integer corrupted during alias normalization: %s", c0.body)
	}
	if redacted := string(goPrivateBody([]byte(camelBody))); strings.Contains(redacted, "camel-cache-key-777") {
		t.Fatalf("goPrivateBody leaked promptCacheKey: %s", redacted)
	}

	// Conflicting promptCacheKey + prompt_cache_key passes straight through
	// untouched instead of being rejected locally with 400.
	e.resetCalls()
	conflictBody := `{"model":"hy4-flash","promptCacheKey":"key-a-123456","prompt_cache_key":"key-b-123456","messages":[{"role":"user","content":"hi"}]}`
	respConflict, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", conflictBody, nil)
	if respConflict.StatusCode != 200 || len(e.snapshot()) != 1 || e.snapshot()[0].body != conflictBody {
		t.Fatalf("conflicting aliases expected raw passthrough, got status=%d calls=%d", respConflict.StatusCode, len(e.snapshot()))
	}
	e.resetCalls()

	// Claude Code JSON metadata.user_id with claude_session_id alias.
	claudeJSON := `{"model":"hy4-flash","metadata":{"user_id":"{\"claude_session_id\":\"claude-json-sess-1234\"}"},"messages":[{"role":"user","content":"hi"}]}`
	resp3, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", claudeJSON, nil)
	if resp3.StatusCode != 200 {
		t.Fatalf("claude JSON metadata status = %d", resp3.StatusCode)
	}
	c3 := e.snapshot()[0]
	ck3, _ := extractJSONField(t, c3.body, "prompt_cache_key")
	if ck3 != "claude-json-sess-1234" || c3.sessionID != "claude-json-sess-1234" {
		t.Fatalf("claude_session_id not extracted: ck=%q session=%q", ck3, c3.sessionID)
	}
}

// 12. FallbackHash=false honored for pool stickiness, volatile timestamp
//     resistance in synthetic keys, multimodal image-only first turn stability,
//     and client request header capture in request logs.
func TestTencentCloudMaaSFallbackHashTimestampAndMultimodal(t *testing.T) {
	e := newTCEnv(t)

	// Two headerless turns whose system prompt contains a changing ISO & CN timestamp.
	t1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are a helper. Now: 2026-12-31T10:00:01Z / 今天是2026年12月31日 10:00:01"},{"role":"user","content":"Refactor pool"}]}`
	t2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are a helper. Now: 2026-12-31T10:05:42Z / 今天是2026年12月31日 10:05:42"},{"role":"user","content":"Refactor pool"},{"role":"assistant","content":"ok"},{"role":"user","content":"Add tests"}]}`
	if r, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", t1, nil); r.StatusCode != 200 {
		t.Fatalf("t1 status=%d", r.StatusCode)
	}
	if r, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", t2, nil); r.StatusCode != 200 {
		t.Fatalf("t2 status=%d", r.StatusCode)
	}
	calls := e.snapshot()
	ck1, _ := extractJSONField(t, calls[0].body, "prompt_cache_key")
	ck2, _ := extractJSONField(t, calls[1].body, "prompt_cache_key")
	if ck1 == "" || ck1 != ck2 {
		t.Fatalf("volatile timestamp busted synthetic prompt_cache_key: %q vs %q", ck1, ck2)
	}
	if !strings.Contains(calls[0].body, "2026-12-31T10:00:01Z") || !strings.Contains(calls[1].body, "2026-12-31T10:05:42Z") {
		t.Fatalf("timestamp normalization must never alter forwarded prompt bytes")
	}

	// Multimodal image-only first turn stays deterministic across turns.
	e.resetCalls()
	img1 := `{"model":"hy4-flash","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/chart-42.png"}}]}]}`
	img2 := `{"model":"hy4-flash","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/chart-42.png"}}]},{"role":"assistant","content":"chart"},{"role":"user","content":"zoom in"}]}`
	if r, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", img1, nil); r.StatusCode != 200 {
		t.Fatalf("img1 status=%d", r.StatusCode)
	}
	if r, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", img2, nil); r.StatusCode != 200 {
		t.Fatalf("img2 status=%d", r.StatusCode)
	}
	icalls := e.snapshot()
	ick1, _ := extractJSONField(t, icalls[0].body, "prompt_cache_key")
	ick2, _ := extractJSONField(t, icalls[1].body, "prompt_cache_key")
	if ick1 == "" || ick1 != ick2 {
		t.Fatalf("image-only first turn failed to keep stable cache key: %q vs %q", ick1, ick2)
	}

	// Disabling FallbackHash disables message_hmac sticky binding while still
	// synthesizing a deterministic prompt_cache_key for TokenHub KV cache.
	_, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		r := c.TencentCloudMaaS.EffectiveRouting()
		r.FallbackHash = false
		c.TencentCloudMaaS.Routing = &r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.resetCalls()
	rNoFb, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", t1, map[string]string{"X-Custom-Probe": "visible"})
	if rNoFb.StatusCode != 200 {
		t.Fatalf("rNoFb status=%d", rNoFb.StatusCode)
	}
	ckNoFb, ok := extractJSONField(t, e.snapshot()[0].body, "prompt_cache_key")
	if !ok || ckNoFb != ck1 {
		t.Fatalf("prompt_cache_key should still synthesize when FallbackHash=false: got %q, want %q", ckNoFb, ck1)
	}

	rows := goLogRows(t, e.s, "requests", map[string]string{"provider": config.ProviderTencentCloudMaaS}, 5)
	latest := rows[0]
	if latest["affinityKeyType"] != "none" {
		t.Fatalf("expected affinityKeyType=none when FallbackHash=false, got %v", latest["affinityKeyType"])
	}
	if latest["cacheHintSource"] != "auto.conversation" {
		t.Fatalf("expected cacheHintSource=auto.conversation, got %v", latest["cacheHintSource"])
	}
	hdrs, ok := latest["clientRequestHeaders"].(map[string]any)
	if !ok || hdrs["X-Custom-Probe"] == nil {
		t.Fatalf("expected clientRequestHeaders captured for TokenHub, got %#v", latest["clientRequestHeaders"])
	}
	if authVals, _ := hdrs["Authorization"].([]any); len(authVals) > 0 && strings.Contains(fmt.Sprint(authVals[0]), "downstream-tc-1") {
		t.Fatalf("clientRequestHeaders leaked Authorization bearer token: %#v", authVals)
	}
}

// 13. Anti-homogenization fallback tests:
//     - Multi-user boilerplate preamble (user[0]=<environment_context>, user[1]=real task)
//       separates distinct tasks on turn 1 while keeping turn 1 -> turn 2 identical.
//     - Short generic starters ("你好", "hi", or <env> + "hi") specialize on turn 2
//       and stay identical across turns 2 -> N.
//     - Distinct models and distinct screenshots with identical text never collide.
//     - Client family detection recognizes claude_session_id JSON and X-Codex-Thread-Id.
func TestTencentCloudMaaSAntiHomogenizationFallbackAndClientFamily(t *testing.T) {
	e := newTCEnv(t)

	// (a) Multi-user boilerplate preamble: shared system + shared user[0], distinct user[1].
	envBlock := `{"role":"user","content":"<environment_context>cwd=/repo/app</environment_context>"}`
	taskATurn1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are a coding agent."},` + envBlock + `,{"role":"user","content":"Implement OAuth2 PKCE login"}]}`
	taskATurn2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are a coding agent."},` + envBlock + `,{"role":"user","content":"Implement OAuth2 PKCE login"},{"role":"assistant","content":"Sure, checking auth.go"},{"role":"user","content":"Add unit tests"}]}`
	taskBTurn1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are a coding agent."},` + envBlock + `,{"role":"user","content":"Fix SQLite busy timeout"}]}`

	for _, body := range []string{taskATurn1, taskATurn2, taskBTurn1} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("multi-user preamble status=%d body=%s", r.StatusCode, out)
		}
	}
	calls := e.snapshot()
	ckA1, _ := extractJSONField(t, calls[0].body, "prompt_cache_key")
	ckA2, _ := extractJSONField(t, calls[1].body, "prompt_cache_key")
	ckB1, _ := extractJSONField(t, calls[2].body, "prompt_cache_key")
	if ckA1 != ckA2 {
		t.Fatalf("multi-user preamble turn 1 != turn 2: %q vs %q", ckA1, ckA2)
	}
	if ckA1 == ckB1 {
		t.Fatalf("distinct tasks after shared user[0] preamble collided on %q", ckA1)
	}

	// (b) Generic short opener ("你好"): parallel chats diverge on turn 2 and stay stable on turn 3.
	e.resetCalls()
	greetAT2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are an assistant."},{"role":"user","content":"你好"},{"role":"assistant","content":"你好！请问有什么需要帮忙？"},{"role":"user","content":"帮我优化数据库索引"}]}`
	greetAT3 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are an assistant."},{"role":"user","content":"你好"},{"role":"assistant","content":"你好！请问有什么需要帮忙？"},{"role":"user","content":"帮我优化数据库索引"},{"role":"assistant","content":"好的，请发一下表结构"},{"role":"user","content":"这是 orders 表的 schema"}]}`
	greetBT2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"You are an assistant."},{"role":"user","content":"你好"},{"role":"assistant","content":"你好！请问有什么需要帮忙？"},{"role":"user","content":"写一个 Dockerfile"}]}`

	for _, body := range []string{greetAT2, greetAT3, greetBT2} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("generic opener status=%d body=%s", r.StatusCode, out)
		}
	}
	gcalls := e.snapshot()
	gkA2, _ := extractJSONField(t, gcalls[0].body, "prompt_cache_key")
	gkA3, _ := extractJSONField(t, gcalls[1].body, "prompt_cache_key")
	gkB2, _ := extractJSONField(t, gcalls[2].body, "prompt_cache_key")
	if gkA2 != gkA3 {
		t.Fatalf("generic opener turn 2 != turn 3: %q vs %q", gkA2, gkA3)
	}
	if gkA2 == gkB2 {
		t.Fatalf("parallel generic-opener chats collided on turn 2: %q", gkA2)
	}

	// (c) Shared user[0] env block + generic user[1] ("hi") also specializes cleanly on turn 2 -> 3.
	e.resetCalls()
	envHiAT2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},` + envBlock + `,{"role":"user","content":"hi"},{"role":"assistant","content":"Ready"},{"role":"user","content":"Inspect memory leak"}]}`
	envHiAT3 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},` + envBlock + `,{"role":"user","content":"hi"},{"role":"assistant","content":"Ready"},{"role":"user","content":"Inspect memory leak"},{"role":"assistant","content":"Checking pprof"},{"role":"user","content":"Check goroutines too"}]}`
	envHiBT2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},` + envBlock + `,{"role":"user","content":"hi"},{"role":"assistant","content":"Ready"},{"role":"user","content":"Update README"}]}`

	for _, body := range []string{envHiAT2, envHiAT3, envHiBT2} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("env+hi status=%d body=%s", r.StatusCode, out)
		}
	}
	ecalls := e.snapshot()
	ekA2, _ := extractJSONField(t, ecalls[0].body, "prompt_cache_key")
	ekA3, _ := extractJSONField(t, ecalls[1].body, "prompt_cache_key")
	ekB2, _ := extractJSONField(t, ecalls[2].body, "prompt_cache_key")
	if ekA2 != ekA3 {
		t.Fatalf("env+hi turn 2 != turn 3: %q vs %q", ekA2, ekA3)
	}
	if ekA2 == ekB2 {
		t.Fatalf("parallel env+hi chats collided on turn 2: %q", ekA2)
	}

	// (d) Distinct models & distinct images with identical text never collide.
	e.resetCalls()
	modelA := `{"model":"hy4-flash","messages":[{"role":"user","content":"Explain Raft consensus"}]}`
	modelB := `{"model":"deepseek-v3.2","messages":[{"role":"user","content":"Explain Raft consensus"}]}`
	shotA := `{"model":"hy4-flash","messages":[{"role":"user","content":[{"type":"text","text":"What error is shown?"},{"type":"image_url","image_url":{"url":"https://example.com/err-1.png"}}]}]}`
	shotB := `{"model":"hy4-flash","messages":[{"role":"user","content":[{"type":"text","text":"What error is shown?"},{"type":"image_url","image_url":{"url":"https://example.com/err-2.png"}}]}]}`

	for _, body := range []string{modelA, modelB, shotA, shotB} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("model/shot status=%d body=%s", r.StatusCode, out)
		}
	}
	mcalls := e.snapshot()
	mkA, _ := extractJSONField(t, mcalls[0].body, "prompt_cache_key")
	mkB, _ := extractJSONField(t, mcalls[1].body, "prompt_cache_key")
	skA, _ := extractJSONField(t, mcalls[2].body, "prompt_cache_key")
	skB, _ := extractJSONField(t, mcalls[3].body, "prompt_cache_key")
	if mkA == mkB {
		t.Fatalf("distinct models collided on synthetic key %q", mkA)
	}
	if skA == skB {
		t.Fatalf("distinct screenshots with identical text collided on synthetic key %q", skA)
	}

	// (e) Client family detection for Claude JSON alias and Codex header without UA.
	claudeJSON := `{"model":"hy4-flash","metadata":{"user_id":"{\"claude_session_id\":\"claude-fam-9988\"}"},"messages":[{"role":"user","content":"hi"}]}`
	if r, _ := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", claudeJSON, nil); r.StatusCode != 200 {
		t.Fatalf("claudeJSON status=%d", r.StatusCode)
	}
	codexBody := `{"model":"hy4-flash","input":[{"role":"user","content":"check git status"}]}`
	if r, _ := e.doAs(t, "downstream-tc-1", "/v1/responses", codexBody, map[string]string{"X-Codex-Thread-Id": "codex-thr-123456"}); r.StatusCode != 200 {
		t.Fatalf("codexBody status=%d", r.StatusCode)
	}
	rows := goLogRows(t, e.s, "requests", map[string]string{"provider": config.ProviderTencentCloudMaaS}, 2)
	if rows[0]["clientFamily"] != "codex" {
		t.Fatalf("expected X-Codex-Thread-Id classified as codex, got %v", rows[0]["clientFamily"])
	}
	if rows[1]["clientFamily"] != "claude-code" {
		t.Fatalf("expected claude_session_id JSON classified as claude-code, got %v", rows[1]["clientFamily"])
	}
}

func TestTencentCloudMaaS400PassThroughNoCooldown(t *testing.T) {
	e := newTCEnv(t)
	// Keep only a single account to mirror production where a model cooldown
	// previously turned every subsequent request into local 429 pool_cooling_down.
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Accounts = c.Accounts[:1]
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const errBody = `{"error":{"type":"invalid_request_error","code":"401006","message":"The service ID does not exist, or the model does not match the service."}}`
	e.mu.Lock()
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(errBody))
	}
	e.mu.Unlock()

	reqBody := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 2; i++ {
		resp, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", reqBody, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("call %d: status=%d, want 400 (body=%s)", i+1, resp.StatusCode, out)
		}
		if !strings.Contains(out, `"401006"`) {
			t.Fatalf("call %d: expected upstream 401006 body passthrough, got %s", i+1, out)
		}
	}
	if calls := e.snapshot(); len(calls) != 2 {
		t.Fatalf("upstream calls = %d, want 2 (no local cooldown / 429)", len(calls))
	}

	// Upstream 429 and 502 must also never cool down the account or model.
	for _, tc := range []struct {
		upStatus   int
		upBody     string
		wantStatus int
	}{
		{http.StatusTooManyRequests, `{"error":{"code":"429002","message":"RPM limit exceeded"}}`, http.StatusTooManyRequests},
		{http.StatusBadGateway, `{"error":{"code":"502001","message":"Upstream error"}}`, http.StatusBadGateway},
	} {
		e.resetCalls()
		e.mu.Lock()
		e.handler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.upStatus)
			_, _ = w.Write([]byte(tc.upBody))
		}
		e.mu.Unlock()
		for i := 0; i < 2; i++ {
			resp, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", reqBody, nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("upStatus=%d call %d: status=%d, want %d (body=%s)", tc.upStatus, i+1, resp.StatusCode, tc.wantStatus, out)
			}
			if strings.Contains(out, "pool_cooling_down") {
				t.Fatalf("upStatus=%d call %d: unexpected local cooldown response: %s", tc.upStatus, i+1, out)
			}
		}
		if calls := e.snapshot(); len(calls) != 2 {
			t.Fatalf("upStatus=%d: upstream calls = %d, want 2 (no cooldown)", tc.upStatus, len(calls))
		}
	}
}

func TestTencentCloudMaaSDirectPassthroughNoPoolRestrictions(t *testing.T) {
	e := newTCEnv(t)
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Accounts = c.Accounts[:1]
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Populate the /v1/models catalog (contains only hy4-flash & deepseek-v3.2).
	acct, _ := e.s.cfg.Get().Account("tc1")
	if err := e.s.quota.RefreshNow(t.Context(), acct); err != nil {
		t.Fatalf("RefreshNow failed: %v", err)
	}

	// 1. Unlisted model must bypass catalog gating (ignoreCatalog=true by default).
	unlistedBody := `{"model":"ep-custom-new-model-999","messages":[{"role":"user","content":"hi"}]}`
	resp, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", unlistedBody, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unlisted model rejected locally: status=%d body=%s", resp.StatusCode, out)
	}

	// 2. Non-chat /v1/* paths (e.g. /v1/embeddings) pass straight through.
	e.resetCalls()
	embBody := `{"model":"kinfra-text-embedding-001","input":"hello"}`
	respEmb, outEmb := e.doAs(t, "downstream-tc-1", "/v1/embeddings", embBody, nil)
	if respEmb.StatusCode != http.StatusOK {
		t.Fatalf("/v1/embeddings status=%d body=%s", respEmb.StatusCode, outEmb)
	}
	if calls := e.snapshot(); len(calls) != 1 || calls[0].path != "/v1/embeddings" {
		t.Fatalf("expected /v1/embeddings forwarded upstream, got %+v", calls)
	}

	// 3. Upstream 401/403/429 pass exact status, Retry-After, and JSON error body
	//    verbatim (with secrets redacted), never quarantine, and never learn RPM/concurrency caps.
	errCases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		wantSubstr string
	}{
		{
			name:       "401 invalid key never quarantines and preserves upstream body",
			status:     http.StatusUnauthorized,
			body:       `{"error":{"code":"401002","message":"Invalid API key sk-tcmaas-secret-key-1"}}`,
			wantSubstr: `"401002"`,
		},
		{
			name:       "403 account blocked never quarantines and preserves upstream body",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":"403003","message":"Account blocked","message_zh":"账号已被禁用"}}`,
			wantSubstr: `"403003"`,
		},
		{
			name:       "429 preserves Retry-After and raw JSON without learning limits",
			status:     http.StatusTooManyRequests,
			retryAfter: "7",
			body:       `{"error":{"code":"429002","message":"RPM limit exceeded 1/2 concurrent 1/2"}}`,
			wantSubstr: `"429002"`,
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			e.resetCalls()
			e.mu.Lock()
			e.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}
			e.mu.Unlock()

			for i := 0; i < 2; i++ {
				r, bodyStr := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", unlistedBody, nil)
				if r.StatusCode != tc.status {
					t.Fatalf("call %d: status=%d want %d (body=%s)", i+1, r.StatusCode, tc.status, bodyStr)
				}
				if !strings.Contains(bodyStr, tc.wantSubstr) {
					t.Fatalf("call %d: expected %s in passthrough body, got %s", i+1, tc.wantSubstr, bodyStr)
				}
				if strings.Contains(bodyStr, "sk-tcmaas-secret-key-1") {
					t.Fatalf("call %d: upstream key leaked in error body: %s", i+1, bodyStr)
				}
				if tc.retryAfter != "" && r.Header.Get("Retry-After") != tc.retryAfter {
					t.Fatalf("call %d: Retry-After=%q want %q", i+1, r.Header.Get("Retry-After"), tc.retryAfter)
				}
			}
			if calls := e.snapshot(); len(calls) != 2 {
				t.Fatalf("expected 2 direct upstream calls (no quarantine/cooldown), got %d", len(calls))
			}
			v := e.s.pool.Views(e.s.cfg.Get())["tc1"]
			if v.State != nil {
				if v.State.HardQuarantined {
					t.Fatal("account tc1 must not be hard-quarantined")
				}
				if v.State.LearnedConcurrency != 0 || v.State.LearnedRPM != 0 {
					t.Fatalf("unexpected learned limits on TokenHub account: conc=%d rpm=%d", v.State.LearnedConcurrency, v.State.LearnedRPM)
				}
			}
		})
	}

	// 4. Even if maxConcurrent/maxRpm/healthFilter/cooldown/quarantine are set on a
	//    TokenHub account, requests are never rate-limited or blocked locally.
	e.mu.Lock()
	e.handler = nil
	e.mu.Unlock()
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Accounts[0].MaxConc = 1
		c.Accounts[0].MaxRPM = 1
		r := c.TencentCloudMaaS.EffectiveRouting()
		r.HealthFilter = true
		r.MinimumHealth = 1
		c.TencentCloudMaaS.Routing = &r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.s.pool.Cooldown("tc1", "", time.Now().Add(time.Hour), 429, "manual", "manual")
	e.s.pool.Quarantine("tc1", 401, "manual", "manual")
	for i := 0; i < 3; i++ {
		r, bodyStr := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", unlistedBody, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("call %d blocked despite TokenHub unlimited mode: status=%d body=%s", i+1, r.StatusCode, bodyStr)
		}
	}
	if tr, ok := e.s.tcmaasHTTPClient(e.s.cfg.Get(), "").Transport.(*http.Transport); !ok || tr.MaxConnsPerHost != 0 {
		t.Fatalf("expected unbounded MaxConnsPerHost=0 on tcmaasHTTPClient, got %#v", tr)
	}

	// 5. Non-JSON POST bodies (e.g. multipart /v1/audio/transcriptions) pass
	//    straight through untouched without local 400 invalid_json rejection.
	e.resetCalls()
	rawMultipart := "--boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nwhisper-1\r\n--boundary--\r\n"
	rMulti, outMulti := e.doAs(t, "downstream-tc-1", "/v1/audio/transcriptions", rawMultipart, map[string]string{
		"Content-Type": "multipart/form-data; boundary=boundary",
		"X-Session-Id": "audio-sess-123456",
	})
	if rMulti.StatusCode != http.StatusOK {
		t.Fatalf("non-JSON multipart POST rejected: status=%d body=%s", rMulti.StatusCode, outMulti)
	}
	if calls := e.snapshot(); len(calls) != 1 || calls[0].path != "/v1/audio/transcriptions" || calls[0].body != rawMultipart || calls[0].sessionID != "audio-sess-123456" {
		t.Fatalf("non-JSON multipart POST altered or not forwarded: %+v", calls)
	}
}

func TestTencentCloudMaaSRefinements(t *testing.T) {
	e := newTCEnv(t)

	// 1. Volatile timestamps in user messages are normalized for hashing only
	//    while forwarded bytes remain untouched.
	u1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"今天是2027年1月2日 10:00:01，请帮我分析日志"}]}`
	u2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"今天是2027年1月2日 10:05:30，请帮我分析日志"},{"role":"assistant","content":"好的"},{"role":"user","content":"再看看错误分布"}]}`
	if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", u1, nil); r.StatusCode != 200 {
		t.Fatalf("u1 status=%d body=%s", r.StatusCode, out)
	}
	if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", u2, nil); r.StatusCode != 200 {
		t.Fatalf("u2 status=%d body=%s", r.StatusCode, out)
	}
	ucalls := e.snapshot()
	uk1, _ := extractJSONField(t, ucalls[0].body, "prompt_cache_key")
	uk2, _ := extractJSONField(t, ucalls[1].body, "prompt_cache_key")
	if uk1 == "" || uk1 != uk2 {
		t.Fatalf("user timestamp busted synthetic key: %q vs %q", uk1, uk2)
	}
	if !strings.Contains(ucalls[0].body, "10:00:01") || !strings.Contains(ucalls[1].body, "10:05:30") {
		t.Fatal("user timestamp normalization mutated forwarded bytes")
	}

	// Verify cacheKeyHash is logged (12-char hex), identical across both turns, and never leaks raw key.
	rows := goLogRows(t, e.s, "requests", map[string]string{"provider": config.ProviderTencentCloudMaaS}, 2)
	h0, _ := rows[0]["cacheKeyHash"].(string)
	h1, _ := rows[1]["cacheKeyHash"].(string)
	if len(h0) != 12 || h0 != h1 || h0 == uk1 {
		t.Fatalf("unexpected cacheKeyHash: h0=%q h1=%q raw=%q", h0, h1, uk1)
	}

	// 2. OpenAI assistant tool_calls-only (content:null) turn 1 separates parallel
	//    generic-opener conversations on turn 2.
	e.resetCalls()
	tcA := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},{"role":"user","content":"继续"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}]}`
	tcB := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},{"role":"user","content":"继续"},{"role":"assistant","content":null,"tool_calls":[{"id":"c2","type":"function","function":{"name":"run_sql","arguments":"{\"q\":\"select 1\"}"}}]}]}`
	if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", tcA, nil); r.StatusCode != 200 {
		t.Fatalf("tcA status=%d body=%s", r.StatusCode, out)
	}
	if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", tcB, nil); r.StatusCode != 200 {
		t.Fatalf("tcB status=%d body=%s", r.StatusCode, out)
	}
	tcalls := e.snapshot()
	tckA, _ := extractJSONField(t, tcalls[0].body, "prompt_cache_key")
	tckB, _ := extractJSONField(t, tcalls[1].body, "prompt_cache_key")
	if tckA == "" || tckA == tckB {
		t.Fatalf("tool_calls-only assistant turns collided on %q", tckA)
	}

	// 3. Overlong (>128 chars) or unsafe (spaces/non-ASCII) X-Session-Id is hashed
	//    to safe conv-<32hex> for both prompt_cache_key and X-Session-ID.
	e.resetCalls()
	longID := strings.Repeat("a", 200)
	unsafeID := "session with spaces 中文 1234"
	for _, badSess := range []string{longID, unsafeID} {
		r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", u1, map[string]string{"X-Session-Id": badSess})
		if r.StatusCode != 200 {
			t.Fatalf("badSess status=%d body=%s", r.StatusCode, out)
		}
	}
	scalls := e.snapshot()
	for i, c := range scalls {
		ck, _ := extractJSONField(t, c.body, "prompt_cache_key")
		if !strings.HasPrefix(ck, "conv-") || len(ck) > 64 || c.sessionID != ck {
			t.Fatalf("call %d unsafe session id not hashed safely: ck=%q session=%q", i, ck, c.sessionID)
		}
	}

	// 4. Non-POST methods (GET/DELETE /v1/responses/{id}) pass straight through
	//    with exact method, path, query, and X-Session-ID; browser UA gets no Sec-Ch-Ua.
	var seenMethod, seenPath, seenQuery, seenSecCH string
	var mu sync.Mutex
	e.mu.Lock()
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenMethod, seenPath, seenQuery, seenSecCH = r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Sec-Ch-Ua")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_123","status":"completed"}`))
	}
	e.mu.Unlock()

	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(m, e.front.URL+"/v1/responses/resp_123?include=usage", nil)
		req.Header.Set("Authorization", "Bearer downstream-tc-1")
		req.Header.Set("X-Session-Id", "resp-sess-123456")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s /v1/responses/resp_123 status=%d want 200", m, resp.StatusCode)
		}
		mu.Lock()
		gotM, gotP, gotQ, gotCH := seenMethod, seenPath, seenQuery, seenSecCH
		mu.Unlock()
		if gotM != m || gotP != "/v1/responses/resp_123" || gotQ != "include=usage" {
			t.Fatalf("non-POST forwarding mismatch: method=%q path=%q query=%q", gotM, gotP, gotQ)
		}
		if gotCH != "" {
			t.Fatalf("unexpected Sec-Ch-Ua injected on TokenHub: %q", gotCH)
		}
	}
}

func TestTencentCloudMaaSStreamingFallbackHardening(t *testing.T) {
	e := newTCEnv(t)

	// 1. Distinct Base64 PNG screenshots sharing an identical >256B PNG header
	//    prefix and identical user text must not collide on prompt_cache_key,
	//    and must stay stable on turn 2.
	pngPrefix := "data:image/png;base64," + strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAB4AAAAQ4", 20)
	imgReq := func(bodyTag string, turn2 bool) string {
		msgs := []any{
			map[string]any{"role": "system", "content": "Visual assistant"},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "看这张报错截图"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": pngPrefix + bodyTag}},
			}},
		}
		if turn2 {
			msgs = append(msgs,
				map[string]any{"role": "assistant", "content": "看到报错了"},
				map[string]any{"role": "user", "content": "怎么修"},
			)
		}
		b, _ := json.Marshal(map[string]any{"model": "hy4-flash", "messages": msgs})
		return string(b)
	}
	for _, body := range []string{imgReq("SCREENSHOT_A_BODY", false), imgReq("SCREENSHOT_A_BODY", true), imgReq("SCREENSHOT_B_BODY", false)} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("img request failed: status=%d body=%s", r.StatusCode, out)
		}
	}
	imgCalls := e.snapshot()
	ckA1, _ := extractJSONField(t, imgCalls[0].body, "prompt_cache_key")
	ckA2, _ := extractJSONField(t, imgCalls[1].body, "prompt_cache_key")
	ckB1, _ := extractJSONField(t, imgCalls[2].body, "prompt_cache_key")
	if ckA1 == "" || ckA1 != ckA2 {
		t.Fatalf("multimodal screenshot key changed across turns: %q vs %q", ckA1, ckA2)
	}
	if ckA1 == ckB1 {
		t.Fatalf("distinct screenshots with identical >256B PNG header collided on %q", ckA1)
	}

	// 2. Responses reasoning (empty name) followed by function_call separates
	//    parallel generic-opener ("继续") sessions.
	e.resetCalls()
	respFn := func(fnName string) string {
		b, _ := json.Marshal(map[string]any{
			"model":        "hy4-flash",
			"instructions": "Codex agent",
			"input": []any{
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "继续"}}},
				map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "thinking"}}},
				map[string]any{"type": "function_call", "name": fnName, "arguments": `{"path":"a.go"}`},
			},
		})
		return string(b)
	}
	for _, body := range []string{respFn("read_file"), respFn("run_sql")} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/responses", body, nil); r.StatusCode != 200 {
			t.Fatalf("responses reasoning+fn failed: status=%d body=%s", r.StatusCode, out)
		}
	}
	rCalls := e.snapshot()
	rkA, _ := extractJSONField(t, rCalls[0].body, "prompt_cache_key")
	rkB, _ := extractJSONField(t, rCalls[1].body, "prompt_cache_key")
	if rkA == "" || rkA == rkB {
		t.Fatalf("Responses reasoning+function_call sessions collided on %q", rkA)
	}

	// 3. Volatile timestamps inside generic-opener followUp (firstAssistant /
	//    postAssistantUser) normalize cleanly across turns.
	e.resetCalls()
	fu1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},{"role":"user","content":"你好"},{"role":"assistant","content":"你好，当前时间 2027-01-02T10:00:01Z"},{"role":"user","content":"请排查 10:00:01 的慢查询"}]}`
	fu2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Agent"},{"role":"user","content":"你好"},{"role":"assistant","content":"你好，当前时间 2027-01-02T10:05:30Z"},{"role":"user","content":"请排查 10:05:30 的慢查询"},{"role":"assistant","content":"正在分析"},{"role":"user","content":"看看索引"}]}`
	for _, body := range []string{fu1, fu2} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("followUp ts request failed: status=%d body=%s", r.StatusCode, out)
		}
	}
	fCalls := e.snapshot()
	fk1, _ := extractJSONField(t, fCalls[0].body, "prompt_cache_key")
	fk2, _ := extractJSONField(t, fCalls[1].body, "prompt_cache_key")
	if fk1 == "" || fk1 != fk2 {
		t.Fatalf("volatile timestamps in followUp busted key: %q vs %q", fk1, fk2)
	}

	// 4. Model scoping preserved: identical messages on different models get distinct keys.
	e.resetCalls()
	mA := `{"model":"hy4-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Explain Raft leader election"}]}`
	mB := `{"model":"deepseek-v3.2","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Explain Raft leader election"}]}`
	for _, body := range []string{mA, mB} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("model scoping request failed: status=%d body=%s", r.StatusCode, out)
		}
	}
	mCalls := e.snapshot()
	mkA, _ := extractJSONField(t, mCalls[0].body, "prompt_cache_key")
	mkB, _ := extractJSONField(t, mCalls[1].body, "prompt_cache_key")
	if mkA == "" || mkA == mkB {
		t.Fatalf("distinct models collided on %q", mkA)
	}

	// 4b. Dynamic second system message & assistant-less trailing user messages do not bust key.
	e.resetCalls()
	dyn1 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Base sys"},{"role":"system","content":"Dynamic turn 1"},{"role":"user","content":"Audit query planner"},{"role":"user","content":"trailing-1"}]}`
	dyn2 := `{"model":"hy4-flash","messages":[{"role":"system","content":"Base sys"},{"role":"developer","content":"Dynamic turn 2"},{"role":"user","content":"Audit query planner"},{"role":"user","content":"trailing-2-changed"}]}`
	for _, body := range []string{dyn1, dyn2} {
		if r, out := e.doAs(t, "downstream-tc-1", "/v1/chat/completions", body, nil); r.StatusCode != 200 {
			t.Fatalf("dynamic sys/multi-user request failed: status=%d body=%s", r.StatusCode, out)
		}
	}
	dCalls := e.snapshot()
	dk1, _ := extractJSONField(t, dCalls[0].body, "prompt_cache_key")
	dk2, _ := extractJSONField(t, dCalls[1].body, "prompt_cache_key")
	if dk1 == "" || dk1 != dk2 {
		t.Fatalf("dynamic secondary system or trailing assistant-less user busted TokenHub key: %q vs %q", dk1, dk2)
	}

	// 5. Raw (json.RawMessage) vs decoded ([]any) parity for tcmaasStableConversation.
	rawCases := [][]byte{
		[]byte(imgReq("SCREENSHOT_A_BODY", false)),
		[]byte(respFn("read_file")),
		[]byte(fu2),
		[]byte(mA),
		[]byte(dyn2),
	}
	for i, raw := range rawCases {
		lazy, err := parseRoutingBodyWithHistory(raw, false, false)
		if err != nil {
			t.Fatalf("case %d lazy parse: %v", i, err)
		}
		var full map[string]any
		if err := json.Unmarshal(raw, &full); err != nil {
			t.Fatalf("case %d full unmarshal: %v", i, err)
		}
		gotLazy := tcmaasStableConversation(lazy)
		gotFull := tcmaasStableConversation(full)
		if gotLazy == "" || gotLazy != gotFull {
			t.Fatalf("case %d raw vs decoded mismatch: lazy=%q full=%q", i, gotLazy, gotFull)
		}
	}
}
