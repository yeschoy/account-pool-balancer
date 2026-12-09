package server

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loginFrom posts a console login through a proxy peer, with the real client
// in CF-Connecting-IP (empty: no header).
func loginFrom(t *testing.T, e *mistralEnv, peer, client, user, pw string) int {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"username": user, "password": pw})
	r := httptest.NewRequest("POST", "/api/login", strings.NewReader(string(b)))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = peer + ":40000"
	if client != "" {
		r.Header.Set("CF-Connecting-IP", client)
	}
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	return w.Code
}

func TestLoginBanAfterFifteenFailuresInAnHour(t *testing.T) {
	e := newMistralEnv(t)
	h := e.s.Handler()
	admin := &consoleClient{t: t, h: h}
	rec := httptest.NewRecorder()
	admin.csrf = e.s.admin.create(rec, httptest.NewRequest("POST", "/api/login", nil)).csrf
	admin.cookies = rec.Result().Cookies()
	if w := admin.do("POST", "/api/viewers", `{"username":"ops","password":"viewer-pass-1","pools":["mistral"],"pages":["requests"]}`); w.Code != 200 {
		t.Fatalf("create viewer %d", w.Code)
	}
	const proxy, bad, good = "172.18.0.2", "203.0.113.9", "198.51.100.7"
	seed := func(ip string, n int, age time.Duration) {
		e.s.admin.mu.Lock()
		for range n {
			e.s.admin.fails[ip] = append(e.s.admin.fails[ip], time.Now().Add(-age))
		}
		e.s.admin.mu.Unlock()
	}

	// 14 earlier failures in the hour (outside the 60 s limiter), the 15th bans.
	seed(bad, 14, 30*time.Minute)
	if code := loginFrom(t, e, proxy, bad, "ops", "wrong-password"); code != 403 {
		t.Fatalf("15th failure = %d, want 403 ban", code)
	}
	if code := loginFrom(t, e, proxy, bad, "ops", "viewer-pass-1"); code != 403 {
		t.Fatalf("banned IP logged in: %d", code)
	}
	// The ban is per real client, not the shared proxy peer.
	if code := loginFrom(t, e, proxy, good, "ops", "viewer-pass-1"); code != 200 {
		t.Fatalf("other client behind the same proxy: %d", code)
	}
	// Failures older than an hour do not count.
	seed("203.0.113.20", 14, 2*time.Hour)
	if code := loginFrom(t, e, proxy, "203.0.113.20", "ops", "wrong-password"); code != 401 {
		t.Fatalf("stale failures banned: %d", code)
	}
	// A private address (proxy without client headers) is never banned.
	seed(proxy, 30, 30*time.Minute)
	if code := loginFrom(t, e, proxy, "", "ops", "wrong-password"); code != 401 {
		t.Fatalf("private peer banned: %d", code)
	}
	// The ban survives a restart.
	if !newAdminAuth(filepath.Join(e.s.dataDir, "sessions.json")).banned(bad) {
		t.Fatal("ban not persisted")
	}

	// Sub-accounts cannot see or lift bans.
	v := &consoleClient{t: t, h: h}
	if code := v.login("ops", "viewer-pass-1"); code != 200 {
		t.Fatalf("viewer login %d", code)
	}
	if w := v.do("GET", "/api/login-bans", ""); w.Code != 403 {
		t.Fatalf("viewer listed bans: %d", w.Code)
	}
	if w := v.do("DELETE", "/api/login-bans/"+bad, ""); w.Code != 403 {
		t.Fatalf("viewer unbanned: %d", w.Code)
	}

	w := admin.do("GET", "/api/login-bans", "")
	var list struct {
		Bans      []loginBan
		Failures  int
		WindowMin int
	}
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Bans) != 1 || list.Bans[0].IP != bad || list.Bans[0].Failures != 15 || list.Failures != 15 || list.WindowMin != 60 {
		t.Fatalf("ban list %d %s", w.Code, w.Body.String())
	}
	if w := admin.do("DELETE", "/api/login-bans/"+bad, ""); w.Code != 200 {
		t.Fatalf("unban %d %s", w.Code, w.Body.String())
	}
	if w := admin.do("DELETE", "/api/login-bans/"+bad, ""); w.Code != 404 {
		t.Fatalf("second unban %d", w.Code)
	}
	if code := loginFrom(t, e, proxy, bad, "ops", "viewer-pass-1"); code != 200 {
		t.Fatalf("unbanned IP login %d", code)
	}
	if newAdminAuth(filepath.Join(e.s.dataDir, "sessions.json")).banned(bad) {
		t.Fatal("unban not persisted")
	}
}
