package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
)

func TestAdminRequiresUsernameAndDefaultsToWerelay12580(t *testing.T) {
	srv, err := New(t.TempDir(), Options{AdminPassword: "AdminStrongPassword123!"})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Empty username must be rejected even with the right password.
	c := &consoleClient{t: t, h: h}
	if code := c.login("", "AdminStrongPassword123!"); code != http.StatusUnauthorized {
		t.Fatalf("empty username login = %d, want 401", code)
	}
	if code := c.login("admin", "AdminStrongPassword123!"); code != http.StatusUnauthorized {
		t.Fatalf("wrong username login = %d, want 401", code)
	}
	if code := c.login(config.DefaultAdminUsername, "WrongPassword123!"); code != http.StatusUnauthorized {
		t.Fatalf("wrong password login = %d, want 401", code)
	}
	if code := c.login(config.DefaultAdminUsername, "AdminStrongPassword123!"); code != http.StatusOK || c.csrf == "" {
		t.Fatalf("valid admin login = %d, csrf=%q", code, c.csrf)
	}

	w := c.do(http.MethodGet, "/api/session", "")
	if w.Code != http.StatusOK {
		t.Fatalf("session = %d", w.Code)
	}
	var sess map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if sess["role"] != "admin" || sess["username"] != "werelay12580" || sess["authenticated"] != true {
		t.Fatalf("unexpected session payload: %v", sess)
	}

	// Sub-account cannot collide with the admin username.
	w = c.do(http.MethodPost, "/api/viewers", `{"username":"werelay12580","password":"viewer-pass-1","pools":["mistral"],"pages":["requests"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("viewer colliding with admin username = %d %s, want 400", w.Code, w.Body.String())
	}
}

func TestSetupRequiresExplicitUsernameAndBansRepeatedBlankAttempts(t *testing.T) {
	srv, err := New(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	sendSetup := func(cfIP, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(body))
		r.RemoteAddr = "172.18.0.1:12345"
		r.Header.Set("CF-Connecting-IP", cfIP)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Blank username must NOT default to werelay12580; repeated blank attempts trigger 429 ban.
	for i := 0; i < failLimitShort; i++ {
		if w := sendSetup("203.0.113.55", `{"password":"SetupPassword123!"}`); w.Code != http.StatusBadRequest {
			t.Fatalf("blank setup attempt %d = %d, want 400", i+1, w.Code)
		}
	}
	if w := sendSetup("203.0.113.55", `{"username":"werelay12580","password":"SetupPassword123!"}`); w.Code != http.StatusTooManyRequests {
		t.Fatalf("6th setup attempt from banned IP = %d, want 429", w.Code)
	}

	// Explicit username from a clean IP succeeds.
	if w := sendSetup("198.51.100.55", `{"username":"werelay12580","password":"SetupPassword123!"}`); w.Code != http.StatusOK {
		t.Fatalf("explicit setup = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := srv.cfg.Get().Admin.Username; got != "werelay12580" {
		t.Fatalf("setup admin username = %q, want werelay12580", got)
	}
}

func TestRepeatedEmptyCredentialsLoginTriggersRateLimitAndPermanentBan(t *testing.T) {
	srv, err := New(t.TempDir(), Options{AdminPassword: "AdminStrongPassword123!"})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	sendRaw := func(cfIP, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(body))
		r.RemoteAddr = "172.18.0.1:12345"
		r.Header.Set("CF-Connecting-IP", cfIP)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// 5 empty username/password attempts must trigger 429 rate limit.
	for i := 0; i < failLimitShort; i++ {
		if w := sendRaw("203.0.113.66", `{"username":"","password":""}`); w.Code != http.StatusUnauthorized {
			t.Fatalf("empty login attempt %d = %d, want 401", i+1, w.Code)
		}
	}
	if w := sendRaw("203.0.113.66", `{"username":"werelay12580","password":"AdminStrongPassword123!"}`); w.Code != http.StatusTooManyRequests {
		t.Fatalf("valid login after 5 empty attempts = %d, want 429", w.Code)
	}

	// 15th empty login attempt within an hour must permanently ban the IP (403).
	srv.admin.mu.Lock()
	for i := 0; i < loginBanFailures-1; i++ {
		srv.admin.fails["203.0.113.68"] = append(srv.admin.fails["203.0.113.68"], time.Now().Add(-10*time.Minute))
	}
	srv.admin.mu.Unlock()
	if w := sendRaw("203.0.113.68", `{"username":"","password":""}`); w.Code != http.StatusForbidden {
		t.Fatalf("15th empty login attempt = %d, want 403 permanent ban", w.Code)
	}
	if !srv.admin.banned("203.0.113.68") {
		t.Fatal("expected IP 203.0.113.68 to be permanently banned")
	}

	// 5 malformed JSON body attempts must also trigger 429 rate limit.
	for i := 0; i < failLimitShort; i++ {
		if w := sendRaw("203.0.113.67", `{bad`); w.Code != http.StatusBadRequest {
			t.Fatalf("bad body attempt %d = %d, want 400", i+1, w.Code)
		}
	}
	if w := sendRaw("203.0.113.67", `{"username":"werelay12580","password":"AdminStrongPassword123!"}`); w.Code != http.StatusTooManyRequests {
		t.Fatalf("valid login after 5 malformed attempts = %d, want 429", w.Code)
	}
}

func TestLoginRateLimitRespectsProxyAndBlocksDistributedSpraying(t *testing.T) {
	srv, err := New(t.TempDir(), Options{AdminPassword: "AdminStrongPassword123!"})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	sendLogin := func(remoteAddr, cfIP, user, pw string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"username": user, "password": pw})
		r := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(string(body)))
		r.RemoteAddr = remoteAddr
		r.Header.Set("Content-Type", "application/json")
		if cfIP != "" {
			r.Header.Set("CF-Connecting-IP", cfIP)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Behind a loopback proxy, 5 failures from attacker IP lock out only the attacker IP.
	for i := 0; i < 5; i++ {
		if w := sendLogin("127.0.0.1:12345", "203.0.113.10", "nonexistent", "wrong-pass-1"); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, w.Code)
		}
	}
	if w := sendLogin("127.0.0.1:12345", "203.0.113.10", config.DefaultAdminUsername, "AdminStrongPassword123!"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("attacker IP not rate limited: %d", w.Code)
	}
	if w := sendLogin("127.0.0.1:12345", "198.51.100.20", config.DefaultAdminUsername, "AdminStrongPassword123!"); w.Code != http.StatusOK {
		t.Fatalf("other client IP behind same proxy was erroneously blocked: %d", w.Code)
	}

	// Public (untrusted) peer cannot bypass rate limiting by rotating CF-Connecting-IP.
	for i := 0; i < 5; i++ {
		if w := sendLogin("203.0.113.99:5555", fmt.Sprintf("198.51.100.%d", 30+i), "ghost", "wrong-pass-1"); w.Code != http.StatusUnauthorized {
			t.Fatalf("untrusted attempt %d = %d, want 401", i+1, w.Code)
		}
	}
	if w := sendLogin("203.0.113.99:5555", "198.51.100.99", config.DefaultAdminUsername, "AdminStrongPassword123!"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("untrusted peer bypassed rate limit via spoofed CF-Connecting-IP: %d", w.Code)
	}

	// Distributed password spraying across 10 distinct IPs locks out the target username.
	for i := 0; i < failLimitUser; i++ {
		ip := fmt.Sprintf("203.0.113.%d", 100+i)
		if w := sendLogin("127.0.0.1:12345", ip, config.DefaultAdminUsername, "WrongSprayPass1!"); w.Code != http.StatusUnauthorized {
			t.Fatalf("spray %d = %d, want 401", i+1, w.Code)
		}
	}
	if w := sendLogin("127.0.0.1:12345", "198.51.100.200", config.DefaultAdminUsername, "AdminStrongPassword123!"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("distributed spray against admin username was not blocked: %d", w.Code)
	}
}

func TestSecurityHeadersAndOriginHardening(t *testing.T) {
	srv, err := New(t.TempDir(), Options{AdminPassword: "AdminStrongPassword123!"})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Security headers + no-store on /api/ endpoints.
	r := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
		"Cache-Control":          "no-store",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}

	// Even behind cloudflared (172.18.0.1 private peer), forged X-Forwarded-Host must NOT bypass sameOrigin.
	for _, peer := range []string{"203.0.113.50:4444", "172.18.0.1:54321"} {
		r = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"werelay12580","password":"AdminStrongPassword123!"}`))
		r.Host = "ods.yeschoy.io"
		r.RemoteAddr = peer
		r.Header.Set("Origin", "https://evil.example")
		r.Header.Set("X-Forwarded-Host", "evil.example")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("spoofed X-Forwarded-Host from peer %s bypassed sameOrigin: %d", peer, w.Code)
		}
	}

	// Cross-site Sec-Fetch-Site is rejected even when Origin is absent.
	r = httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site logout = %d, want 403", w.Code)
	}
}

func TestBlockExecPathOverrideViaAdminSettingsAPI(t *testing.T) {
	srv, err := New(t.TempDir(), Options{AdminPassword: "AdminStrongPassword123!"})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	admin := &consoleClient{t: t, h: h}
	if code := admin.login(config.DefaultAdminUsername, "AdminStrongPassword123!"); code != http.StatusOK {
		t.Fatalf("admin login = %d", code)
	}

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"mistral workerPython", http.MethodPut, "/api/mistral/settings", `{"settings":{"workerPython":"/bin/sh"}}`},
		{"mistral workerPath", http.MethodPut, "/api/mistral/settings", `{"settings":{"workerPath":"/etc/passwd"}}`},
		{"mistral bad proxy", http.MethodPut, "/api/mistral/settings", `{"settings":{"proxyUrls":["not a proxy url"]}}`},
		{"deploy python_bin", http.MethodPut, "/api/deploy/settings", `{"python_bin":"/bin/sh"}`},
		{"altapi python_bin", http.MethodPut, "/api/altapi/settings", `{"python_bin":"/bin/sh"}`},
		{"liner pythonBin", http.MethodPut, "/api/liner/settings", `{"pythonBin":"/bin/sh"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := admin.do(tc.method, tc.path, tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s = %d %s, want 400", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestKDFConcurrencyGatePreventsCPUExhaustion(t *testing.T) {
	srv, err := New(t.TempDir(), Options{AdminPassword: "AdminStrongPassword123!"})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Saturate all KDF concurrency slots.
	for i := 0; i < cap(srv.admin.kdfSem); i++ {
		srv.admin.kdfSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(srv.admin.kdfSem); i++ {
			<-srv.admin.kdfSem
		}
	}()

	r := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"werelay12580","password":"AdminStrongPassword123!"}`))
	r.RemoteAddr = "172.18.0.1:12345"
	r.Header.Set("CF-Connecting-IP", "198.51.100.77")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("saturated KDF login = %d, want 429", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429")
	}
}

func TestOversizedPasswordRejected(t *testing.T) {
	huge := strings.Repeat("a", maxPasswordBytes+1)
	if _, err := hashPassword(huge); err == nil {
		t.Fatal("oversized password was hashed")
	}
	h, err := hashPassword("NormalPass123!")
	if err != nil {
		t.Fatal(err)
	}
	if checkPassword(h, huge) {
		t.Fatal("oversized password passed checkPassword")
	}
}
