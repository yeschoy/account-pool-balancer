package server

import (
	"account-pool-balancer/internal/fsutil"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pbkdf2Iter       = 600000
	maxPBKDF2Iter    = 2000000
	maxPasswordBytes = 256
	sessionCookie    = "odb_session"
	sessionTTL       = 24 * time.Hour

	failWindowShort   = time.Minute
	failLimitShort    = 5
	failWindowUser    = 15 * time.Minute
	failLimitUser     = 10
	maxFailBuckets    = 10000
	maxConcurrentKDF  = 4
	kdfWaitTimeout    = 250 * time.Millisecond
)

var (
	dummyHashOnce sync.Once
	dummyHashVal  string
)

func dummyPasswordHash() string {
	dummyHashOnce.Do(func() {
		h, err := hashPassword("dummy-constant-time-pad")
		if err == nil {
			dummyHashVal = h
		}
	})
	return dummyHashVal
}

func hashPassword(pw string) (string, error) {
	if len(pw) < 8 {
		return "", errors.New("password must be at least 8 characters")
	}
	if len(pw) > maxPasswordBytes {
		return "", errors.New("password must be at most 256 bytes")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter, hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

func checkPassword(stored, pw string) bool {
	if len(pw) == 0 || len(pw) > maxPasswordBytes {
		return false
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 || iter > maxPBKDF2Iter {
		return false
	}
	salt, err1 := hex.DecodeString(parts[2])
	want, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(salt) == 0 || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

type adminSession struct {
	csrf    string
	expires time.Time
	// user is the config.Viewer ID of a sub-account session; "" is the admin.
	user string
}

type adminAuth struct {
	mu        sync.Mutex
	sessions  map[string]*adminSession // by sha256 of the cookie token, so the file never holds a usable token
	fails     map[string][]time.Time   // failed logins per client IP, last loginBanWindow
	userFails map[string][]time.Time   // failed logins per username, last failWindowUser
	kdfSem    chan struct{}
	path      string // sessions file; empty: sessions live in memory only
	bans      map[string]loginBan
	banPath   string // ip-bans.json next to the sessions file
}

// newAdminAuth makes the login state; with a path, sessions survive restarts
// (a redeploy would otherwise log everyone out).
func newAdminAuth(path string) *adminAuth {
	a := &adminAuth{
		sessions:  map[string]*adminSession{},
		fails:     map[string][]time.Time{},
		userFails: map[string][]time.Time{},
		kdfSem:    make(chan struct{}, maxConcurrentKDF),
		path:      path,
	}
	if path != "" {
		a.banPath = filepath.Join(filepath.Dir(path), "ip-bans.json")
	}
	a.loadBans()
	if path == "" {
		return a
	}
	var saved map[string]struct {
		CSRF    string    `json:"csrf"`
		Expires time.Time `json:"expires"`
		User    string    `json:"user"`
	}
	if fsutil.ReadJSON(path, &saved) == nil {
		now := time.Now()
		for k, v := range saved {
			if v.Expires.After(now) && v.CSRF != "" {
				a.sessions[k] = &adminSession{csrf: v.CSRF, expires: v.Expires, user: v.User}
			}
		}
	}
	return a
}

// reloadFromDisk refreshes persisted admin sessions and IP bans when a warm
// standby slot is promoted to active, so browser sessions created on the
// previous slot remain logged in without interruption.
func (a *adminAuth) reloadFromDisk() {
	if a == nil || a.path == "" {
		return
	}
	var saved map[string]struct {
		CSRF    string    `json:"csrf"`
		Expires time.Time `json:"expires"`
		User    string    `json:"user"`
	}
	if fsutil.ReadJSON(a.path, &saved) == nil {
		a.mu.Lock()
		now := time.Now()
		for k, v := range saved {
			if v.Expires.After(now) && v.CSRF != "" {
				a.sessions[k] = &adminSession{csrf: v.CSRF, expires: v.Expires, user: v.User}
			}
		}
		for k, s := range a.sessions {
			if !s.expires.After(now) {
				delete(a.sessions, k)
			}
		}
		a.mu.Unlock()
	}
	a.loadBans()
}

func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// save writes the sessions file (caller holds the lock). A failed write only
// costs a re-login after the next restart.
func (a *adminAuth) save() {
	if a.path == "" {
		return
	}
	out := map[string]any{}
	for k, s := range a.sessions {
		m := map[string]any{"csrf": s.csrf, "expires": s.expires}
		if s.user != "" {
			m["user"] = s.user
		}
		out[k] = m
	}
	_ = fsutil.WriteJSONCompactAtomic(a.path, out)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func isTrustedProxy(r *http.Request) bool {
	p := net.ParseIP(clientIP(r))
	return p != nil && (p.IsLoopback() || p.IsPrivate())
}

// requestIP is the caller's address for the records. Behind cloudflared or a
// proxy on this host or the docker network the TCP peer is the proxy, so for
// a loopback or private peer CF-Connecting-IP, X-Real-IP or the last
// X-Forwarded-For hop wins; a public peer's headers are ignored. peer is
// the TCP peer when it differs from ip.
func requestIP(r *http.Request) (ip, peer string) {
	peer = clientIP(r)
	if !isTrustedProxy(r) {
		return peer, ""
	}
	cands := []string{r.Header.Get("CF-Connecting-IP"), r.Header.Get("X-Real-IP")}
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		hops := strings.Split(xff[len(xff)-1], ",")
		cands = append(cands, hops[len(hops)-1])
	}
	for _, c := range cands {
		if c = strings.TrimSpace(c); net.ParseIP(c) != nil && c != peer {
			return c, peer
		}
	}
	return peer, ""
}

func pruneTimes(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	kept := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	return kept
}

func pruneFailMap(m map[string][]time.Time, now time.Time, window time.Duration) {
	for k, ts := range m {
		kept := pruneTimes(ts, now, window)
		if len(kept) == 0 {
			delete(m, k)
		} else {
			m[k] = kept
		}
	}
	if len(m) >= maxFailBuckets {
		for k := range m {
			delete(m, k)
			if len(m) < maxFailBuckets/2 {
				break
			}
		}
	}
}

// recentFails drops failures older than loginBanWindow (caller holds the lock).
func (a *adminAuth) recentFails(ip string, now time.Time) []time.Time {
	kept := pruneTimes(a.fails[ip], now, loginBanWindow)
	if len(kept) == 0 {
		delete(a.fails, ip)
		return nil
	}
	a.fails[ip] = kept
	return kept
}

// limited: 5 failed logins per IP per 60 s.
func (a *adminAuth) limited(ip string) bool {
	blocked, _ := a.limitedLogin(ip, "")
	return blocked
}

func (a *adminAuth) limitedLogin(ip, user string) (bool, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	n := 0
	for _, t := range a.recentFails(ip, now) {
		if now.Sub(t) < failWindowShort {
			n++
		}
	}
	if n >= failLimitShort {
		return true, int(failWindowShort.Seconds())
	}
	if u := strings.ToLower(strings.TrimSpace(user)); u != "" {
		if ts := a.userFails[u]; len(ts) > 0 {
			kept := pruneTimes(ts, now, failWindowUser)
			if len(kept) == 0 {
				delete(a.userFails, u)
			} else {
				a.userFails[u] = kept
				if len(kept) >= failLimitUser {
					return true, int(failWindowUser.Seconds())
				}
			}
		}
	}
	return false, 0
}

// fail records a failed login and reports whether it got the address banned.
func (a *adminAuth) fail(ip string) bool {
	return a.failLogin(ip, "")
}

func (a *adminAuth) failLogin(ip, user string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.fails) >= maxFailBuckets {
		pruneFailMap(a.fails, now, loginBanWindow)
	}
	fails := append(a.recentFails(ip, now), now)
	a.fails[ip] = fails
	if u := strings.ToLower(strings.TrimSpace(user)); u != "" {
		if len(a.userFails) >= maxFailBuckets {
			pruneFailMap(a.userFails, now, failWindowUser)
		}
		a.userFails[u] = append(pruneTimes(a.userFails[u], now, failWindowUser), now)
	}
	if len(fails) < loginBanFailures || !bannableIP(ip) {
		return false
	}
	a.bans[ip] = loginBan{IP: ip, BannedAt: now.UTC(), Failures: len(fails)}
	delete(a.fails, ip)
	a.saveBans()
	return true
}

func (a *adminAuth) clearLoginFails(ip, user string) {
	a.mu.Lock()
	delete(a.fails, ip)
	if u := strings.ToLower(strings.TrimSpace(user)); u != "" {
		delete(a.userFails, u)
	}
	a.mu.Unlock()
}

func (a *adminAuth) acquireKDF(ctx context.Context) (func(), bool) {
	select {
	case a.kdfSem <- struct{}{}:
		return func() { <-a.kdfSem }, true
	default:
	}
	t := time.NewTimer(kdfWaitTimeout)
	defer t.Stop()
	select {
	case a.kdfSem <- struct{}{}:
		return func() { <-a.kdfSem }, true
	case <-t.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

func (a *adminAuth) create(w http.ResponseWriter, r *http.Request) *adminSession {
	return a.createFor(w, r, "")
}

// createFor starts a session for a sub-account (user = viewer ID) or, with
// user "", for the admin.
func (a *adminAuth) createFor(w http.ResponseWriter, r *http.Request, user string) *adminSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for k, s := range a.sessions {
		if now.After(s.expires) {
			delete(a.sessions, k)
		}
	}
	token := randHex(32)
	s := &adminSession{csrf: randHex(16), expires: now.Add(sessionTTL), user: user}
	a.sessions[tokenKey(token)] = s
	a.save()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r), MaxAge: int(sessionTTL.Seconds())})
	return s
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || (isTrustedProxy(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
}

func (a *adminAuth) get(r *http.Request) (string, *adminSession) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[tokenKey(c.Value)]
	if s == nil || time.Now().After(s.expires) {
		return "", nil
	}
	return c.Value, s
}

func (a *adminAuth) destroy(token string) {
	a.mu.Lock()
	delete(a.sessions, tokenKey(token))
	a.save()
	a.mu.Unlock()
}

// destroyUser logs out every session of one sub-account.
func (a *adminAuth) destroyUser(user string) {
	if user == "" {
		return
	}
	a.mu.Lock()
	for k, s := range a.sessions {
		if s.user == user {
			delete(a.sessions, k)
		}
	}
	a.save()
	a.mu.Unlock()
}

// destroyAll logs everyone out (password change).
func (a *adminAuth) destroyAll() {
	a.mu.Lock()
	a.sessions = map[string]*adminSession{}
	a.save()
	a.mu.Unlock()
}

// sameOrigin: a present Origin header must name r.Host directly (never trust
// client-controllable X-Forwarded-Host), and cross-site Fetch Metadata is refused.
func sameOrigin(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/open/") {
			h.Set("Cache-Control", "no-store")
			h.Set("Pragma", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// adminOnly requires a session, and for writes the CSRF token and origin.
func (s *Server) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, sess := s.admin.get(r)
		if sess == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !sameOrigin(r) || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sess.csrf)) != 1 {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "CSRF check failed"})
				return
			}
		}
		if sess.user != "" {
			s.viewerGate(w, r, sess.user, h)
			return
		}
		if !s.poolAdminAllowed(w, r) {
			return
		}
		p := s.adminPool(r)
		if p != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			ctx, cancel := s.poolJobContext(r.Context(), p)
			defer cancel()
			r = r.WithContext(ctx)
		}
		h(w, r)
	}
}
