package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"account-pool-balancer/internal/stats"
)

type consoleClient struct {
	t       *testing.T
	h       http.Handler
	cookies []*http.Cookie
	csrf    string
}

func (c *consoleClient) do(method, path, body string) *httptest.ResponseRecorder {
	c.t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	if c.csrf != "" {
		r.Header.Set("X-CSRF-Token", c.csrf)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	if ck := w.Result().Cookies(); len(ck) > 0 {
		c.cookies = ck
	}
	return w
}

func (c *consoleClient) login(user, pw string) int {
	c.t.Helper()
	b, _ := json.Marshal(map[string]string{"username": user, "password": pw})
	w := c.do("POST", "/api/login", string(b))
	var out struct{ CSRF string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	c.csrf = out.CSRF
	return w.Code
}

func TestViewerScopedReadOnlyAccess(t *testing.T) {
	e := newMistralEnv(t)
	h := e.s.Handler()
	admin := &consoleClient{t: t, h: h}
	login := httptest.NewRecorder()
	admin.csrf = e.s.admin.create(login, httptest.NewRequest("POST", "/api/login", nil)).csrf
	admin.cookies = login.Result().Cookies()

	w := admin.do("POST", "/api/viewers", `{"username":"ops","password":"viewer-pass-1","pools":["mistral"],"pages":["requests"]}`)
	if w.Code != 200 {
		t.Fatalf("create viewer %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "pbkdf2") {
		t.Fatal("password hash returned to the console")
	}
	var created viewerView
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if w := admin.do("POST", "/api/viewers", `{"username":"OPS","password":"viewer-pass-1","pools":[],"pages":[]}`); w.Code != 400 {
		t.Fatalf("duplicate username accepted: %d", w.Code)
	}
	if w := admin.do("POST", "/api/viewers", `{"username":"x2","password":"viewer-pass-1","pools":["unknown-pool"],"pages":[]}`); w.Code != 400 {
		t.Fatalf("ungrantable pool accepted: %d", w.Code)
	}
	if w := admin.do("POST", "/api/viewers", `{"username":"x3","password":"viewer-pass-1","pools":[],"pages":["routing"]}`); w.Code != 400 {
		t.Fatalf("ungrantable page accepted: %d", w.Code)
	}

	v := &consoleClient{t: t, h: h}
	if code := v.login("ops", "wrong-password"); code != 401 {
		t.Fatalf("wrong password %d", code)
	}
	if code := v.login("nobody", "viewer-pass-1"); code != 401 {
		t.Fatalf("unknown user %d", code)
	}
	if code := v.login("ops", "viewer-pass-1"); code != 200 || v.csrf == "" {
		t.Fatalf("viewer login %d", code)
	}

	w = v.do("GET", "/api/session", "")
	var sess map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &sess)
	if sess["role"] != "viewer" || sess["username"] != "ops" || sess["authenticated"] != true {
		t.Fatalf("session %v", sess)
	}

	w = v.do("GET", "/api/pools", "")
	var pools struct{ Pools []struct{ Provider string } }
	_ = json.Unmarshal(w.Body.Bytes(), &pools)
	if w.Code != 200 || len(pools.Pools) != 1 || pools.Pools[0].Provider != "mistral" {
		t.Fatalf("pools %d %s", w.Code, w.Body.String())
	}

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/logs/requests?provider=mistral&limit=10", 200},
		{"GET", "/api/viewer/accounts?provider=mistral", 200},
		{"GET", "/api/logs/requests?provider=river", 403},
		{"GET", "/api/logs/requests", 403},
		{"GET", "/api/logs/errors?provider=mistral", 403},
		{"GET", "/api/logs/details?provider=mistral", 403},
		{"GET", "/api/gateway/status", 403},
		{"POST", "/api/gateway/switch", 403},
		{"GET", "/api/viewer/accounts?provider=river", 403},
		{"GET", "/api/accounts?provider=mistral", 403},
		{"GET", "/api/settings?provider=mistral", 403},
		{"GET", "/api/overview?provider=mistral", 403},
		{"GET", "/api/accounts?provider=river", 403},
		{"GET", "/api/client-keys", 403},
		{"GET", "/api/viewers", 403},
		{"PUT", "/api/settings?provider=mistral", 403},
		{"PUT", "/api/pools/mistral", 403},
		{"DELETE", "/api/logs/requests", 403},
		{"DELETE", "/api/logs/requests/log/x", 403},
		{"POST", "/api/viewers", 403},
	} {
		body := ""
		if tc.method != "GET" {
			body = "{}"
		}
		if w := v.do(tc.method, tc.path, body); w.Code != tc.want {
			t.Errorf("%s %s = %d %s, want %d", tc.method, tc.path, w.Code, w.Body.String(), tc.want)
		}
	}

	// Grants are read live: widening them needs no re-login.
	if w := admin.do("PUT", "/api/viewers/"+created.ID, `{"username":"ops","pools":["mistral","river"],"pages":["requests","errors"],"enabled":true}`); w.Code != 200 {
		t.Fatalf("update %d %s", w.Code, w.Body.String())
	}
	if w := v.do("GET", "/api/logs/errors?provider=river", ""); w.Code != 200 {
		t.Fatalf("widened grant %d %s", w.Code, w.Body.String())
	}

	// Sessions persist with their owner across restarts.
	if _, s := newAdminAuth(filepath.Join(e.s.dataDir, "sessions.json")).get(httptest.NewRequest("GET", "/", nil)); s != nil {
		t.Fatal("cookieless request found a session")
	}
	r := httptest.NewRequest("GET", "/", nil)
	for _, ck := range v.cookies {
		r.AddCookie(ck)
	}
	if _, s := newAdminAuth(filepath.Join(e.s.dataDir, "sessions.json")).get(r); s == nil || s.user != created.ID {
		t.Fatalf("reloaded viewer session %+v", s)
	}

	// Own password change works and keeps the viewer scoped.
	if w := v.do("POST", "/api/password", `{"old":"viewer-pass-1","new":"viewer-pass-2"}`); w.Code != 200 {
		t.Fatalf("viewer password %d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(v.do("GET", "/api/session", "").Body.Bytes(), &sess)
	v.csrf, _ = sess["csrf"].(string)
	if sess["role"] != "viewer" {
		t.Fatalf("after password change %v", sess)
	}

	// Disabling ends the session immediately.
	if w := admin.do("PUT", "/api/viewers/"+created.ID, `{"username":"ops","pools":["mistral"],"pages":["requests"],"enabled":false}`); w.Code != 200 {
		t.Fatalf("disable %d", w.Code)
	}
	if w := v.do("GET", "/api/logs/requests?provider=mistral", ""); w.Code != 401 {
		t.Fatalf("disabled viewer still reads logs: %d", w.Code)
	}
	if code := (&consoleClient{t: t, h: h}).login("ops", "viewer-pass-2"); code != 401 {
		t.Fatalf("disabled viewer logged in: %d", code)
	}

	// The admin keeps full access and can delete the user.
	if w := admin.do("GET", "/api/settings?provider=mistral", ""); w.Code != 200 {
		t.Fatalf("admin settings %d", w.Code)
	}
	if w := admin.do("DELETE", "/api/viewers/"+created.ID, ""); w.Code != 200 {
		t.Fatalf("delete %d", w.Code)
	}
	if len(e.s.cfg.Get().Viewers) != 0 {
		t.Fatal("viewer not removed")
	}
}

func TestViewerOverviewAndAccountsAreRedacted(t *testing.T) {
	e := newMistralEnv(t)
	h := e.s.Handler()
	admin := &consoleClient{t: t, h: h}
	login := httptest.NewRecorder()
	admin.csrf = e.s.admin.create(login, httptest.NewRequest("POST", "/api/login", nil)).csrf
	admin.cookies = login.Result().Cookies()

	secrets := []string{"sk-viewer-secret-0123456789", "proxy-user", "proxy-pass", "proxy.example", "owner@example.com", "private note"}
	w := admin.do("POST", "/api/accounts", `{"provider":"mistral","name":"visible-acct","runtimeKey":"sk-viewer-secret-0123456789","proxyUrl":"http://proxy-user:proxy-pass@proxy.example:8080","email":"owner@example.com","note":"private note"}`)
	if w.Code != 200 {
		t.Fatalf("create account %d %s", w.Code, w.Body.String())
	}
	adminView := admin.do("GET", "/api/accounts?provider=mistral", "").Body.String()
	for _, s := range secrets {
		if !strings.Contains(adminView, s) {
			t.Fatalf("admin account view lacks %q, so the redaction check proves nothing: %s", s, adminView)
		}
	}
	if w := admin.do("POST", "/api/viewers", `{"username":"ops","password":"viewer-pass-1","pools":["mistral"],"pages":["overview","accounts","pools"]}`); w.Code != 200 {
		t.Fatalf("create viewer %d %s", w.Code, w.Body.String())
	}
	v := &consoleClient{t: t, h: h}
	if code := v.login("ops", "viewer-pass-1"); code != 200 {
		t.Fatalf("viewer login %d", code)
	}

	w = v.do("GET", "/api/accounts?provider=mistral", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "visible-acct") {
		t.Fatalf("viewer accounts %d %s", w.Code, w.Body.String())
	}
	for _, s := range secrets {
		if strings.Contains(w.Body.String(), s) {
			t.Errorf("viewer account list leaks %q: %s", s, w.Body.String())
		}
	}
	w = v.do("GET", "/api/overview?provider=mistral", "")
	if w.Code != 200 {
		t.Fatalf("viewer overview %d %s", w.Code, w.Body.String())
	}
	for _, s := range secrets {
		if strings.Contains(w.Body.String(), s) {
			t.Errorf("viewer overview leaks %q", s)
		}
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/pools", 200},
		{"GET", "/api/accounts", 403},
		{"GET", "/api/accounts?provider=river", 403},
		{"GET", "/api/overview?provider=river", 403},
		{"GET", "/api/overview", 403},
		{"GET", "/api/logs/requests?provider=mistral", 403},
		{"GET", "/api/staging?provider=mistral", 403},
		{"GET", "/api/accounts/x/keys", 403},
		{"POST", "/api/accounts", 403},
		{"POST", "/api/accounts/x/refresh-quota", 403},
		{"PUT", "/api/pools/mistral", 403},
		{"POST", "/api/stats/reset-cache-rate?provider=mistral", 403},
	} {
		body := ""
		if tc.method != "GET" {
			body = "{}"
		}
		if w := v.do(tc.method, tc.path, body); w.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
}

func TestViewerOverviewDropsEgressAndCacheRange(t *testing.T) {
	o := map[string]any{
		"stats":        stats.Summary{Proxies: map[string]stats.Bucket{"http://proxy.example:8080": {}}},
		"factoryUsage": factoryUsageTotals{Accounts: []factoryUsageAccount{{AccountID: "a", Email: "owner@example.com"}}},
		"cacheRange":   &cacheRangeOverview{Requests: 3},
	}
	viewerOverview(o)
	b, _ := json.Marshal(o)
	for _, s := range []string{"proxy.example", "owner@example.com"} {
		if strings.Contains(string(b), s) {
			t.Errorf("viewer overview keeps %q: %s", s, b)
		}
	}
	if o["cacheRange"] != nil {
		t.Errorf("cache range kept: %v", o["cacheRange"])
	}
}

func TestViewerDetailsAndGatewayPermissions(t *testing.T) {
	e := newMistralEnv(t)

	// Wire up a fake gateway control server so /api/gateway/status and /api/gateway/switch
	// exercise the real proxy path for granted viewers.
	activeSlot := "blue"
	fakeGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"active_slot": activeSlot, "standby_slot": "green"})
		case "/_gateway/replay/rules":
			writeJSON(w, http.StatusOK, map[string]any{"rules": []any{}})
		case "/_gateway/switch":
			var req struct {
				Slot string `json:"slot"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			prev := activeSlot
			activeSlot = req.Slot
			writeJSON(w, http.StatusOK, map[string]any{"previous_slot": prev, "active_slot": activeSlot, "switched": prev != activeSlot})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeGW.Close()
	e.s.gatewayControlURL = fakeGW.URL
	e.s.slot = "blue"

	h := e.s.Handler()
	admin := &consoleClient{t: t, h: h}
	login := httptest.NewRecorder()
	admin.csrf = e.s.admin.create(login, httptest.NewRequest("POST", "/api/login", nil)).csrf
	admin.cookies = login.Result().Cookies()

	// Create viewer with only details on mistral (no gateway).
	w := admin.do("POST", "/api/viewers", `{"username":"ops-det","password":"viewer-pass-1","pools":["mistral"],"pages":["details"]}`)
	if w.Code != 200 {
		t.Fatalf("create viewer %d %s", w.Code, w.Body.String())
	}
	var created viewerView
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	v := &consoleClient{t: t, h: h}
	if code := v.login("ops-det", "viewer-pass-1"); code != 200 {
		t.Fatalf("login %d", code)
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/api/logs/details?provider=mistral&limit=10", "", 200},
		{"GET", "/api/logs/details?provider=river&limit=10", "", 403},
		{"GET", "/api/logs/details?limit=10", "", 403},
		{"DELETE", "/api/logs/details", "{}", 403},
		{"GET", "/api/gateway/status", "", 403},
		{"POST", "/api/gateway/switch", `{"slot":"green"}`, 403},
	} {
		if got := v.do(tc.method, tc.path, tc.body); got.Code != tc.want {
			t.Errorf("details-only viewer: %s %s = %d %s, want %d", tc.method, tc.path, got.Code, got.Body.String(), tc.want)
		}
	}

	// Grant gateway (service-wide, even with 0 pools!) and revoke details.
	if w := admin.do("PUT", "/api/viewers/"+created.ID, `{"username":"ops-det","pools":[],"pages":["gateway"],"enabled":true}`); w.Code != 200 {
		t.Fatalf("update viewer %d %s", w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/api/logs/details?provider=mistral", "", 403},
		{"GET", "/api/gateway/status", "", 200},
		{"POST", "/api/gateway/switch", `{"slot":"green"}`, 200},
		{"POST", "/api/gateway/auto-failover", `{"enabled":true}`, 403},
		{"GET", "/api/gateway/replay/meta", "", 403},
		{"POST", "/api/gateway/replay/rules", `{"id":"x"}`, 403},
		{"POST", "/api/gateway/replay/rules/toggle", `{"id":"x","enabled":false}`, 403},
		{"POST", "/api/gateway/replay/rules/delete", `{"id":"x"}`, 403},
		{"POST", "/api/gateway/replay/reload", `{}`, 403},
		{"POST", "/api/gateway/replay/reset-stats", `{}`, 403},
	} {
		if got := v.do(tc.method, tc.path, tc.body); got.Code != tc.want {
			t.Errorf("gateway viewer: %s %s = %d %s, want %d", tc.method, tc.path, got.Code, got.Body.String(), tc.want)
		}
	}
	if activeSlot != "green" {
		t.Fatalf("expected activeSlot=green after viewer switch, got %q", activeSlot)
	}

	// Revoking gateway takes effect immediately without re-login.
	if w := admin.do("PUT", "/api/viewers/"+created.ID, `{"username":"ops-det","pools":[],"pages":[],"enabled":true}`); w.Code != 200 {
		t.Fatalf("revoke gateway %d %s", w.Code, w.Body.String())
	}
	if got := v.do("GET", "/api/gateway/status", ""); got.Code != 403 {
		t.Errorf("revoked gateway status = %d, want 403", got.Code)
	}
	if got := v.do("POST", "/api/gateway/switch", `{"slot":"blue"}`); got.Code != 403 {
		t.Errorf("revoked gateway switch = %d, want 403", got.Code)
	}
}
