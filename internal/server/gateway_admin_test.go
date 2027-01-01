package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"account-pool-balancer/internal/config"
)

func TestStandbyBootAndPromoteReloadsStateAndSessions(t *testing.T) {
	dir := t.TempDir()
	// Start active slot A to initialize config, metadata, and an admin session.
	activeSrv, err := New(dir, Options{
		AdminUsername: "admin",
		AdminPassword: "password123",
		Slot:          "blue",
		Revision:      "rev-blue",
	})
	if err != nil {
		t.Fatalf("new active server: %v", err)
	}
	t.Cleanup(func() { activeSrv.logs.Close() })

	// Start standby slot B sharing the same dataDir.
	tokFile := filepath.Join(t.TempDir(), "control.token")
	if err := os.WriteFile(tokFile, []byte("secret-gw-token-123456\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	standbySrv, err := New(dir, Options{
		Slot:             "green",
		Revision:         "rev-green",
		Standby:          true,
		GatewayTokenFile: tokFile,
	})
	if err != nil {
		t.Fatalf("new standby server: %v", err)
	}
	t.Cleanup(func() { standbySrv.logs.Close() })

	if !standbySrv.IsStandby() {
		t.Fatal("standby server should start with IsStandby() == true")
	}

	// Simulate live changes on active slot A AFTER standby slot B booted:
	// 1. Admin logs in on active slot A -> writes sessions.json
	loginBody := `{"username":"admin","password":"password123"}`
	lw := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(loginBody))
	lr.RemoteAddr = "127.0.0.1:12345"
	activeSrv.Handler().ServeHTTP(lw, lr)
	if lw.Code != http.StatusOK {
		t.Fatalf("active login failed: %d %s", lw.Code, lw.Body.String())
	}
	cookies := lw.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie from login")
	}
	var loginResp struct {
		CSRF string `json:"csrf"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &loginResp)

	// 2. Active slot A updates config.json (add a client key) and flushes handoff.
	if _, err := activeSrv.cfg.Update(-1, func(c *config.Config) error {
		c.ClientKeys = append(c.ClientKeys, config.ClientKey{
			ID:       "ck_new_after_stage",
			Name:     "after-stage",
			Provider: config.ProviderMistral,
			Group:    "mistral",
			Key:      "sk-after-stage-test-key-0123456789abcdef",
			KeyHash:  config.HashKey("sk-after-stage-test-key-0123456789abcdef"),
			Enabled:  true,
		})
		return nil
	}); err != nil {
		t.Fatalf("update config on active slot: %v", err)
	}
	if err := activeSrv.BeginHandoff(); err != nil {
		t.Fatalf("BeginHandoff: %v", err)
	}

	// Verify /_internal/slot-info requires valid Bearer token.
	h := standbySrv.Handler()
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/_internal/slot-info", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauth.Code)
	}

	infoReq := httptest.NewRequest(http.MethodGet, "/_internal/slot-info", nil)
	infoReq.Header.Set("Authorization", "Bearer secret-gw-token-123456")
	infoW := httptest.NewRecorder()
	h.ServeHTTP(infoW, infoReq)
	if infoW.Code != http.StatusOK {
		t.Fatalf("slot-info failed: %d %s", infoW.Code, infoW.Body.String())
	}
	var info slotInfoResponse
	if err := json.Unmarshal(infoW.Body.Bytes(), &info); err != nil {
		t.Fatalf("unmarshal slot-info: %v", err)
	}
	if info.Slot != "green" || info.Revision != "rev-green" || !info.Standby {
		t.Fatalf("unexpected slot-info: %+v", info)
	}

	// Promote standby slot B via /_internal/handoff {"mode":"active"}.
	promReq := httptest.NewRequest(http.MethodPost, "/_internal/handoff", bytes.NewBufferString(`{"mode":"active"}`))
	promReq.Header.Set("Authorization", "Bearer secret-gw-token-123456")
	promW := httptest.NewRecorder()
	h.ServeHTTP(promW, promReq)
	if promW.Code != http.StatusOK {
		t.Fatalf("promote failed: %d %s", promW.Code, promW.Body.String())
	}
	if standbySrv.IsStandby() {
		t.Fatal("promoted server should no longer be in standby")
	}

	// Standby slot B should now see the config update made on slot A!
	found := false
	for _, ck := range standbySrv.cfg.Get().ClientKeys {
		if ck.ID == "ck_new_after_stage" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("promoted server did not reload latest config.json")
	}

	// Admin cookie created on slot A should be accepted by slot B immediately (zero forced logout!).
	sessReq := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	for _, c := range cookies {
		sessReq.AddCookie(c)
	}
	sessW := httptest.NewRecorder()
	h.ServeHTTP(sessW, sessReq)
	var sessResp struct {
		Authenticated bool   `json:"authenticated"`
		Role          string `json:"role"`
	}
	_ = json.Unmarshal(sessW.Body.Bytes(), &sessResp)
	if !sessResp.Authenticated || sessResp.Role != "admin" {
		t.Fatalf("admin session from slot A did not survive promotion to slot B: %s", sessW.Body.String())
	}
}

func TestGatewayAdminAPIAuthAndProxy(t *testing.T) {
	var gotAuth string
	var gotSwitchedSlot string
	mockGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/_gateway/status":
			_, _ = w.Write([]byte(`{"active_slot":"blue","standby_slot":"green"}`))
		case "/_gateway/replay/rules":
			_, _ = w.Write([]byte(`{"rules":[]}`))
		case "/_gateway/switch":
			var req struct {
				Slot string `json:"slot"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotSwitchedSlot = req.Slot
			_, _ = w.Write([]byte(`{"previous_slot":"blue","active_slot":"green","switched":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGW.Close()

	tokFile := filepath.Join(t.TempDir(), "control.token")
	if err := os.WriteFile(tokFile, []byte("gw-tok-xyz"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(t.TempDir(), Options{
		AdminUsername:     "admin",
		AdminPassword:     "password123",
		Slot:              "blue",
		Revision:          "abc1234",
		GatewayControlURL: mockGW.URL,
		GatewayTokenFile:  tokFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.logs.Close() })
	h := srv.Handler()

	// Unauthenticated request -> 401
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/gateway/status", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth gateway status, got %d", w.Code)
	}

	// Admin login
	lw := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"admin","password":"password123"}`))
	lr.RemoteAddr = "127.0.0.1:12345"
	h.ServeHTTP(lw, lr)
	var loginResp struct {
		CSRF string `json:"csrf"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &loginResp)
	cookies := lw.Result().Cookies()

	// Admin GET /api/gateway/status
	stReq := httptest.NewRequest(http.MethodGet, "/api/gateway/status", nil)
	for _, c := range cookies {
		stReq.AddCookie(c)
	}
	stW := httptest.NewRecorder()
	h.ServeHTTP(stW, stReq)
	if stW.Code != http.StatusOK {
		t.Fatalf("admin gateway status failed: %d %s", stW.Code, stW.Body.String())
	}
	if gotAuth != "Bearer gw-tok-xyz" {
		t.Fatalf("expected gateway Bearer token, got %q", gotAuth)
	}

	// Admin POST /api/gateway/switch
	swReq := httptest.NewRequest(http.MethodPost, "/api/gateway/switch", bytes.NewBufferString(`{"slot":"green"}`))
	swReq.Header.Set("X-CSRF-Token", loginResp.CSRF)
	for _, c := range cookies {
		swReq.AddCookie(c)
	}
	swW := httptest.NewRecorder()
	h.ServeHTTP(swW, swReq)
	if swW.Code != http.StatusOK {
		t.Fatalf("admin gateway switch failed: %d %s", swW.Code, swW.Body.String())
	}
	if gotSwitchedSlot != "green" {
		t.Fatalf("expected switch target green, got %q", gotSwitchedSlot)
	}
}
