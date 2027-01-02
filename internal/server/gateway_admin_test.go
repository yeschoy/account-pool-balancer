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

func TestGatewayReplayAdminCRUDAndKeyResolution(t *testing.T) {
	var savedBody map[string]any
	var toggledBody map[string]any
	var deletedBody map[string]any

	mockGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/_gateway/replay/rules":
			if r.Method == http.MethodPost {
				_ = json.NewDecoder(r.Body).Decode(&savedBody)
				_, _ = w.Write([]byte(`{"ok":true,"rules":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"rules":[]}`))
		case "/_gateway/replay/rules/toggle":
			_ = json.NewDecoder(r.Body).Decode(&toggledBody)
			_, _ = w.Write([]byte(`{"ok":true,"rules":[]}`))
		case "/_gateway/replay/rules/delete":
			_ = json.NewDecoder(r.Body).Decode(&deletedBody)
			_, _ = w.Write([]byte(`{"ok":true,"rules":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGW.Close()

	tokFile := filepath.Join(t.TempDir(), "control.token")
	if err := os.WriteFile(tokFile, []byte("gw-tok-replay"), 0o600); err != nil {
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

	srcRawKey := "sk-opencode-source-test-0001"
	dstRawKey := "sk-tokenhub-target-test-0002"
	if _, err := srv.cfg.Update(-1, func(c *config.Config) error {
		c.ClientKeys = append(c.ClientKeys,
			config.ClientKey{
				ID:        "ck_src_oc",
				Name:      "newapi-opencode",
				Provider:  config.ProviderOpenCodeGo,
				Group:     "opencode-go",
				Key:       srcRawKey,
				KeyHash:   config.HashKey(srcRawKey),
				KeyPrefix: "sk-open",
				Enabled:   true,
			},
			config.ClientKey{
				ID:        "ck_dst_th",
				Name:      "internal-tokenhub",
				Provider:  config.ProviderTencentCloudMaaS,
				Group:     "tencentcloudmaas",
				Key:       dstRawKey,
				KeyHash:   config.HashKey(dstRawKey),
				KeyPrefix: "sk-toke",
				Enabled:   true,
			},
		)
		return nil
	}); err != nil {
		t.Fatalf("seed client keys: %v", err)
	}

	h := srv.Handler()
	lw := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"admin","password":"password123"}`))
	lr.RemoteAddr = "127.0.0.1:12345"
	h.ServeHTTP(lw, lr)
	var loginResp struct {
		CSRF string `json:"csrf"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &loginResp)
	cookies := lw.Result().Cookies()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if method != http.MethodGet {
			req.Header.Set("X-CSRF-Token", loginResp.CSRF)
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /api/gateway/replay/meta returns client key hashes without plaintext secrets.
	metaW := doReq(http.MethodGet, "/api/gateway/replay/meta", "")
	if metaW.Code != http.StatusOK {
		t.Fatalf("meta failed: %d %s", metaW.Code, metaW.Body.String())
	}
	if bytes.Contains(metaW.Body.Bytes(), []byte(srcRawKey)) || bytes.Contains(metaW.Body.Bytes(), []byte(dstRawKey)) {
		t.Fatalf("meta leaked raw client key plaintext: %s", metaW.Body.String())
	}
	if !bytes.Contains(metaW.Body.Bytes(), []byte(config.HashKey(srcRawKey))) {
		t.Fatalf("meta missing expected keyHash: %s", metaW.Body.String())
	}

	// 2. POST /api/gateway/replay/rules resolves sourceClientKeyIds + sourceKeys + targetClientKeyId.
	extraRaw := "sk-extra-pasted-source"
	saveW := doReq(http.MethodPost, "/api/gateway/replay/rules", `{
		"id": "opencode-to-tokenhub",
		"enabled": true,
		"sourceClientKeyIds": ["ck_src_oc"],
		"sourceKeys": ["`+extraRaw+`"],
		"sourcePaths": ["/v1/chat/completions"],
		"sampleRate": 0.1,
		"maxRpm": 30,
		"maxConcurrency": 4,
		"maxBodyBytes": 4194304,
		"timeoutSec": 120,
		"target": "active",
		"targetClientKeyId": "ck_dst_th",
		"modelMap": {"kimi-k2.5": "hy4-flash"}
	}`)
	if saveW.Code != http.StatusOK {
		t.Fatalf("save rule failed: %d %s", saveW.Code, saveW.Body.String())
	}
	if savedBody["targetApiKey"] != dstRawKey {
		t.Fatalf("expected resolved targetApiKey %q, got %#v", dstRawKey, savedBody["targetApiKey"])
	}
	gotHashes, _ := savedBody["sourceKeyHashes"].([]any)
	wantH1, wantH2 := config.HashKey(srcRawKey), config.HashKey(extraRaw)
	found1, found2 := false, false
	for _, x := range gotHashes {
		if x == wantH1 {
			found1 = true
		}
		if x == wantH2 {
			found2 = true
		}
	}
	if !found1 || !found2 {
		t.Fatalf("expected both hashed source keys (%s, %s), got %#v", wantH1, wantH2, gotHashes)
	}

	// 3. Toggle & delete proxy cleanly.
	togW := doReq(http.MethodPost, "/api/gateway/replay/rules/toggle", `{"id":"opencode-to-tokenhub","enabled":false}`)
	if togW.Code != http.StatusOK || toggledBody["id"] != "opencode-to-tokenhub" || toggledBody["enabled"] != false {
		t.Fatalf("toggle failed: %d %#v", togW.Code, toggledBody)
	}
	delW := doReq(http.MethodPost, "/api/gateway/replay/rules/delete", `{"id":"opencode-to-tokenhub"}`)
	if delW.Code != http.StatusOK || deletedBody["id"] != "opencode-to-tokenhub" {
		t.Fatalf("delete failed: %d %#v", delW.Code, deletedBody)
	}
}
