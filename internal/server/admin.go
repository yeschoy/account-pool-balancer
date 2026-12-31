package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/egressid"
	"account-pool-balancer/internal/logstore"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/perchstore"
	"account-pool-balancer/internal/pool"
	"account-pool-balancer/internal/pricing"
	"account-pool-balancer/internal/quota"
	"account-pool-balancer/internal/rules"
	"account-pool-balancer/internal/stats"
	"account-pool-balancer/internal/thsignupstore"
)

//go:embed web
var webFS embed.FS

const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// assetRefs 按出现顺序返回 index.html 引用的静态资源文件名（不含 /assets/ 前缀）。
// 支持 .js 与 .css，去重。
func assetRefs(index []byte) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range regexp.MustCompile(`/assets/([A-Za-z0-9_.-]+\.(?:js|css))"`).FindAllSubmatch(index, -1) {
		name := string(m[1])
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func (s *Server) registerAdmin(mux *http.ServeMux) {
	sub, _ := fs.Sub(webFS, "web")
	static := http.FileServer(http.FS(sub))
	// The assets carry a content hash in their URL so a proxy or browser that
	// cached an older app.js/app.css (the page is served behind a CDN) can't
	// pair it with a newer index.html.
	index, _ := fs.ReadFile(sub, "index.html")
	// 从 index.html 里发现所有 /assets/x.{js,css}，逐个补内容哈希版本号。
	// 早先用的是写死的四个文件清单，deploy.js 加进来后没同步，
	// 于是它永远不带 ?v=，浏览器/CDN 可能一直用旧版（表现为"部署了新版本但页面没变"）。
	sum := sha256.New()
	assets := assetRefs(index)
	for _, f := range assets {
		if b, err := fs.ReadFile(sub, f); err == nil {
			sum.Write(b)
		}
	}
	ver := "?v=" + hex.EncodeToString(sum.Sum(nil))[:10]
	for _, f := range assets {
		plain := []byte(`/assets/` + f + `"`)
		index = bytes.ReplaceAll(index, plain, []byte(`/assets/`+f+ver+`"`))
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	})
	mux.HandleFunc("GET /assets/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		http.StripPrefix("/assets", static).ServeHTTP(w, r)
	})

	mux.HandleFunc("GET /api/session", s.apiSession)
	mux.HandleFunc("POST /api/setup", s.apiSetup)
	mux.HandleFunc("POST /api/login", s.apiLogin)
	mux.HandleFunc("POST /api/logout", s.apiLogout)
	a := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, s.adminOnly(h)) }
	a("POST /api/password", s.apiPassword)
	a("GET /api/viewers", s.apiViewers)
	a("POST /api/viewers", s.apiCreateViewer)
	a("PUT /api/viewers/{id}", s.apiUpdateViewer)
	a("DELETE /api/viewers/{id}", s.apiDeleteViewer)
	a("GET /api/login-bans", s.apiLoginBans)
	a("DELETE /api/login-bans/{ip}", s.apiUnbanLogin)
	a("GET /api/viewer/accounts", s.apiViewerAccounts)
	a("GET /api/pools", s.apiPools)
	a("PUT /api/pools/{provider}", s.apiSetPool)
	a("GET /api/overview", s.apiOverview)
	a("GET /api/factory/usage", s.apiFactoryUsage)
	a("POST /api/stats/reset-cache-rate", s.apiResetCacheRate)
	a("GET /api/accounts", s.apiAccounts)
	a("POST /api/accounts", s.apiCreateAccount)
	a("POST /api/accounts/import", s.apiImportAccounts)
	a("PUT /api/accounts/{id}", s.apiUpdateAccount)
	a("DELETE /api/accounts/{id}", s.apiDeleteAccount)
	a("POST /api/accounts/{id}/recover", s.apiAccountAction)
	a("POST /api/accounts/{id}/reset-health", s.apiAccountAction)
	a("POST /api/accounts/{id}/refresh-quota", s.apiAccountAction)
	a("POST /api/accounts/{id}/test", s.apiTestAccount)
	a("POST /api/accounts/{id}/test-proxy", s.apiOpenCodeProxyTest)
	a("GET /api/accounts/{id}/keys", s.apiAccountKeys)
	a("POST /api/device-auth", s.apiDeviceStart)
	a("GET /api/device-auth/{flow}", s.apiDevicePoll)
	a("DELETE /api/device-auth/{flow}", s.apiDeviceCancel)
	a("POST /api/factory/login", s.apiFactoryLoginStart)
	a("POST /api/factory/assign-egress", s.apiFactoryAssignEgress)
	a("GET /api/factory/login/{flow}", s.apiFactoryLoginPoll)
	a("DELETE /api/factory/login/{flow}", s.apiFactoryLoginCancel)
	a("GET /api/client-keys", s.apiClientKeys)
	a("POST /api/client-keys", s.apiCreateClientKey)
	a("PUT /api/client-keys/{id}", s.apiUpdateClientKey)
	a("DELETE /api/client-keys/{id}", s.apiDeleteClientKey)
	a("GET /api/import-keys", s.apiImportKeys)
	a("POST /api/import-keys", s.apiCreateImportKey)
	a("PUT /api/import-keys/{id}", s.apiUpdateImportKey)
	a("DELETE /api/import-keys/{id}", s.apiDeleteImportKey)
	a("GET /api/staging", s.apiStaging)
	a("POST /api/staging/{id}/apply", s.apiStagingApply)
	a("DELETE /api/staging/{id}", s.apiStagingDiscard)
	a("GET /api/import-log", s.apiImportLog)
	a("GET /api/settings", s.apiSettings)
	a("PUT /api/settings", s.apiSaveSettings)
	a("GET /api/logs/{kind}", s.apiLogs)
	a("DELETE /api/logs/{kind}", s.apiClearLogs)
	a("DELETE /api/logs/{kind}/log/{id}", s.apiDeleteLog)
	a("POST /api/workflow/preview", s.apiPreview)
	a("POST /api/workflow/reset-counts", s.apiResetCounts)
	a("POST /api/config/reload", s.apiReload)
	s.registerPerch(mux, a)
	s.registerTokenHarbor(mux, a)
	s.registerMistral(mux, a)
	s.registerDeploy(mux, a)
	s.registerALTAPI(mux, a)
	s.registerX50(mux, a)
	s.registerTelnyx(mux, a)
	s.registerLiner(mux, a)
}

func readBody(r *http.Request, v any) error {
	return readBodyLimit(r, v, 4<<20)
}

func readBodyLimit(r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func apiError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// mistralEgressLabel names the route a quota read used without echoing the
// proxy credential, which lives in the URL's userinfo.
func mistralEgressLabel(proxyURL string) string {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return "直连"
	}
	if u, err := url.Parse(proxyURL); err == nil && u.Host != "" {
		return "经代理 " + u.Host
	}
	return "经代理"
}

func (s *Server) configError(w http.ResponseWriter, err error) {
	if errors.Is(err, config.ErrConflict) {
		apiError(w, http.StatusConflict, errors.New("配置已被其他人修改，请刷新后重试"))
		return
	}
	apiError(w, http.StatusBadRequest, err)
}

// ---- session ----

func (s *Server) apiSession(w http.ResponseWriter, r *http.Request) {
	_, sess := s.admin.get(r)
	cfg := s.cfg.Get()
	out := map[string]any{"initialized": cfg.Admin.PasswordHash != "", "authenticated": sess != nil}
	if sess != nil {
		out["csrf"] = sess.csrf
		out["role"] = "admin"
		out["username"] = cfg.Admin.EffectiveUsername()
		if sess.user != "" {
			v, ok := cfg.ViewerByID(sess.user)
			if !ok || !v.Enabled {
				out["authenticated"] = false
				delete(out, "csrf")
				delete(out, "role")
				delete(out, "username")
			} else {
				out["role"], out["username"], out["pools"], out["pages"] = "viewer", v.Username, v.Pools, v.Pages
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiSetup(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		apiError(w, http.StatusForbidden, errors.New("origin mismatch"))
		return
	}
	ip, _ := requestIP(r)
	if s.admin.banned(ip) {
		apiError(w, http.StatusForbidden, errLoginBanned)
		return
	}
	if limited, retryAfter := s.admin.limitedLogin(ip, ""); limited {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		apiError(w, http.StatusTooManyRequests, fmt.Errorf("请求过于频繁，请 %d 秒后再试", retryAfter))
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readBodyLimit(r, &in, 4<<10); err != nil {
		if s.admin.fail(ip) {
			log.Printf("setup: banned %s after %d failed attempts within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		apiError(w, http.StatusBadRequest, err)
		return
	}
	username := strings.TrimSpace(in.Username)
	if username == "" {
		if s.admin.fail(ip) {
			log.Printf("setup: banned %s after %d failed attempts within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		apiError(w, http.StatusBadRequest, errors.New("请输入用户名"))
		return
	}
	if !viewerNameRe.MatchString(username) {
		if s.admin.fail(ip) {
			log.Printf("setup: banned %s after %d failed attempts within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		apiError(w, http.StatusBadRequest, errors.New("用户名需为 2–64 位字母、数字或 _ . @ -"))
		return
	}
	if len(in.Password) < 8 || len(in.Password) > maxPasswordBytes {
		if s.admin.fail(ip) {
			log.Printf("setup: banned %s after %d failed attempts within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		apiError(w, http.StatusBadRequest, errors.New("密码长度需为 8–256 字节"))
		return
	}
	releaseKDF, acquired := s.admin.acquireKDF(r.Context())
	if !acquired {
		w.Header().Set("Retry-After", "5")
		apiError(w, http.StatusTooManyRequests, errors.New("认证服务繁忙，请稍后再试"))
		return
	}
	defer releaseKDF()
	hash, err := hashPassword(in.Password)
	if err != nil {
		s.admin.fail(ip)
		apiError(w, http.StatusBadRequest, err)
		return
	}
	_, err = s.cfg.Update(-1, func(c *config.Config) error {
		if c.Admin.PasswordHash != "" {
			return errors.New("already initialized")
		}
		c.Admin.Username = username
		c.Admin.PasswordHash = hash
		return nil
	})
	if err != nil {
		if s.admin.fail(ip) {
			log.Printf("setup: banned %s after %d failed attempts within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		apiError(w, http.StatusConflict, err)
		return
	}
	s.admin.clearLoginFails(ip, username)
	sess := s.admin.create(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"csrf": sess.csrf})
}

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	// Behind cloudflared the TCP peer is the proxy; limits and bans must use
	// the real client or one bad actor would lock everyone out.
	ip, _ := requestIP(r)
	if !sameOrigin(r) {
		apiError(w, http.StatusForbidden, errors.New("origin mismatch"))
		return
	}
	if s.admin.banned(ip) {
		apiError(w, http.StatusForbidden, errLoginBanned)
		return
	}
	if limited, retryAfter := s.admin.limitedLogin(ip, ""); limited {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		apiError(w, http.StatusTooManyRequests, fmt.Errorf("登录失败次数过多，请 %d 秒后再试", retryAfter))
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readBodyLimit(r, &in, 4<<10); err != nil {
		if s.admin.fail(ip) {
			log.Printf("login: banned %s after %d failed logins within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		apiError(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(in.Username)
	if limited, retryAfter := s.admin.limitedLogin(ip, name); limited {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		apiError(w, http.StatusTooManyRequests, fmt.Errorf("登录失败次数过多，请 %d 秒后再试", retryAfter))
		return
	}
	if name == "" || len(in.Password) < 8 || len(in.Password) > maxPasswordBytes {
		if s.admin.failLogin(ip, name) {
			log.Printf("login: banned %s after %d failed logins within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		log.Printf("auth: failed login from %s for user %q", ip, name)
		apiError(w, http.StatusUnauthorized, errors.New("用户名或密码错误"))
		return
	}
	releaseKDF, acquired := s.admin.acquireKDF(r.Context())
	if !acquired {
		w.Header().Set("Retry-After", "5")
		apiError(w, http.StatusTooManyRequests, errors.New("认证服务繁忙，请稍后再试"))
		return
	}
	defer releaseKDF()
	cfg := s.cfg.Get()
	adminUser := cfg.Admin.EffectiveUsername()
	hash, user := "", ""
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(name)), []byte(strings.ToLower(adminUser))) == 1 {
		hash = cfg.Admin.PasswordHash
	} else if v, ok := cfg.ViewerByName(name); ok && v.Enabled {
		hash, user = v.PasswordHash, v.ID
	}
	ok := false
	if hash != "" {
		ok = checkPassword(hash, in.Password)
	} else {
		_ = checkPassword(dummyPasswordHash(), in.Password)
	}
	if !ok {
		if s.admin.failLogin(ip, name) {
			log.Printf("login: banned %s after %d failed logins within %s", ip, loginBanFailures, loginBanWindow)
			apiError(w, http.StatusForbidden, errLoginBanned)
			return
		}
		log.Printf("auth: failed login from %s for user %q", ip, name)
		apiError(w, http.StatusUnauthorized, errors.New("用户名或密码错误"))
		return
	}
	s.admin.clearLoginFails(ip, name)
	sess := s.admin.createFor(w, r, user)
	writeJSON(w, http.StatusOK, map[string]any{"csrf": sess.csrf})
}

func (s *Server) apiLogout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		apiError(w, http.StatusForbidden, errors.New("origin mismatch"))
		return
	}
	if tok, _ := s.admin.get(r); tok != "" {
		s.admin.destroy(tok)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r)})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiPassword(w http.ResponseWriter, r *http.Request) {
	ip, _ := requestIP(r)
	if s.admin.limited(ip) {
		w.Header().Set("Retry-After", "60")
		apiError(w, http.StatusTooManyRequests, errors.New("密码验证失败次数过多，请 60 秒后再试"))
		return
	}
	var in struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := readBodyLimit(r, &in, 4<<10); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	releaseKDF, acquired := s.admin.acquireKDF(r.Context())
	if !acquired {
		w.Header().Set("Retry-After", "5")
		apiError(w, http.StatusTooManyRequests, errors.New("认证服务繁忙，请稍后再试"))
		return
	}
	defer releaseKDF()
	if v, ok := s.sessionViewer(r); ok {
		s.viewerPassword(w, r, v, in.Old, in.New)
		return
	}
	if !checkPassword(s.cfg.Get().Admin.PasswordHash, in.Old) {
		s.admin.fail(ip)
		apiError(w, http.StatusUnauthorized, errors.New("原密码错误"))
		return
	}
	hash, err := hashPassword(in.New)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := s.cfg.Update(-1, func(c *config.Config) error { c.Admin.PasswordHash = hash; return nil }); err != nil {
		s.configError(w, err)
		return
	}
	s.admin.destroyAll()
	sess := s.admin.create(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"csrf": sess.csrf})
}

// ---- accounts ----

type accountView struct {
	ID            string           `json:"id"`
	Provider      string           `json:"provider"`
	Name          string           `json:"name"`
	Email         string           `json:"email"`
	UserID        string           `json:"userId"`
	Note          string           `json:"note"`
	Group         string           `json:"group"`
	Enabled       bool             `json:"enabled"`
	RuntimeKey    string           `json:"runtimeKey"`
	ControlKey    string           `json:"controlKey"`
	HasControlKey bool             `json:"hasControlKey"`
	MaxConcurrent int              `json:"maxConcurrent"`
	MaxRPM        int              `json:"maxRpm"`
	Weight        int              `json:"weight"`
	Priority      int              `json:"priority"`
	HasProxy      bool             `json:"hasProxy"`
	ProxyURL      string           `json:"proxyUrl"`
	UserAgent     string           `json:"userAgent,omitempty"`
	ProxyHealth   *proxyHealthView `json:"proxyHealth,omitempty"`
	EgressIP      string           `json:"egressIp,omitempty"`
	Egress        *goEgressView    `json:"egress,omitempty"`
	CreatedAt     time.Time        `json:"createdAt"`
	Runtime       pool.View        `json:"runtime"`
	Quota         *quota.Snapshot  `json:"quota"`
	QuotaFresh    bool             `json:"quotaFresh"`
	// MistralBudgetWindow names the window quota.mistral.budget figures should
	// be read as: "api" normally, "vibe" for a Vibe key the pool sends the Vibe
	// client marker for, "" when neither is usable. The console must not decide
	// this itself, or the account row and the pool view drift apart.
	MistralBudgetWindow string                     `json:"mistralBudgetWindow,omitempty"`
	Diagnosis           *quota.OpenDesignDiagnosis `json:"diagnosis,omitempty"`
	RoutableModels      *int                       `json:"routableModels,omitempty"`
	SharedWith          []string                   `json:"sharedWorkspaceWith,omitempty"`
	// TokenIncomplete flags a Modal proxy token that is only its Token ID:
	// nothing reads with it, and every host says so with the same 401.
	TokenIncomplete bool `json:"tokenIncomplete,omitempty"`
	// Usage24h is what this pool sent the account in the last 24h — the only
	// usage view of an account without a control key.
	Usage24h stats.Bucket `json:"usage24h"`
	// CacheLifetime is the account's never-expiring cache tally.
	CacheLifetime stats.CacheTally `json:"cacheLifetime"`
	// Perch accounts have no API key: these carry their session state and
	// the link to the Perch console page (never a token).
	PerchUserID        string    `json:"perchUserId,omitempty"`
	PerchRefreshFailed bool      `json:"perchRefreshFailed,omitempty"`
	PerchLastError     string    `json:"perchLastError,omitempty"`
	PerchLastErrorAt   time.Time `json:"perchLastErrorAt,omitzero"`
	// ModelStudio accounts report their plan and an explicit Credits state:
	// the upstream has no balance API for an inference key, so the console
	// must show "unknown / not connected" rather than a fabricated number.
	ModelStudioPlan       string                 `json:"modelStudioPlan,omitempty"`
	ModelStudioQuotaState string                 `json:"modelStudioQuotaState,omitempty"`
	ModelStudioQuotaNote  string                 `json:"modelStudioQuotaNote,omitempty"`
	Factory               *quota.FactoryState    `json:"factory,omitempty"`
	FactoryUsage          *factoryUsageAccount   `json:"factoryUsage,omitempty"`
	Deploy                *quota.DeployDiagnosis           `json:"deploy,omitempty"`
	TencentCloudMaaS      *quota.TencentCloudMaaSDiagnosis `json:"tencentCloudMaaS,omitempty"`
	// FactoryOAuth marks an account created by the WorkOS device login. Its
	// access token is not shown through the generic key copy.
	FactoryOAuth         bool      `json:"factoryOAuth,omitempty"`
	FactoryAccessExpires time.Time `json:"factoryAccessExpiresAt,omitzero"`
	FactoryOrgID         string    `json:"factoryOrgId,omitempty"`
}

var proxyAuthRe = regexp.MustCompile(`//[^/@]*@`)

func maskProxy(u string) string { return proxyAuthRe.ReplaceAllString(u, "//***@") }

func (s *Server) accountViews(cfg *config.Config) []accountView {
	views := s.pool.Views(cfg)
	snaps := s.quota.All()
	usage := s.stats.Summary().Accounts
	lifetime := s.stats.LifetimeFor("").Accounts
	now := time.Now()
	for _, a := range cfg.Accounts {
		if config.NativeGateway(a.Provider) && snaps[a.ID] != nil && snaps[a.ID].CatalogSource != quota.ResponseBindingSource(cfg, a) {
			delete(snaps, a.ID)
		}
		if q := snaps[a.ID]; a.Provider == config.ProviderOpenDesign && q != nil && q.OpenDesign != nil && q.OpenDesign.Source != quota.OpenDesignSource(cfg, a) {
			delete(snaps, a.ID)
		}
	}
	byWS := map[string][]string{}
	hasFactory := false
	for _, a := range cfg.Accounts {
		if q := snaps[a.ID]; q != nil && q.WorkspaceID != "" {
			byWS[q.WorkspaceID] = append(byWS[q.WorkspaceID], a.ID)
		}
		if a.Provider == config.ProviderFactory {
			hasFactory = true
		}
	}
	var factoryUsageByAcct map[string]factoryUsageAccount
	if hasFactory {
		fu := s.factoryUsage(cfg)
		factoryUsageByAcct = make(map[string]factoryUsageAccount, len(fu.Accounts))
		for _, a := range fu.Accounts {
			factoryUsageByAcct[a.AccountID] = a
		}
	}
	out := make([]accountView, 0, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		v := accountView{ID: a.ID, Provider: a.Provider, Name: a.Name, Email: a.Email, UserID: a.UserID, Note: a.Note, Group: a.Group, Enabled: a.Enabled,
			RuntimeKey: a.RuntimeKey, ControlKey: a.ControlKey, HasControlKey: a.ControlKey != "",
			MaxConcurrent: a.MaxConc, MaxRPM: a.MaxRPM, Weight: a.Weight, Priority: a.Priority,
			HasProxy: a.ProxyURL != "", ProxyURL: a.ProxyURL, UserAgent: a.UserAgent, CreatedAt: a.CreatedAt, Runtime: views[a.ID], Usage24h: usage[a.ID], CacheLifetime: lifetime[a.ID],
			TokenIncomplete: a.Provider == config.ProviderModal && config.ModalTokenIncomplete(a.RuntimeKey)}
		if a.Provider == config.ProviderOpenDesign {
			v.Diagnosis = snaps[a.ID].OpenDesignDiagnosis(now, time.Duration(cfg.Quota.StaleSec)*time.Second)
			v.Diagnosis.AutoRefresh = cfg.Quota.Enabled
		}
		if config.IsMistralFamily(a.Provider) {
			if q := snaps[a.ID]; q != nil && q.Mistral != nil {
				v.MistralBudgetWindow = q.Mistral.UsableBudgetKind(cfg.MistralFor(a.Provider).PlanKeyForVibe())
			}
		}
		if config.IsOpenCode(a.Provider) {
			ph := s.openCodeProxyView(a.ProxyURL)
			v.ProxyHealth = &ph
		}
		if a.Provider == config.ProviderOpenCodeGo {
			eg := s.goEgressView(cfg, a)
			v.EgressIP, v.Egress = a.EgressIP, &eg
		}
		if a.Provider == config.ProviderFactory {
			v.Factory = snaps[a.ID].FactoryView()
			if fu, ok := factoryUsageByAcct[a.ID]; ok {
				cp := fu
				v.FactoryUsage = &cp
			}
			if a.FactoryRefreshToken != "" {
				v.FactoryOAuth, v.FactoryAccessExpires, v.FactoryOrgID = true, a.FactoryAccessExpires, a.FactoryOrgID
				v.RuntimeKey, v.ControlKey, v.HasControlKey = "", "", false
			}
		}
		if a.Provider == config.ProviderDeploy {
			v.Deploy = snaps[a.ID].DeployDiagnosis(now, time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec)*time.Second)
		}
		if a.Provider == config.ProviderTencentCloudMaaS {
			v.TencentCloudMaaS = snaps[a.ID].TencentCloudMaaSDiagnosis(now, time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec)*time.Second)
		}
		if a.Provider == config.ProviderModelStudio {
			v.ModelStudioPlan = cfg.ModelStudioPlan(a)
			// Credits are unknowable from an inference key (see
			// quota.ModelStudioQuotaReason). Say so instead of showing 0.
			v.ModelStudioQuotaState = quota.ModelStudioQuotaNotConnected
			v.ModelStudioQuotaNote = quota.ModelStudioQuotaReason
		}
		if a.Provider == config.ProviderPerch {
			v.PerchUserID, v.PerchRefreshFailed = a.PerchUserID, a.PerchRefreshFailed
			v.PerchLastError, v.PerchLastErrorAt = a.PerchLastError, a.PerchLastErrorAt
			// the session lives in perch-secrets.json, not in config.json
			v.RuntimeKey, v.ControlKey, v.HasControlKey = "", "", false
			if s.perch != nil {
				if sec, ok := s.perch.keeper.Get(a.ID); ok {
					sm := perchstore.Summarize(sec)
					if sm.ExpiresAt.After(time.Now()) {
						v.Runtime.Status = "ok"
					} else if v.Runtime.Status == "no-key" {
						v.Runtime.Status = "session-expired"
					}
				} else if v.Runtime.Status == "" || v.Runtime.Status == "no-key" {
					v.Runtime.Status = "no-session"
				}
			}
		}
		if q := snaps[a.ID]; q != nil && (q.WorkspaceID != "" || !q.PlanAt.IsZero() || q.LastError != "" || !q.CatalogAt.IsZero() || q.OpenCode != nil || q.Ollama != nil || q.Mistral != nil || q.Factory != nil || q.X50 != nil || q.ALTAPI != nil) {
			v.Quota = q
			switch a.Provider {
			case config.ProviderOpenDesign:
				v.QuotaFresh = v.Diagnosis.PlanFresh
			case config.ProviderOpenCodeZen, config.ProviderOpenCodeGo:
				v.QuotaFresh = q.OpenCode.Fresh(now, time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec)*time.Second)
				if q.OpenCode != nil && q.OpenCode.Source == quota.OpenCodeSource(cfg, a) && !q.CatalogAt.IsZero() && now.Sub(q.CatalogAt) < 24*time.Hour {
					count := 0
					for id, en := range q.Catalog {
						if en && openCodeNativeProtocol(cfg, a, q, id, now) != "" {
							count++
						}
					}
					v.RoutableModels = &count
				}
			case config.ProviderOllama:
				v.QuotaFresh = q.FreshOllama(now, time.Duration(cfg.Quota.StaleSec)*time.Second)
			case config.ProviderTokenHarbor:
				v.QuotaFresh = q.TokenHarbor.PlanFresh(now)
			case config.ProviderMistral, config.ProviderMistralVIP:
				if q.Mistral != nil && q.Mistral.Source != quota.ResponseBindingSource(cfg, a) {
					q.Mistral = nil
				}
				if q.Mistral != nil {
					// A Mistral budget belongs to a workspace, so every key
					// that saw one workspace shares it. The pool accounts
					// identity through SharedWith instead of silently adding.
					q.WorkspaceID = q.Mistral.Org
				}
				v.QuotaFresh = q.FreshMistral(now, time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec)*time.Second)
			case config.ProviderALTAPI:
				v.QuotaFresh = q.FreshALTAPIBalance(cfg, a, now)
			case config.ProviderX50:
				v.QuotaFresh = q.FreshX50(now, time.Duration(cfg.X50.EffectiveQuota().StaleSec)*time.Second)
			case config.ProviderFactory:
				v.QuotaFresh = q.Factory.Fresh(now, time.Duration(cfg.Factory.EffectiveQuota().StaleSec)*time.Second)
			case config.ProviderDeploy:
				v.QuotaFresh = false // A fresh catalog is not a measured balance.
			case config.ProviderModelStudio:
				// only the catalogue is read; Credits stay unknown
				v.QuotaFresh = q.FreshCatalog(now, time.Duration(cfg.ForProvider(a.Provider).Quota.StaleSec)*time.Second)
			case config.ProviderTencentCloudMaaS:
				// Catalogue & auth are verified via /v1/models; balance stays explicitly unknown.
				v.QuotaFresh = false
			case config.ProviderModal:
				// no quota endpoint: the Endpoint catalogue is all that is read
				v.QuotaFresh = q.FreshCatalog(now, time.Duration(cfg.Quota.StaleSec)*time.Second)
			default:
				v.QuotaFresh = q.Fresh(now, time.Duration(cfg.Quota.StaleSec)*time.Second)
			}
			if a.Provider == config.ProviderOpenCodeGo && a.EgressIP != "" && v.Egress != nil && v.Egress.Status != "verified" {
				v.QuotaFresh = false
			}
			for _, other := range byWS[q.WorkspaceID] {
				if other != a.ID {
					v.SharedWith = append(v.SharedWith, other)
				}
			}
		}
		out = append(out, v)
	}
	return out
}

// providerParam is the ?provider= pool filter ("" means no filter).
func providerParam(r *http.Request) string {
	if p := r.URL.Query().Get("provider"); config.KnownProvider(p) {
		return p
	}
	return ""
}

func (s *Server) apiAccounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg := s.cfg.Get()
	views := s.accountViews(cfg)
	if p := providerParam(r); p != "" {
		kept := views[:0]
		for _, v := range views {
			if providerOf(v.Provider) == p {
				kept = append(kept, v)
			}
		}
		views = kept
	}
	if _, viewer := s.sessionViewer(r); viewer {
		out := []accountView{}
		if providerParam(r) != "" {
			for _, v := range views {
				out = append(out, viewerAccount(v))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision, "accounts": views})
}

type accountInput struct {
	ExpectedRevision *int64  `json:"expectedRevision"`
	Provider         *string `json:"provider"`
	Name             *string `json:"name"`
	Email            *string `json:"email"`
	// UserID is the provider-side account id. For altapi it is not cosmetic:
	// /api/user/self requires New-Api-User to equal it, so without it the
	// balance read is impossible.
	UserID          *string `json:"userId"`
	Note            *string `json:"note"`
	Group           *string `json:"group"`
	Enabled         *bool   `json:"enabled"`
	RuntimeKey      *string `json:"runtimeKey"`
	ControlKey      *string `json:"controlKey"`
	ClearControlKey bool    `json:"clearControlKey"`
	MaxConcurrent   *int    `json:"maxConcurrent"`
	MaxRPM          *int    `json:"maxRpm"`
	Weight          *int    `json:"weight"`
	Priority        *int    `json:"priority"`
	ProxyURL        *string `json:"proxyUrl"`
	UserAgent       *string `json:"userAgent"`
	ClearUserAgent  bool    `json:"clearUserAgent"`
	EgressIP        *string `json:"egressIp"`
	ClearProxy      bool    `json:"clearProxy"`
}

// apply sets the given fields; an empty key or proxy keeps the stored one.
func (in accountInput) apply(a *config.Account) {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	set(&a.Name, in.Name)
	set(&a.Email, in.Email)
	set(&a.UserID, in.UserID)
	set(&a.Note, in.Note)
	set(&a.Group, in.Group)
	set(&a.EgressIP, in.EgressIP)
	set(&a.UserAgent, in.UserAgent)
	if in.ClearUserAgent {
		a.UserAgent = ""
	}
	if in.Provider != nil && config.KnownProvider(strings.TrimSpace(*in.Provider)) {
		a.Provider = strings.TrimSpace(*in.Provider)
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	if in.RuntimeKey != nil && strings.TrimSpace(*in.RuntimeKey) != "" {
		a.RuntimeKey = strings.TrimSpace(*in.RuntimeKey)
	}
	if in.ControlKey != nil && strings.TrimSpace(*in.ControlKey) != "" {
		a.ControlKey = strings.TrimSpace(*in.ControlKey)
	}
	if in.ClearControlKey {
		a.ControlKey = ""
	}
	if in.ProxyURL != nil && strings.TrimSpace(*in.ProxyURL) != "" {
		a.ProxyURL = strings.TrimSpace(*in.ProxyURL)
	}
	if in.ClearProxy {
		a.ProxyURL = ""
	}
	for _, f := range []struct {
		dst *int
		v   *int
	}{{&a.MaxConc, in.MaxConcurrent}, {&a.MaxRPM, in.MaxRPM}, {&a.Weight, in.Weight}, {&a.Priority, in.Priority}} {
		if f.v != nil {
			*f.dst = *f.v
		}
	}
}

func rev(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func (s *Server) apiCreateAccount(w http.ResponseWriter, r *http.Request) {
	var in accountInput
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	if in.RuntimeKey == nil || strings.TrimSpace(*in.RuntimeKey) == "" {
		apiError(w, http.StatusBadRequest, errors.New("runtimeKey is required"))
		return
	}
	if config.ProviderForKey(strings.TrimSpace(*in.RuntimeKey)) == config.ProviderX50 && in.Provider != nil && strings.TrimSpace(*in.Provider) != config.ProviderX50 {
		apiError(w, 400, errors.New("50X Key不能导入其他号池"))
		return
	}
	a := config.Account{ID: config.NewID("acc_"), Enabled: true}
	in.apply(&a)
	// an Ollama key has no prefix to read the provider from: take it as given
	a.Provider = config.ResolveProvider(a.Provider, a.RuntimeKey)
	// "sk-" is shared by OpenDesign and Model Studio; settle it against the
	// pool this deployment already runs before the account is created, so a
	// dashscope key never silently lands in the OpenDesign pool
	if p, ok := s.cfg.Get().ModelStudioKeyOwnership(a.Provider, a.RuntimeKey); ok {
		a.Provider = p
	}
	if a.Group == "" {
		a.Group = config.GroupForProvider(a.Provider)
	}
	cfg, err := s.cfg.Update(rev(in.ExpectedRevision), func(c *config.Config) error {
		assignFactoryEgress(c, &a)
		c.Accounts = append(c.Accounts, a)
		return nil
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision, "id": a.ID})
}

func (s *Server) apiUpdateAccount(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	var in accountInput
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	cfg, err := s.cfg.Update(rev(in.ExpectedRevision), func(c *config.Config) error {
		for i := range c.Accounts {
			if c.Accounts[i].ID == id {
				if c.Accounts[i].FactoryRefreshToken != "" && in.RuntimeKey != nil && strings.TrimSpace(*in.RuntimeKey) != "" && strings.TrimSpace(*in.RuntimeKey) != c.Accounts[i].RuntimeKey {
					return errors.New("Factory OAuth 账号请使用“重新授权”；如需改用 fk- Key，请删除后重新创建")
				}
				in.apply(&c.Accounts[i])
				if c.Accounts[i].Provider == config.ProviderTokenHarbor && in.ProxyURL != nil && !in.ClearProxy {
					return thsignupstore.ValidateProxy(strings.TrimSpace(*in.ProxyURL))
				}
				return nil
			}
		}
		return errors.New("account not found")
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision})
}

func (s *Server) apiDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg, err := s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.Accounts {
			if c.Accounts[i].ID == id {
				c.Accounts = append(c.Accounts[:i], c.Accounts[i+1:]...)
				return nil
			}
		}
		return errors.New("account not found")
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision})
}

// apiImportAccounts takes one account per line:
// runtimeKey[,controlKey[,name[,proxyUrl]]] (commas, tabs or spaces). Key
// lines are importKeys; every line also accepts an optional leading
// "provider:ollama" field, or an "oll-' prefixed key, for Ollama.
func (s *Server) apiImportAccounts(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text     string `json:"text"`
		Group    string `json:"group"`
		Provider string `json:"provider"`
	}
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	declared := strings.TrimSpace(in.Provider)
	if declared != "" && !config.KnownProvider(declared) {
		apiError(w, http.StatusBadRequest, errors.New("provider must be one of: "+strings.Join(config.Providers, ", ")))
		return
	}
	rec := importRecord{Source: "console", Group: strings.TrimSpace(in.Group)}
	var added []config.Account
	var errs []string
	for n, line := range strings.Split(in.Text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == '\t' || r == ' ' })
		a := config.Account{ID: config.NewID("acc_"), Enabled: true, Group: strings.TrimSpace(in.Group)}
		provider := declared
		lineProviderRejected := false
		for _, field := range f {
			if p, ok := strings.CutPrefix(field, "provider:"); ok && config.KnownProvider(p) {
				if config.NativeGateway(declared) && p != declared {
					lineProviderRejected = true
					continue
				}
				provider = p // this line's own pool wins over the import's
				continue
			}
			switch {
			case (provider == config.ProviderOllama || config.IsMistralFamily(provider) || config.NativeGateway(provider) || config.IsOpenCode(provider)) && a.RuntimeKey == "" && !strings.Contains(field, "://") && field != "":
				// an Ollama key has no prefix the pool can check, so the
				// first free token of such a line is the key
				a.RuntimeKey = field
			case config.ValidRuntimeKey(field) && a.RuntimeKey == "":
				a.RuntimeKey = field
			case strings.HasPrefix(field, "vela_ctrl_") && a.ControlKey == "":
				a.ControlKey = field
			case strings.Contains(field, "://"):
				a.ProxyURL = field
			case a.Name == "":
				a.Name = field
			}
		}
		if lineProviderRejected {
			errs = append(errs, "第 "+strconv.Itoa(n+1)+" 行不能从当前号池批量导入跨到其他号池")
			continue
		}
		a.Provider = config.ResolveProvider(provider, a.RuntimeKey)
		// provider:modelstudio on the line already settled it; otherwise the
		// shared "sk-" prefix is settled against the pools in use
		if p, ok := s.cfg.Get().ModelStudioKeyOwnership(a.Provider, a.RuntimeKey); ok {
			a.Provider = p
		}
		if !config.ValidRuntimeKeyFor(a.Provider, a.RuntimeKey) {
			errs = append(errs, "第 "+strconv.Itoa(n+1)+" 行缺少运行密钥（OpenCode 请明确 provider 并粘贴完整 API Key；其他池保留原有格式）")
			continue
		}
		if a.Group == "" {
			a.Group = config.GroupForProvider(a.Provider)
		}
		added = append(added, a)
	}
	// all or nothing: one bad line rejects the batch
	rec.Total, rec.Status = len(added)+len(errs), http.StatusBadRequest
	if len(errs) > 0 {
		rec.Failed, rec.Error = len(errs), clipRunes(strings.Join(errs, "；"), 300)
		s.recordImport(r, rec)
		apiError(w, http.StatusBadRequest, errors.New(strings.Join(errs, "；")))
		return
	}
	if len(added) == 0 {
		apiError(w, http.StatusBadRequest, errors.New("没有可导入的账号"))
		return
	}
	count := 0
	cfg, err := s.cfg.Update(-1, func(c *config.Config) error {
		seen := map[string]bool{}
		for _, a := range c.Accounts {
			seen[a.Provider+"\x00"+a.RuntimeKey] = true
		}
		for _, a := range added {
			key := a.Provider + "\x00" + a.RuntimeKey
			if config.WriteOnlyCredentials(a.Provider) && seen[key] {
				continue
			}
			assignFactoryEgress(c, &a)
			c.Accounts = append(c.Accounts, a)
			seen[key] = true
			count++
		}
		return nil
	})
	if err != nil {
		rec.Failed, rec.Error = len(added), err.Error()
		s.recordImport(r, rec)
		s.configError(w, err)
		return
	}
	rec.Added, rec.Unchanged, rec.Status = count, len(added)-count, http.StatusOK
	s.recordImport(r, rec)
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision, "added": count, "unchanged": len(added) - count})
}

func (s *Server) apiAccountAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := s.cfg.Get()
	a, ok := cfg.Account(id)
	if !ok {
		apiError(w, http.StatusNotFound, errors.New("account not found"))
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/recover"):
		s.pool.Recover(id)
	case strings.HasSuffix(r.URL.Path, "/reset-health"):
		s.pool.ResetHealth(id)
	case strings.HasSuffix(r.URL.Path, "/refresh-quota"):
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		started := time.Now()
		err := s.quota.RefreshNow(ctx, a)
		if a.Provider == config.ProviderX50 {
			current := s.cfg.Get()
			n, exists := current.Account(id)
			q := s.quota.Get(id)
			if !exists || quota.ResponseBindingSource(cfg, a) != quota.ResponseBindingSource(current, n) || q == nil || q.CatalogSource != quota.ResponseBindingSource(current, n) {
				apiError(w, 409, errors.New("50X来源已变化，请重新刷新"))
				return
			}
			fresh := q.FreshX50(time.Now(), time.Duration(current.X50.EffectiveQuota().StaleSec)*time.Second) && !q.X50.At.Before(started)
			message := "额度已刷新"
			if !fresh {
				message = "额度未知或刷新失败，保留历史读数"
				if err != nil {
					message = err.Error()
				}
			}
			s.metaDirty.Store(true)
			writeJSON(w, 200, map[string]any{"ok": fresh, "quotaRefreshed": fresh, "catalogRefreshed": q.CatalogError == "" && !q.CatalogAt.Before(started), "message": message})
			return
		}
		if a.Provider == config.ProviderFactory {
			current := s.cfg.Get()
			n, exists := current.Account(id)
			q := s.quota.Get(id)
			if !exists || quota.ResponseBindingSource(cfg, a) != quota.ResponseBindingSource(current, n) || q == nil || q.Factory == nil || q.Factory.CheckedAt.Before(started) {
				apiError(w, 409, errors.New("Factory来源变化或检测未完成"))
				return
			}
			s.metaDirty.Store(true)
			fresh := q.Factory.Fresh(time.Now(), time.Duration(current.Factory.EffectiveQuota().StaleSec)*time.Second) && !q.Factory.QuotaAt.Before(started)
			message := "身份已验证；额度未知：" + quota.FactoryQuotaReason
			if fresh {
				message = "Factory额度窗口已刷新（共享百分比，不按Key累加）"
			} else if q.Factory.QuotaError != "" {
				message += " " + q.Factory.QuotaError
			}
			if err != nil {
				message = err.Error()
			}
			writeJSON(w, 200, map[string]any{"ok": err == nil, "quotaRefreshed": fresh, "identityRefreshed": err == nil, "message": message, "factory": q.Factory})
			return
		}
		if a.Provider == config.ProviderTencentCloudMaaS {
			current := s.cfg.Get()
			next, exists := current.Account(id)
			q := s.quota.Get(id)
			if !exists || quota.ResponseBindingSource(cfg, a) != quota.ResponseBindingSource(current, next) || q == nil || q.CatalogSource != quota.ResponseBindingSource(current, next) {
				apiError(w, http.StatusConflict, errors.New("腾讯云 TokenHub 账号来源已变化，请重新检测"))
				return
			}
			if err != nil {
				apiError(w, http.StatusBadGateway, errors.New("腾讯云 TokenHub 目录检测失败："+err.Error()))
				return
			}
			if q.CatalogAt.Before(started) {
				apiError(w, http.StatusConflict, errors.New("本次目录检测未完成，旧目录不代表本次成功"))
				return
			}
			s.metaDirty.Store(true)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tencentCloudMaaS": q.TencentCloudMaaSDiagnosis(time.Now(), time.Duration(current.ForProvider(a.Provider).Quota.StaleSec)*time.Second)})
			return
		}
		if a.Provider == config.ProviderDeploy {
			current := s.cfg.Get()
			next, exists := current.Account(id)
			q := s.quota.Get(id)
			if !exists || quota.ResponseBindingSource(cfg, a) != quota.ResponseBindingSource(current, next) || q == nil || q.CatalogSource != quota.ResponseBindingSource(current, next) {
				apiError(w, http.StatusConflict, errors.New("Deploy 账号来源已变化，请重新检测"))
				return
			}
			if err != nil {
				apiError(w, http.StatusBadGateway, errors.New("Deploy 目录检测失败："+err.Error()))
				return
			}
			if q.CatalogAt.Before(started) {
				apiError(w, http.StatusConflict, errors.New("本次目录检测未完成，旧目录不代表本次成功"))
				return
			}
			s.metaDirty.Store(true)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quotaRefreshed": false, "catalogRefreshed": true, "message": "模型目录已刷新；余额仍未知，目录成功不证明 Key 已激活或推理授权", "diagnosis": q.DeployDiagnosis(time.Now(), time.Duration(current.ForProvider(a.Provider).Quota.StaleSec)*time.Second)})
			return
		}
		if config.IsMistralFamily(a.Provider) {
			current := s.cfg.Get()
			next, exists := current.Account(id)
			q := s.quota.Get(id)
			// A failed read and a changed key are different answers. The read
			// writes CheckedAt and Error but leaves Mistral.Source empty, so
			// folding every branch into one 409 told an operator whose egress
			// had timed out that the account had been changed underneath them.
			if !exists || quota.ResponseBindingSource(cfg, a) != quota.ResponseBindingSource(current, next) {
				apiError(w, http.StatusConflict, errors.New("账号来源已变化（运行密钥 / 代理 / BaseURL 被修改），请重新刷新"))
				return
			}
			source := quota.ResponseBindingSource(current, next)
			if q == nil || q.Mistral == nil || q.Mistral.Source != source {
				if q != nil && q.Mistral != nil && q.Mistral.Error != "" {
					// The refresh ran and reached the upstream; it just got nothing
					// back. Say which part failed instead of blaming the binding.
					status, message := http.StatusBadGateway, "额度刷新失败："+q.Mistral.Error
					if q.Mistral.Error == "Mistral 账号类型读取失败: network error" {
						message = "额度刷新失败：上游不可达（" + mistralEgressLabel(a.ProxyURL) + "）。账号 Key 未失效，请先检测出口或更换代理后重试"
						if q.CatalogError == "" {
							status = http.StatusServiceUnavailable
						}
					}
					apiError(w, status, errors.New(message))
					return
				}
				apiError(w, http.StatusConflict, errors.New("本次检测未完成，请重新刷新"))
				return
			}
			// A read answered from the shared workspace record keeps the reading
			// key's CheckedAt, which can precede this click. That is a real
			// answer, not a timeout, so judge the reuse by its own timestamp.
			fresh := q.FreshMistral(time.Now(), time.Duration(current.ForProvider(a.Provider).Quota.StaleSec)*time.Second)
			reused := q.Mistral.ReusedFromWorkspace && !q.Mistral.ReusedAt.Before(started)
			if q.Mistral.CheckedAt.Before(started) && !reused {
				apiError(w, http.StatusConflict, errors.New("本次检测未完成或等待超时，请稍后重试；旧读数不代表当前额度"))
				return
			}
			message := "套餐额度未知或过期，请查看检测结果"
			if fresh {
				message = "套餐额度已刷新"
				if q.CatalogError != "" {
					message += "；模型目录读取失败：" + q.CatalogError
				}
			} else if q.Mistral.Error != "" {
				message = q.Mistral.Error
				if q.Mistral.Error == "Mistral 账号类型读取失败: network error" {
					// The egress never reached the upstream: the Key is intact and
					// the operator's next move is the route, not the account.
					message = "额度刷新失败：上游不可达（" + mistralEgressLabel(a.ProxyURL) + "）。账号 Key 未失效，请先检测出口或更换代理后重试"
				}
			}
			s.metaDirty.Store(true)
			writeJSON(w, http.StatusOK, map[string]any{"ok": fresh, "quotaRefreshed": fresh, "message": message})
			return
		}
		if a.Provider == config.ProviderOpenDesign {
			current := s.cfg.Get()
			next, exists := current.Account(id)
			q := s.quota.Get(id)
			if !exists || quota.OpenDesignSource(cfg, a) != quota.OpenDesignSource(current, next) || q == nil || q.OpenDesign == nil || q.OpenDesign.Source != quota.OpenDesignSource(current, next) {
				apiError(w, http.StatusConflict, errors.New("账号来源已变化或检测未完成，请重新检测"))
				return
			}
			if q.OpenDesign.Catalog.CheckedAt.Before(started) || (a.ControlKey != "" && q.OpenDesign.Workspace.CheckedAt.Before(started)) {
				apiError(w, http.StatusConflict, errors.New("本次检测未完成或等待超时，请稍后重试；旧数据不代表当前额度"))
				return
			}
			d := q.OpenDesignDiagnosis(time.Now(), time.Duration(current.Quota.StaleSec)*time.Second)
			d.AutoRefresh = current.Quota.Enabled
			message := d.Label
			if d.Detail != "" {
				message += "：" + d.Detail
			}
			if err == nil && a.ControlKey != "" && d.PlanFresh {
				message = "套餐、钱包与账单已刷新；目录检测不证明推理授权"
			}
			s.metaDirty.Store(true)
			// 200 means the read-only diagnostic completed, NOT that every
			// upstream succeeded. Keep failures explicit instead of a proxy 502.
			writeJSON(w, http.StatusOK, map[string]any{"ok": err == nil && a.ControlKey != "" && d.PlanFresh, "quotaRefreshed": q.OpenDesign.Plan.State == "ok" && d.PlanFresh, "message": message, "diagnosis": d, "checks": q.OpenDesign, "nextAt": q.NextAt})
			return
		}
		if err != nil {
			apiError(w, http.StatusBadGateway, errors.New("额度读取失败："+err.Error()))
			return
		}
	}
	s.metaDirty.Store(true)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// apiTestAccount checks the runtime key with the free /models listing and
// the control key with the workspace read. With inference set it also
// sends one tiny real request, which costs credits.
// apiAccountKeys returns the unmasked keys so the admin can copy them from the edit dialog.
func (s *Server) apiAccountKeys(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a, ok := s.cfg.Get().Account(r.PathValue("id"))
	if !ok {
		apiError(w, http.StatusNotFound, errors.New("account not found"))
		return
	}
	if a.Provider == config.ProviderFactory && a.FactoryRefreshToken != "" {
		writeJSON(w, http.StatusOK, map[string]string{"oauth": "true", "proxyUrl": a.ProxyURL})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"runtimeKey": a.RuntimeKey, "controlKey": a.ControlKey, "proxyUrl": a.ProxyURL})
}

func (s *Server) apiTestAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := s.cfg.Get()
	a, ok := cfg.Account(id)
	if !ok {
		apiError(w, http.StatusNotFound, errors.New("account not found"))
		return
	}
	var in struct {
		Inference bool   `json:"inference"`
		Model     string `json:"model"`
	}
	_ = readBody(r, &in)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if a.Provider == config.ProviderFactory {
		writeJSON(w, http.StatusOK, s.testFactory(ctx, cfg, a, in.Inference, in.Model))
		return
	}
	if config.IsOpenCode(a.Provider) {
		writeJSON(w, http.StatusOK, s.testOpenCode(ctx, cfg, a, in.Inference, in.Model))
		return
	}
	client := s.httpClient(a.ProxyURL)
	if a.Provider == config.ProviderX50 {
		client = s.x50HTTPClient(cfg, a.ProxyURL)
	} else if a.Provider == config.ProviderDeploy {
		client = s.deployHTTPClient(cfg, a.ProxyURL)
	} else if a.Provider == config.ProviderTencentCloudMaaS {
		client = s.tcmaasHTTPClient(cfg, a.ProxyURL)
	}
	if a.Provider == config.ProviderOllama {
		client = egressid.OllamaClient(client)
	} else if a.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(a.Provider) {
		client = opencode.NoRedirect(client)
	}
	out := map[string]any{}

	if a.Provider == config.ProviderModal && config.ModalTokenIncomplete(a.RuntimeKey) {
		// every Modal host answers a bare Token ID with a 401 whose wording
		// names the fix, so say it here rather than let it read as an outage
		out["runtime"] = map[string]any{"ok": false, "error": "Proxy Token 不完整：只有 wk-<id> 那段，Modal 要的是 wk-<id>.ws-<secret>（到 modal.com/settings/proxy-auth-tokens 复制完整值；老 token 的 secret 只在创建时显示一次，看不到就新建一个）"}
		writeJSON(w, http.StatusOK, out)
		return
	}
	t0 := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, cfg.RuntimeBase(a)+"/models", nil)
	egressid.Apply(req.Header, egressid.For(a.ID))
	req.Header.Set("Authorization", "Bearer "+a.RuntimeKey)
	if resp, err := client.Do(req); err != nil {
		out["runtime"] = map[string]any{"ok": false, "error": redactSecrets(cfg, err.Error())}
	} else {
		var body struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body)
		resp.Body.Close()
		out["runtime"] = map[string]any{"ok": resp.StatusCode == 200, "status": resp.StatusCode, "models": len(body.Data), "ms": time.Since(t0).Milliseconds()}
		if config.NativeChatOnly(a.Provider) {
			// "models" 单独一个字段：否则前端 `runtime.models` 在页面上被读成
			// 空值，看起来像目录没读到；模型名也一并回传，省得去猜默认模型。
			ids := make([]string, 0, len(body.Data))
			for _, m := range body.Data {
				if m.ID != "" {
					ids = append(ids, m.ID)
				}
			}
			out["runtime"] = map[string]any{"ok": resp.StatusCode == 200 && len(body.Data) > 0, "status": resp.StatusCode, "models": len(body.Data), "modelIds": ids, "ms": time.Since(t0).Milliseconds(), "note": "目录仅是模型发现，不校验 Key 激活状态或推理授权；需单独勾选真实推理测试"}
			// 余额是"未接入"，不是"0"；reason 里写清楚怎么才能接入。
			if a.Provider == config.ProviderDeploy {
				out["quota"] = map[string]any{"state": "not-connected", "reason": quota.DeployQuotaReason, "hint": quota.DeployQuotaHint}
			}
		}
		if a.Provider == config.ProviderTencentCloudMaaS {
			ids := make([]string, 0, len(body.Data))
			for _, m := range body.Data {
				if m.ID != "" {
					ids = append(ids, m.ID)
				}
			}
			out["runtime"] = map[string]any{"ok": resp.StatusCode == 200 && len(body.Data) > 0, "status": resp.StatusCode, "models": len(body.Data), "modelIds": ids, "ms": time.Since(t0).Milliseconds()}
			out["quota"] = map[string]any{"state": quota.TencentCloudMaaSQuotaNotConnected, "reason": quota.TencentCloudMaaSQuotaReason}
		}
	}
	if a.Provider == config.ProviderX50 {
		err := s.quota.RefreshNow(ctx, a)
		q := s.quota.Get(a.ID)
		fresh := q != nil && q.CatalogSource == quota.ResponseBindingSource(s.cfg.Get(), a) && q.FreshX50(time.Now(), time.Duration(cfg.X50.EffectiveQuota().StaleSec)*time.Second)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		out["balance"] = map[string]any{"ok": fresh, "error": msg, "state": q}
		s.metaDirty.Store(true)
	}
	if a.ControlKey != "" && a.Provider != config.ProviderX50 {
		qc := &quota.Client{Base: cfg.Upstream.ControlBase, HTTP: client}
		if ws, err := qc.Workspace(ctx, a.ControlKey, a.ID); err != nil {
			out["control"] = map[string]any{"ok": false, "error": err.Error()}
		} else {
			out["control"] = map[string]any{"ok": true, "workspaceId": ws.WorkspaceID(), "workspaceName": ws.Name, "tier": ws.PersonalMembershipTier}
		}
	}
	if a.Provider == config.ProviderOllama {
		// the API key reads its own balance; a refused read is the key itself
		qc := &quota.Client{Base: cfg.ControlBase(a), HTTP: client}
		if b, err := qc.Balance(ctx, cfg.ControlBase(a), a.RuntimeKey, a.ID); err != nil {
			out["balance"] = map[string]any{"ok": false, "error": err.Error()}
		} else {
			out["balance"] = map[string]any{"ok": true, "includedUsd": b.IncludedUSD, "allowanceUsd": b.AllowanceUSD,
				"purchasedUsd": b.PurchasedUSD, "sessionPercent": percentJSON(b.SessionPercent), "weeklyPercent": percentJSON(b.WeeklyPercent),
				"periodUntil": b.PeriodUntil}
		}
	}
	if in.Inference {
		model := in.Model
		if model == "" {
			switch a.Provider {
			case config.ProviderX50:
				model = config.X50DefaultModel
			case config.ProviderDeploy:
				model = config.DeployDefaultModel
			case config.ProviderRiver:
				model = "deepseek-ai/DeepSeek-V4.1-Flash"
			case config.ProviderOllama:
				model = "gpt-oss:20b"
			case config.ProviderMistral, config.ProviderMistralVIP:
				model = "deepseek-v4-1-flash-1017"
			case config.ProviderModelStudio:
				// The plan decides which models exist (a Token Plan key gets
				// "Model not exist." for anything outside its catalogue), so
				// the account's own listing decides. Measured 2026-11-11:
				// qwen3.8-flash is in the Token Plan catalogue and answers on
				// both Chat Completions and Messages.
				model = s.firstCatalogModel(a)
				if model == "" {
					model = "qwen3.8-flash"
				}
			case config.ProviderTencentCloudMaaS:
				model = s.firstCatalogModel(a)
				if model == "" {
					model = config.TencentCloudMaaSDefaultModel
				}
			case config.ProviderModal, config.ProviderTokenHarbor:
				// Use the account catalog, never guess a model for these pools.
				// a Modal model is an Endpoint hostname that differs per
				// workspace: the account's own catalogue is the only source
				model = s.firstCatalogModel(a)
				if model == "" {
					message := "没有读到该 token 的 Endpoint 列表（/v1/models）：Modal 的模型名就是 Endpoint 的 hostname，无法猜默认值，请手动填写"
					if a.Provider == config.ProviderTokenHarbor {
						message = "没有读到该账号的模型目录（/v1/models），不能猜默认模型，请刷新目录或手动填写"
					}
					out["inference"] = map[string]any{"ok": false, "error": message}
					writeJSON(w, http.StatusOK, out)
					return
				}
			default:
				model = "deepseek-v4.1-flash"
			}
		}
		maxTokens := 1
		if config.NativeChatOnly(a.Provider) {
			maxTokens = 256
		} // reasoning models may return null content at tiny budgets.
		payload, _ := json.Marshal(map[string]any{"model": model, "max_tokens": maxTokens, "messages": []map[string]string{{"role": "user", "content": "ping"}}})
		t1 := time.Now()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RuntimeBase(a)+"/chat/completions", bytes.NewReader(payload))
		egressid.Apply(req.Header, egressid.For(a.ID))
		req.Header.Set("Authorization", "Bearer "+a.RuntimeKey)
		req.Header.Set("Content-Type", "application/json")
		if resp, err := client.Do(req); err != nil {
			out["inference"] = map[string]any{"ok": false, "error": redactSecrets(cfg, err.Error())}
		} else {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
			resp.Body.Close()
			res := map[string]any{"ok": resp.StatusCode == 200, "status": resp.StatusCode, "ms": time.Since(t1).Milliseconds(), "model": model}
			if config.NativeChatOnly(a.Provider) && resp.StatusCode == 200 {
				res["ok"] = false
				var completion struct {
					Choices []struct {
						Message struct {
							Content          string `json:"content"`
							ReasoningContent string `json:"reasoning_content"`
							Reasoning        string `json:"reasoning"`
						} `json:"message"`
					} `json:"choices"`
				}
				switch {
				case json.Unmarshal(b, &completion) != nil || len(completion.Choices) == 0:
					res["error"] = "上游 200 但缺少有效 Chat choices，不能视为推理成功"
				case strings.TrimSpace(completion.Choices[0].Message.Content) != "":
					// reasoning 模型在 max_tokens=256 时只出思考、content 为空；
					// 只有真正拿到可见回答才算这条真实请求通过
					res["ok"] = true
					reply := []rune(strings.TrimSpace(completion.Choices[0].Message.Content))
					if len(reply) > 80 {
						reply = append(reply[:80], '…')
					}
					res["reply"] = string(reply)
				default:
					// 思考内容被 max_tokens 截断：上游确实在生成，但没给出回答。
					// 不冒充 ok（否则会被当成"Key 已可推理"），给出可执行建议。
					res["error"] = "上游返回 200 但没有可见 content：回复只有思考内容，被 max_tokens=256 截断或被上游过滤。这不是 Key 失效，重试或调大 max_tokens 再判定"
					res["sawReasoning"] = strings.TrimSpace(completion.Choices[0].Message.ReasoningContent+
						completion.Choices[0].Message.Reasoning) != ""
				}
			}
			if resp.StatusCode != 200 {
				res["error"], _ = errorReason(cfg, b, resp.Header.Get("Content-Type"))
			}
			out["inference"] = res
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// firstCatalogModel is the first model an account's key could call, for a
// pool whose model names can't be guessed (Modal's Endpoint hostnames).
func (s *Server) firstCatalogModel(a config.Account) string {
	ms := s.quota.View(a.ID).Models(time.Now())
	if len(ms) == 0 {
		return ""
	}
	sort.Strings(ms)
	return ms[0]
}

// ---- device authorization: add an account by approving in its browser session ----

type deviceFlow struct {
	ID            string    `json:"id"`
	UserCode      string    `json:"userCode"`
	ActivationURL string    `json:"activationUrl"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Status        string    `json:"status"` // pending | approved | expired | failed | cancelled
	Error         string    `json:"error,omitempty"`
	AccountID     string    `json:"accountId,omitempty"`
	Email         string    `json:"email,omitempty"`
	Updated       bool      `json:"updated,omitempty"`
	group         string
	accountID     string // re-authorize this account
	deviceID      string
	secret        string
	cancel        context.CancelFunc
}

type deviceFlows struct {
	mu    sync.Mutex
	flows map[string]*deviceFlow
}

func newDeviceFlows() *deviceFlows { return &deviceFlows{flows: map[string]*deviceFlow{}} }

func (d *deviceFlows) view(id string) (deviceFlow, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f := d.flows[id]
	if f == nil {
		return deviceFlow{}, false
	}
	return *f, true
}

func (s *Server) apiDeviceStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Group     string `json:"group"`
		AccountID string `json:"accountId"`
		ProxyURL  string `json:"proxyUrl"`
	}
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	cfg := s.cfg.Get()
	proxy := in.ProxyURL
	if in.AccountID != "" {
		a, ok := cfg.Account(in.AccountID)
		if !ok {
			apiError(w, http.StatusNotFound, errors.New("account not found"))
			return
		}
		proxy = a.ProxyURL
	}
	qc := &quota.Client{Base: cfg.Upstream.ControlBase, HTTP: s.httpClient(proxy)}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	start, err := qc.StartDevice(ctx, "account-pool")
	if err != nil {
		apiError(w, http.StatusBadGateway, errors.New("申请设备授权失败："+err.Error()))
		return
	}
	bg, bgCancel := context.WithDeadline(s.poolWorkContext(config.ProviderOpenDesign), start.ExpiresAt.Add(30*time.Second))
	f := &deviceFlow{ID: randHex(8), UserCode: start.UserCode, ActivationURL: start.ActivationURL, ExpiresAt: start.ExpiresAt,
		Status: "pending", group: in.Group, accountID: in.AccountID, deviceID: start.DeviceID, secret: start.DeviceSecret, cancel: bgCancel}
	s.devices.mu.Lock()
	for id, old := range s.devices.flows {
		if old.Status != "pending" && time.Since(old.ExpiresAt) > time.Hour {
			delete(s.devices.flows, id)
		}
	}
	s.devices.flows[f.ID] = f
	s.devices.mu.Unlock()
	go s.pollDevice(bg, f, qc, max(start.PollIntervalSeconds, 2), proxy)
	v, _ := s.devices.view(f.ID)
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) pollDevice(ctx context.Context, f *deviceFlow, qc *quota.Client, interval int, proxy string) {
	defer f.cancel()
	setStatus := func(st, msg string) {
		s.devices.mu.Lock()
		f.Status, f.Error, f.secret = st, msg, ""
		s.devices.mu.Unlock()
	}
	t := time.NewTicker(time.Duration(interval) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.devices.mu.Lock()
			if f.Status == "pending" {
				f.Status, f.secret = "expired", ""
			}
			s.devices.mu.Unlock()
			return
		case <-t.C:
		}
		s.devices.mu.Lock()
		secret, status := f.secret, f.Status
		s.devices.mu.Unlock()
		if status != "pending" {
			return
		}
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		tok, err := qc.PollDevice(c, f.deviceID, secret)
		cancel()
		if err != nil {
			var he *quota.HTTPError
			if errors.As(err, &he) && he.Status >= 400 && he.Status < 500 && he.Status != 429 {
				setStatus("failed", err.Error())
				return
			}
			continue
		}
		switch tok.Status {
		case "pending", "":
			continue
		case "approved":
		default:
			setStatus(tok.Status, "")
			return
		}
		if tok.RuntimeKey == "" || tok.ControlKey == "" {
			setStatus("failed", "approved but keys are missing")
			return
		}
		email, userID := "", ""
		if tok.User != nil {
			email, userID = tok.User.Email, tok.User.ID
		}
		accountID, updated, err := s.storeDeviceKeys(f, email, userID, tok.RuntimeKey, tok.ControlKey, proxy)
		s.devices.mu.Lock()
		f.secret = ""
		if err != nil {
			f.Status, f.Error = "failed", err.Error()
		} else {
			f.Status, f.AccountID, f.Email, f.Updated = "approved", accountID, email, updated
		}
		s.devices.mu.Unlock()
		return
	}
}

// storeDeviceKeys adds the account, or replaces the keys of the account
// being re-authorized or already holding that email.
func (s *Server) storeDeviceKeys(f *deviceFlow, email, userID, runtimeKey, controlKey, proxy string) (string, bool, error) {
	id, updated := "", false
	_, err := s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.Accounts {
			a := &c.Accounts[i]
			if (f.accountID != "" && a.ID == f.accountID) || (f.accountID == "" && email != "" && strings.EqualFold(a.Email, email)) {
				if f.accountID != "" && a.Email != "" && email != "" && !strings.EqualFold(a.Email, email) {
					return errors.New("批准的账号 " + email + " 与要重新授权的账号 " + a.Email + " 不一致")
				}
				a.RuntimeKey, a.ControlKey, a.UserID = runtimeKey, controlKey, userID
				if email != "" {
					a.Email = email
				}
				id, updated = a.ID, true
				return nil
			}
		}
		a := config.Account{ID: config.NewID("acc_"), Name: email, Email: email, UserID: userID, Group: f.group,
			Enabled: true, RuntimeKey: runtimeKey, ControlKey: controlKey, ProxyURL: proxy}
		c.Accounts = append(c.Accounts, a)
		id = a.ID
		return nil
	})
	if err == nil {
		s.pool.Recover(id)
	}
	return id, updated, err
}

func (s *Server) apiDevicePoll(w http.ResponseWriter, r *http.Request) {
	v, ok := s.devices.view(r.PathValue("flow"))
	if !ok {
		apiError(w, http.StatusNotFound, errors.New("flow not found"))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) apiDeviceCancel(w http.ResponseWriter, r *http.Request) {
	s.devices.mu.Lock()
	if f := s.devices.flows[r.PathValue("flow")]; f != nil && f.Status == "pending" {
		f.Status, f.secret = "cancelled", ""
		f.cancel()
	}
	s.devices.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- client keys ----

func (s *Server) apiClientKeys(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	type view struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Group     string    `json:"group"`
		KeyPrefix string    `json:"keyPrefix"`
		Key       string    `json:"key,omitempty"`
		Enabled   bool      `json:"enabled"`
		CreatedAt time.Time `json:"createdAt"`
	}
	out := []view{}
	want := providerParam(r)
	for _, k := range cfg.ClientKeys {
		if want != "" && keyPool(cfg, k) != want {
			continue // a key whose group is empty counts as OpenDesign
		}
		out = append(out, view{k.ID, k.Name, k.Group, k.KeyPrefix, k.Key, k.Enabled, k.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision, "keys": out})
}

func (s *Server) apiCreateClientKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Group    string `json:"group"`
		Provider string `json:"provider"`
	}
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	// the pool is written on the key itself, so it stays this pool's key even
	// while its group holds no account yet; the console tab names it, else
	// the request does
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = providerParam(r)
	}
	if provider != "" && !config.KnownProvider(provider) {
		apiError(w, http.StatusBadRequest, errors.New("provider must be one of: "+strings.Join(config.Providers, ", ")))
		return
	}
	key := "sk-odb-" + randHex(24)
	k := config.ClientKey{ID: config.NewID("ck_"), Name: strings.TrimSpace(in.Name), Group: strings.TrimSpace(in.Group), Provider: provider,
		KeyHash: config.HashKey(key), KeyPrefix: key[:11] + "…" + key[len(key)-4:], Key: key, Enabled: true, CreatedAt: time.Now().UTC()}
	if _, err := s.cfg.Update(-1, func(c *config.Config) error { c.ClientKeys = append(c.ClientKeys, k); return nil }); err != nil {
		s.configError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": k.ID, "key": key})
}

func (s *Server) apiUpdateClientKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Name     *string `json:"name"`
		Group    *string `json:"group"`
		Provider *string `json:"provider"`
		Enabled  *bool   `json:"enabled"`
	}
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	if in.Provider != nil && !config.KnownProvider(strings.TrimSpace(*in.Provider)) {
		apiError(w, http.StatusBadRequest, errors.New("provider must be one of: "+strings.Join(config.Providers, ", ")))
		return
	}
	_, err := s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.ClientKeys {
			k := &c.ClientKeys[i]
			if k.ID != id {
				continue
			}
			if in.Name != nil {
				k.Name = strings.TrimSpace(*in.Name)
			}
			if in.Group != nil && strings.TrimSpace(*in.Group) != k.Group {
				// a key may only move to a group of its own pool: handing an
				// Ollama key to River's group would make it route elsewhere
				group := strings.TrimSpace(*in.Group)
				pool := c.GroupPool(group)
				if want := in.Provider; want != nil {
					pool = strings.TrimSpace(*want)
				}
				if pool == "" {
					pool = k.Provider
				}
				if pool != k.Provider {
					return fmt.Errorf("group %q 属于 %s 号池，这把密钥属于 %s 号池：同一把密钥不能换池，请新建密钥", group, pool, k.Provider)
				}
				k.Group = group
			}
			if in.Provider != nil {
				k.Provider = strings.TrimSpace(*in.Provider)
			}
			if in.Enabled != nil {
				k.Enabled = *in.Enabled
			}
			return nil
		}
		return errors.New("client key not found")
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiDeleteClientKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, err := s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.ClientKeys {
			if c.ClientKeys[i].ID == id {
				c.ClientKeys = append(c.ClientKeys[:i], c.ClientKeys[i+1:]...)
				return nil
			}
		}
		return errors.New("client key not found")
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- settings ----

type settingsDoc struct {
	Revision    int64                `json:"revision"`
	Upstream    config.Upstream      `json:"upstream"`
	Routing     config.Routing       `json:"routing"`
	Quota       config.Quota         `json:"quota"`
	Logs        config.Logs          `json:"logs"`
	Pricing     pricing.Config       `json:"pricing"`
	ErrorRules  []rules.ErrorRule    `json:"errorRules"`
	RetryRules  []rules.RetryRule    `json:"retryRules"`
	OpenCode    *config.OpenCode     `json:"opencode,omitempty"`
	TokenHarbor *tokenHarborSettings `json:"tokenHarbor,omitempty"`
	Mistral     *config.Mistral      `json:"mistral,omitempty"`
	ModelStudio      *modelStudioSettings      `json:"modelStudio,omitempty"`
	TencentCloudMaaS *tencentCloudMaaSSettings `json:"tencentCloudMaaS,omitempty"`
	X50         *x50Settings         `json:"x50,omitempty"`
	Factory     *config.Factory      `json:"factory,omitempty"`
	Deploy      *deploySettings      `json:"deploy,omitempty"`
	ALTAPI      *altapiSettings      `json:"altapi,omitempty"`
}

// altapiSettings is the console-editable part of the altapi pool. The balance
// divisor lives here because a fork could change quota_per_unit; the live
// /api/status value still wins per read.
type altapiSettings struct {
	BaseURL           string   `json:"baseUrl"`
	QuotaPerUnit      *float64 `json:"quotaPerUnit,omitempty"`
	ModelSyncSec      *int     `json:"modelSyncSec,omitempty"`
	DetailLog         *bool    `json:"detailLog,omitempty"`
	LowBalanceDisable *bool    `json:"lowBalanceDisable,omitempty"`
	MinBalanceUSD     *float64 `json:"minBalanceUsd,omitempty"`
}

type deploySettings struct {
	BaseURL         string `json:"baseUrl"`
	ModelSyncSec    int    `json:"modelSyncSec"`
	DetailLog       *bool  `json:"detailLog,omitempty"`
	CachePreference *int   `json:"cachePreference,omitempty"`
	QuotaState      string `json:"quotaState,omitempty"`
	QuotaReason     string `json:"quotaReason,omitempty"`
}

type tencentCloudMaaSSettings struct {
	BaseURL                        string `json:"baseUrl"`
	AnthropicBaseURL               string `json:"anthropicBaseUrl"`
	ModelSyncSec                   int    `json:"modelSyncSec"`
	BindingCapacity                *int   `json:"bindingCapacity,omitempty"`
	InjectPromptCacheKey           *bool  `json:"injectPromptCacheKey,omitempty"`
	InjectPromptCacheKeyOnMessages *bool  `json:"injectPromptCacheKeyOnMessages,omitempty"`
	InjectSessionHeader            *bool  `json:"injectSessionHeader,omitempty"`
	PromptCacheKeyPrefix           string `json:"promptCacheKeyPrefix"`
	DetailLog                      *bool  `json:"detailLog,omitempty"`
	RequestLog                     *bool  `json:"requestLog,omitempty"`
	ErrorLog                       *bool  `json:"errorLog,omitempty"`
	QuotaState                     string `json:"quotaState,omitempty"`
	QuotaReason                    string `json:"quotaReason,omitempty"`
}

// modelStudioSettings is the projection of the Model Studio pool's own
// settings. It carries no credential: the console reader (if it is ever
// wired) never accepts a session through this endpoint.
type modelStudioSettings struct {
	Region        string            `json:"region"`
	ModelSyncSec  int               `json:"modelSyncSec"`
	DetailLog     bool              `json:"detailLog"`
	PlanOverrides map[string]string `json:"planOverrides,omitempty"`
	// Console reports the Credits reader's state; it is read-only here
	// because the reader is not implemented (see quota.ModelStudioQuotaReason).
	Console modelStudioConsoleView `json:"console"`
}

type modelStudioConsoleView struct {
	Enabled          bool   `json:"enabled"`
	Endpoint         string `json:"endpoint"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	SubscriptionPath string `json:"subscriptionPath"`
}

// modelStudioSubscriptionPath is the private console gateway action that
// would serve Credits once a session is bound (measured 2026-11-11).
const modelStudioSubscriptionPath = "/data/api.json?action=zeldaHttp.apikeyMgr./tokenplan/personal/api/v2/subscription&product=bailian"

func (s *Server) apiSettings(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Get()
	prov := providerOf(providerParam(r)) // the pool whose rules are shown
	errRules, retRules := c.RulesFor(prov)
	defErr := config.DefaultErrorRulesFor(prov)
	defaultPrices := pricing.Defaults()
	if prov == config.ProviderX50 {
		defaultPrices = c.X50.EffectivePricing().Models
	}
	if prov == config.ProviderFactory {
		defaultPrices = c.Factory.EffectivePricing().Models
	}
	if prov == config.ProviderDeploy {
		defaultPrices = config.DefaultDeployPricing().Models
	}
	if prov == config.ProviderTencentCloudMaaS {
		defaultPrices = config.DefaultTencentCloudMaaSPricing().Models
	}
	if config.IsMistralFamily(prov) {
		defaultPrices = config.DefaultMistralPricing().Models
	}
	defaults := map[string]any{"errorRules": defErr, "retryRules": config.DefaultRetryRulesFor(prov), "pricing": defaultPrices, "mistralPerformance": config.DefaultMistral().EffectivePerformance()}
	if prov == config.ProviderFactory {
		// The console can fill the captured reference routes without
		// overwriting an existing custom list until the operator saves it.
		defaults["factoryModels"] = config.DefaultFactoryModels()
	}
	ocView := c.OpenCode
	goBindCap := ocView.EffectiveGoBindingCapacity()
	ocView.GoBindingCapacity = &goBindCap
	tcBindCap := c.TencentCloudMaaS.EffectiveBindingCapacity()
	tcInjectKey := c.TencentCloudMaaS.EffectiveInjectPromptCacheKey()
	tcInjectMsg := c.TencentCloudMaaS.InjectPromptCacheKeyOnMessages
	tcInjectSess := c.TencentCloudMaaS.EffectiveInjectSessionHeader()
	tcDetail := c.TencentCloudMaaS.DetailLog
	tcReqLog := c.TencentCloudMaaS.RequestsEnabled()
	tcErrLog := c.TencentCloudMaaS.ErrorsEnabled()
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":   settingsDoc{Factory: &c.Factory, TencentCloudMaaS: &tencentCloudMaaSSettings{BaseURL: c.TencentCloudMaaS.EffectiveBaseURL(), AnthropicBaseURL: c.TencentCloudMaaS.AnthropicBaseURL, ModelSyncSec: c.TencentCloudMaaS.ModelSyncSec, BindingCapacity: &tcBindCap, InjectPromptCacheKey: &tcInjectKey, InjectPromptCacheKeyOnMessages: &tcInjectMsg, InjectSessionHeader: &tcInjectSess, PromptCacheKeyPrefix: c.TencentCloudMaaS.EffectivePromptCacheKeyPrefix(), DetailLog: &tcDetail, RequestLog: &tcReqLog, ErrorLog: &tcErrLog, QuotaState: quota.TencentCloudMaaSQuotaNotConnected, QuotaReason: quota.TencentCloudMaaSQuotaReason}, X50: &x50Settings{BaseURL: c.X50.BaseURL, ModelSyncSec: c.X50.ModelSyncSec, DetailLog: &c.X50.DetailLog, RequestLog: c.X50.RequestLog, ErrorLog: c.X50.ErrorLog}, Revision: c.Revision, Upstream: c.Upstream, Routing: c.ForProvider(prov).Routing, Quota: c.ForProvider(prov).Quota, Logs: c.Logs, Pricing: c.ForProvider(prov).Pricing, Deploy: &deploySettings{BaseURL: c.Deploy.BaseURL, ModelSyncSec: c.Deploy.ModelSyncSec, DetailLog: &c.Deploy.DetailLog, CachePreference: func() *int { v := c.Deploy.EffectiveCachePreference(); return &v }(), QuotaState: "not-connected", QuotaReason: quota.DeployQuotaReason}, ErrorRules: errRules, RetryRules: retRules, OpenCode: &ocView, Mistral: func() *config.Mistral { m := c.MistralFor(prov); return &m }(), TokenHarbor: &tokenHarborSettings{BaseURL: c.TokenHarbor.BaseURL, ModelSyncSec: c.TokenHarbor.ModelSyncSec, AccountSyncSec: c.TokenHarbor.AccountSyncSec, DetailLog: &c.TokenHarbor.DetailLog}, ALTAPI: &altapiSettings{BaseURL: c.ALTAPI.BaseURL, QuotaPerUnit: &c.ALTAPI.QuotaPerUnit, ModelSyncSec: &c.ALTAPI.ModelSyncSec, DetailLog: &c.ALTAPI.DetailLog, LowBalanceDisable: &c.ALTAPI.LowBalanceDisable, MinBalanceUSD: &c.ALTAPI.MinBalanceUSD}, ModelStudio: &modelStudioSettings{Region: c.ModelStudio.Region, ModelSyncSec: c.ModelStudio.ModelSyncSec, DetailLog: c.ModelStudio.DetailLog, PlanOverrides: c.ModelStudio.PlanOverrides, Console: modelStudioConsoleView{Enabled: c.ModelStudio.Console.Enabled, Endpoint: c.ModelStudio.Console.Endpoint, State: quota.ModelStudioQuotaNotConnected, Reason: quota.ModelStudioQuotaReason, SubscriptionPath: modelStudioSubscriptionPath}}},
		"provider":   prov,
		"strategies": config.Strategies,
		"defaults":   defaults,
	})
}

func (s *Server) apiSaveSettings(w http.ResponseWriter, r *http.Request) {
	var in settingsDoc
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	prov := providerOf(providerParam(r)) // which pool's rules this save replaces
	cfg, err := s.cfg.Update(in.Revision, func(c *config.Config) error {
		// Independent opaque-key pools must not overwrite shared/other-pool
		// settings even when the console submits a full settings document.
		independent := config.NativeGateway(prov) || prov == config.ProviderALTAPI || prov == config.ProviderTencentCloudMaaS
		if !independent {
			c.Upstream, c.Logs = in.Upstream, in.Logs
			// Mistral-family pools show and save their own price table.
			if !config.IsMistralFamily(prov) {
				c.Pricing = in.Pricing
			}
		}
		if !config.IsMistralFamily(prov) && prov != config.ProviderModelStudio && prov != config.ProviderOpenCodeGo && !independent {
			c.Quota = in.Quota
		}
		if !config.StrictResponses(prov) && !config.IsMistralFamily(prov) && prov != config.ProviderModelStudio && !independent {
			c.Routing = in.Routing
		}
		if in.OpenCode != nil && !independent {
			prevGoQuota := c.OpenCode.GoQuota
			prevGoBindingCap := c.OpenCode.GoBindingCapacity
			c.OpenCode = *in.OpenCode
			if c.OpenCode.GoQuota == nil && prevGoQuota != nil && prov != config.ProviderOpenCodeGo {
				c.OpenCode.GoQuota = prevGoQuota
			}
			if c.OpenCode.GoBindingCapacity == nil && prevGoBindingCap != nil {
				c.OpenCode.GoBindingCapacity = prevGoBindingCap
			}
		}
		if in.TokenHarbor != nil && prov == config.ProviderTokenHarbor {
			c.TokenHarbor.BaseURL, c.TokenHarbor.ModelSyncSec = in.TokenHarbor.BaseURL, in.TokenHarbor.ModelSyncSec
			if in.TokenHarbor.DetailLog != nil {
				c.TokenHarbor.DetailLog = *in.TokenHarbor.DetailLog
			}
			if in.TokenHarbor.AccountSyncSec != nil {
				v := *in.TokenHarbor.AccountSyncSec
				c.TokenHarbor.AccountSyncSec = &v
			}
		}
		switch prov {
		case config.ProviderFactory:
			if in.Factory != nil {
				c.Factory.BaseURL = in.Factory.BaseURL
				c.Factory.InferenceURL = in.Factory.InferenceURL
				c.Factory.RequestSurface = in.Factory.RequestSurface
				c.Factory.OpenAIPlatform = in.Factory.OpenAIPlatform
				c.Factory.DetailLog = in.Factory.DetailLog
				c.Factory.StandardOnly = in.Factory.StandardOnly
				c.Factory.Compatibility = in.Factory.Compatibility
				c.Factory.DroidBody = in.Factory.DroidBody
				c.Factory.DroidVersion = strings.TrimSpace(in.Factory.DroidVersion)
				c.Factory.SystemMode = strings.TrimSpace(in.Factory.SystemMode)
				c.Factory.EscapeClientPhrases = in.Factory.EscapeClientPhrases
				if in.Factory.AmpSkipPromptRewrite != nil {
					c.Factory.AmpSkipPromptRewrite = in.Factory.AmpSkipPromptRewrite
				}
				c.Factory.ThinkingLevel = strings.ToLower(strings.TrimSpace(in.Factory.ThinkingLevel))
				c.Factory.IncludeThoughts = in.Factory.IncludeThoughts
				c.Factory.RenameAllTools = in.Factory.RenameAllTools
				c.Factory.Models = in.Factory.Models
				c.Factory.ProxyPool = in.Factory.ProxyPool
				c.Factory.UserAgents = in.Factory.UserAgents
				c.Factory.UserAgent = in.Factory.UserAgent
				c.Factory.ManagementUserAgent = in.Factory.ManagementUserAgent
			}
			c.Factory.Routing, c.Factory.Quota, c.Factory.Pricing = &in.Routing, &in.Quota, &in.Pricing
			c.FactoryErrorRules, c.FactoryRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderX50:
			if in.X50 != nil {
				c.X50.BaseURL = in.X50.BaseURL
				c.X50.ModelSyncSec = in.X50.ModelSyncSec
				if in.X50.DetailLog != nil {
					c.X50.DetailLog = *in.X50.DetailLog
				}
				if in.X50.RequestLog != nil {
					c.X50.RequestLog = in.X50.RequestLog
				}
				if in.X50.ErrorLog != nil {
					c.X50.ErrorLog = in.X50.ErrorLog
				}
			}
			c.X50.Routing, c.X50.Quota, c.X50.Pricing = &in.Routing, &in.Quota, &in.Pricing
			c.X50ErrorRules, c.X50RetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderDeploy:
			if in.Deploy != nil {
				c.Deploy.BaseURL, c.Deploy.ModelSyncSec = in.Deploy.BaseURL, in.Deploy.ModelSyncSec
				if in.Deploy.DetailLog != nil {
					c.Deploy.DetailLog = *in.Deploy.DetailLog
				}
				if in.Deploy.CachePreference != nil {
					v := *in.Deploy.CachePreference
					c.Deploy.CachePreference = &v
				}
			}
			c.Deploy.Routing, c.Deploy.Quota, c.Deploy.Pricing = &in.Routing, &in.Quota, &in.Pricing
			c.DeployErrorRules, c.DeployRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderMistral, config.ProviderMistralVIP:
			m, errR, retR := &c.Mistral, &c.MistralErrorRules, &c.MistralRetryRules
			if prov == config.ProviderMistralVIP {
				m, errR, retR = &c.MistralVIP, &c.MistralVIPErrorRules, &c.MistralVIPRetryRules
			}
			if in.Mistral != nil {
				m.BaseURL = in.Mistral.BaseURL
				if in.Mistral.ModelSyncSec != nil {
					m.ModelSyncSec = in.Mistral.ModelSyncSec
				}
				if in.Mistral.DetailLog != nil {
					m.DetailLog = in.Mistral.DetailLog
				}
				if in.Mistral.BindingCapacity != nil {
					v := *in.Mistral.BindingCapacity
					m.BindingCapacity = &v
				}
				if in.Mistral.Performance != nil {
					v := *in.Mistral.Performance
					m.Performance = &v
				}
				if in.Mistral.WorkspaceQuotaTTLSec != nil {
					v := *in.Mistral.WorkspaceQuotaTTLSec
					m.WorkspaceQuotaTTLSec = &v
				}
				if in.Mistral.ChatMetadata != nil {
					v := *in.Mistral.ChatMetadata
					m.ChatMetadata = &v
				}
				if prov == config.ProviderMistralVIP {
					if in.Mistral.CacheRange != nil {
						v := *in.Mistral.CacheRange
						m.CacheRange = &v
					}
					if in.Mistral.MaxSessionsPerAccount != nil {
						v := *in.Mistral.MaxSessionsPerAccount
						m.MaxSessionsPerAccount = &v
					}
					if in.Mistral.DeprioritizeDropping != nil {
						v := *in.Mistral.DeprioritizeDropping
						m.DeprioritizeDropping = &v
					}
				}
			}
			m.Quota = &in.Quota
			m.Routing = &in.Routing
			m.Pricing = &in.Pricing
			*errR, *retR = in.ErrorRules, in.RetryRules
		case config.ProviderTokenHarbor:
			c.TokenHarbor.Routing = &in.Routing
			c.TokenHarborErrorRules, c.TokenHarborRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderALTAPI:
			// altapi carries its own base URL and divisor; the pool settings
			// replace this pool's rules only, never another pool's.
			if in.ALTAPI != nil {
				if v := strings.TrimSpace(in.ALTAPI.BaseURL); v != "" {
					c.ALTAPI.BaseURL = v
				}
				if in.ALTAPI.QuotaPerUnit != nil {
					c.ALTAPI.QuotaPerUnit = *in.ALTAPI.QuotaPerUnit
				}
				if in.ALTAPI.ModelSyncSec != nil {
					c.ALTAPI.ModelSyncSec = *in.ALTAPI.ModelSyncSec
				}
				if in.ALTAPI.DetailLog != nil {
					c.ALTAPI.DetailLog = *in.ALTAPI.DetailLog
				}
				if in.ALTAPI.LowBalanceDisable != nil {
					c.ALTAPI.LowBalanceDisable = *in.ALTAPI.LowBalanceDisable
				}
				if in.ALTAPI.MinBalanceUSD != nil {
					c.ALTAPI.MinBalanceUSD = *in.ALTAPI.MinBalanceUSD
				}
			}
			c.ALTAPI.Routing, c.ALTAPI.Quota, c.ALTAPI.Pricing = &in.Routing, &in.Quota, &in.Pricing
			c.ALTAPIErrorRules, c.ALTAPIRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderTencentCloudMaaS:
			if in.TencentCloudMaaS != nil {
				c.TencentCloudMaaS.BaseURL = strings.TrimSpace(in.TencentCloudMaaS.BaseURL)
				c.TencentCloudMaaS.AnthropicBaseURL = strings.TrimSpace(in.TencentCloudMaaS.AnthropicBaseURL)
				c.TencentCloudMaaS.ModelSyncSec = in.TencentCloudMaaS.ModelSyncSec
				if in.TencentCloudMaaS.BindingCapacity != nil {
					v := *in.TencentCloudMaaS.BindingCapacity
					c.TencentCloudMaaS.BindingCapacity = &v
				}
				if in.TencentCloudMaaS.InjectPromptCacheKey != nil {
					v := *in.TencentCloudMaaS.InjectPromptCacheKey
					c.TencentCloudMaaS.InjectPromptCacheKey = &v
				}
				if in.TencentCloudMaaS.InjectPromptCacheKeyOnMessages != nil {
					c.TencentCloudMaaS.InjectPromptCacheKeyOnMessages = *in.TencentCloudMaaS.InjectPromptCacheKeyOnMessages
				}
				if in.TencentCloudMaaS.InjectSessionHeader != nil {
					v := *in.TencentCloudMaaS.InjectSessionHeader
					c.TencentCloudMaaS.InjectSessionHeader = &v
				}
				c.TencentCloudMaaS.PromptCacheKeyPrefix = strings.TrimSpace(in.TencentCloudMaaS.PromptCacheKeyPrefix)
				if in.TencentCloudMaaS.DetailLog != nil {
					c.TencentCloudMaaS.DetailLog = *in.TencentCloudMaaS.DetailLog
				}
				if in.TencentCloudMaaS.RequestLog != nil {
					v := *in.TencentCloudMaaS.RequestLog
					c.TencentCloudMaaS.RequestLog = &v
				}
				if in.TencentCloudMaaS.ErrorLog != nil {
					v := *in.TencentCloudMaaS.ErrorLog
					c.TencentCloudMaaS.ErrorLog = &v
				}
			}
			c.TencentCloudMaaS.Routing = &in.Routing
			c.TencentCloudMaaS.Quota = &in.Quota
			c.TencentCloudMaaS.Pricing = &in.Pricing
			c.TencentCloudMaaSErrorRules, c.TencentCloudMaaSRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderModelStudio:
			if in.ModelStudio != nil {
				// Reject an unknown region instead of silently falling back:
				// a typo here changes which hosts (and keys) a pool talks to.
				if err := config.ValidateModelStudioRegion(in.ModelStudio.Region); err != nil {
					return err
				}
				c.ModelStudio.Region = strings.ToLower(strings.TrimSpace(in.ModelStudio.Region))
				c.ModelStudio.ModelSyncSec = in.ModelStudio.ModelSyncSec
				c.ModelStudio.DetailLog = in.ModelStudio.DetailLog
				if in.ModelStudio.PlanOverrides != nil {
					c.ModelStudio.PlanOverrides = in.ModelStudio.PlanOverrides
				} else {
					c.ModelStudio.PlanOverrides = map[string]string{}
				}
			}
			// This pool's routing/quota are its own: writing them here must
			// never touch another pool's block.
			c.ModelStudio.Quota = &in.Quota
			c.ModelStudio.Routing = &in.Routing
			c.ModelStudioErrorRules, c.ModelStudioRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderOpenCodeZen:
			c.OpenCode.ZenRouting = &in.Routing
			c.OpenCode.ZenErrorRules, c.OpenCode.ZenRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderOpenCodeGo:
			c.OpenCode.GoRouting = &in.Routing
			c.OpenCode.GoQuota = &in.Quota
			c.OpenCode.GoErrorRules, c.OpenCode.GoRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderRiver:
			c.RiverErrorRules, c.RiverRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderOllama:
			c.OllamaErrorRules, c.OllamaRetryRules = in.ErrorRules, in.RetryRules
		case config.ProviderModal:
			c.ModalErrorRules, c.ModalRetryRules = in.ErrorRules, in.RetryRules
		default:
			c.ErrorRules, c.RetryRules = in.ErrorRules, in.RetryRules
		}
		return nil
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	s.resetModels()
	writeJSON(w, http.StatusOK, map[string]any{"revision": cfg.Revision})
}

func (s *Server) apiReload(w http.ResponseWriter, r *http.Request) {
	if err := s.Reload(); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": s.cfg.Get().Revision})
}

// ---- logs ----

func parseTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.UnixMilli(ms), nil
	}
	return time.Parse(time.RFC3339, v)
}

func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	kind := r.PathValue("kind")
	allowed, ok := logstore.Filters[kind]
	if !ok {
		apiError(w, http.StatusNotFound, errors.New("unknown log kind"))
		return
	}
	q := r.URL.Query()
	filters := map[string]string{}
	limit, cursor := 50, int64(0)
	var since, until time.Time
	for k, vs := range q {
		v := vs[0]
		var err error
		switch {
		case k == "limit":
			limit, err = strconv.Atoi(v)
			if err == nil && (limit < 1 || limit > 200) {
				err = errors.New("limit must be 1..200")
			}
		case k == "cursor":
			cursor, err = strconv.ParseInt(v, 10, 64)
		case k == "since":
			since, err = parseTime(v)
		case k == "until":
			until, err = parseTime(v)
		default:
			known := false
			for _, f := range allowed {
				known = known || f == k
			}
			if !known {
				err = errors.New("unknown query parameter " + k)
			} else if v != "" {
				filters[k] = v
			}
		}
		if err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
	}
	page, err := s.logs.Query(kind, filters, since, until, limit, cursor)
	if errors.Is(err, logstore.ErrNotReady) {
		w.Header().Set("Retry-After", "2")
		apiError(w, http.StatusServiceUnavailable, err)
		return
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	if kind == "requests" {
		estimateLogCosts(s.cfg.Get(), page.Items)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": page.Items, "nextCursor": page.NextCursor, "dropped": s.logs.Dropped()})
}

// estimateLogCosts prices request records that were written without a cost
// (their pool had no price for the model yet) from the pool's current table.
// They are marked costEstimated so they can be told apart from records priced
// when they were served. Records without usage stay unpriced.
func estimateLogCosts(cfg *config.Config, items []json.RawMessage) {
	tables := map[string]pricing.Config{}
	for i, raw := range items {
		var r struct {
			TS                  time.Time `json:"ts"`
			Provider            string    `json:"provider"`
			Model               string    `json:"model"`
			InboundProtocol     string    `json:"inboundProtocol"`
			InputTokens         *int64    `json:"inputTokens"`
			CachedTokens        *int64    `json:"cachedTokens"`
			OutputTokens        *int64    `json:"outputTokens"`
			CacheCreationTokens *int64    `json:"cacheCreationTokens"`
			Cost                *float64  `json:"cost"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Cost != nil || r.InputTokens == nil && r.OutputTokens == nil {
			continue
		}
		// Same rule as the live path: the table has no cache-write price.
		if r.Provider == config.ProviderTokenHarbor && r.CacheCreationTokens != nil && *r.CacheCreationTokens > 0 {
			continue
		}
		table, ok := tables[r.Provider]
		if !ok {
			table = cfg.ForProvider(r.Provider).Pricing
			tables[r.Provider] = table
		}
		cost, cur, ok := table.Cost(r.Model, r.TS, r.InputTokens, r.CachedTokens, r.OutputTokens, r.InboundProtocol == "anthropic")
		if !ok {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		m["cost"], _ = json.Marshal(cost)
		m["currency"], _ = json.Marshal(cur)
		m["costEstimated"] = json.RawMessage("true")
		if out, err := json.Marshal(m); err == nil {
			items[i] = out
		}
	}
}

func (s *Server) apiClearLogs(w http.ResponseWriter, r *http.Request) {
	if err := s.logs.Clear(r.PathValue("kind")); err != nil {
		apiError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// logIDField is the record member DELETE /api/logs/{kind}/log/{id} matches.
// Each kind is addressed by the identifier it is displayed and searched by.
var logIDField = map[string]string{"requests": "requestId", "errors": "requestId", "details": "requestId", "perch": "id"}

// logMatches reports whether rec carries id under kind's identity field.
func logMatches(kind string, rec json.RawMessage, id string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(rec, &m) != nil {
		return false
	}
	var got string
	return json.Unmarshal(m[logIDField[kind]], &got) == nil && got == id
}

// deleteLog removes one record and confirms the store removed the record that
// carries kind's identity field, not merely a body that mentions the value.
func (s *Server) deleteLog(kind, id string) (logstore.Removed, error) {
	page, err := s.logs.Query(kind, map[string]string{logIDField[kind]: id}, time.Time{}, time.Time{}, 1, 0)
	if err != nil {
		return logstore.Removed{}, err
	}
	if len(page.Items) == 0 || !logMatches(kind, page.Items[0], id) {
		return logstore.Removed{}, logstore.ErrNotFound
	}
	return s.logs.Remove(kind, id)
}

func (s *Server) apiDeleteLog(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if _, ok := logIDField[kind]; !ok {
		apiError(w, http.StatusNotFound, errors.New("unknown log kind"))
		return
	}
	out, err := s.deleteLog(kind, r.PathValue("id"))
	switch {
	case errors.Is(err, logstore.ErrNotReady):
		w.Header().Set("Retry-After", "2")
		apiError(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, logstore.ErrNotFound):
		apiError(w, http.StatusNotFound, err)
	case err != nil:
		apiError(w, http.StatusInternalServerError, errors.New("删除日志失败"))
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) apiDeletePerchLog(w http.ResponseWriter, r *http.Request) {
	out, err := s.deleteLog("perch", r.PathValue("id"))
	switch {
	case errors.Is(err, logstore.ErrNotReady):
		w.Header().Set("Retry-After", "2")
		apiError(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, logstore.ErrNotFound):
		apiError(w, http.StatusNotFound, err)
	case err != nil:
		apiError(w, http.StatusInternalServerError, errors.New("删除日志失败"))
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

// ---- workflow ----

func (s *Server) apiPreview(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Group string `json:"group"`
		Model string `json:"model"`
	}
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	if in.Group == "" {
		in.Group = config.DefaultGroup
	}
	cfg := s.cfg.Get()
	order, excluded := s.pool.Preview(cfg.ForProvider(cfg.GroupPool(in.Group)), in.Group, in.Model)
	if order == nil {
		order = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"order": order, "excluded": excluded})
}

func (s *Server) apiResetCounts(w http.ResponseWriter, r *http.Request) {
	s.pool.ResetCounts()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- overview ----

type windowTotal struct {
	DurationSeconds int64 `json:"durationSeconds"`
	Used            int64 `json:"used"`
	Limit           int64 `json:"limit"`
	Remaining       int64 `json:"remaining"`
	Workspaces      int   `json:"workspaces"`
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	views := s.accountViews(cfg)
	want := providerParam(r)
	if want != "" {
		kept := views[:0]
		for _, v := range views {
			if providerOf(v.Provider) == want {
				kept = append(kept, v)
			}
		}
		views = kept
	}
	now := time.Now()
	statusCount := map[string]int{}
	groups := map[string]int{}
	seenWS := map[string]bool{}
	windows := map[int64]*windowTotal{}
	wallet, walletKnown := 0.0, 0
	authFailed, bindings := 0, 0
	// Ollama credits are per key (a team shares one balance, which this can't
	// dedupe), so they are summed per account and reported apart
	ollamaCredits, ollamaKnown := 0.0, 0
	// Modal has no balances to add up, only the Endpoints each token reaches
	modalEndpoints, modalKnown := 0, 0
	for _, v := range views {
		statusCount[v.Runtime.Status]++
		bindings += v.Runtime.Bindings
		groups[v.Group]++
		q := v.Quota
		if q == nil {
			continue
		}
		if q.AuthFailed {
			authFailed++
		}
		if v.Provider == config.ProviderOllama {
			if !v.QuotaFresh || q.Ollama == nil {
				continue
			}
			got := false
			for _, s := range []string{q.Ollama.IncludedUSD, q.Ollama.PurchasedUSD} {
				if f, ok := quota.ParseUSD(s); ok {
					ollamaCredits += f
					got = true
				}
			}
			if got {
				ollamaKnown++
			}
			continue
		}
		// a Modal account has no plan windows or wallet: only its Endpoint
		// catalogue is read, and that is summed apart below
		if v.Provider == config.ProviderModal {
			if !v.QuotaFresh {
				continue
			}
			modalEndpoints += len(q.Models(now))
			modalKnown++
			continue
		}
		// the same workspace is counted once; failed or stale reads count nothing
		if !v.QuotaFresh || q.WorkspaceID == "" || seenWS[q.WorkspaceID] {
			continue
		}
		seenWS[q.WorkspaceID] = true
		for _, win := range q.Windows {
			t := windows[win.DurationSeconds]
			if t == nil {
				t = &windowTotal{DurationSeconds: win.DurationSeconds}
				windows[win.DurationSeconds] = t
			}
			rem := win.EffectiveRemaining(now)
			t.Limit += win.Limit
			t.Remaining += rem
			t.Used += win.Limit - rem
			t.Workspaces++
		}
		if usd, ok := quota.ParseUSD(q.WalletUSD); ok {
			wallet += usd
			walletKnown++
		}
	}
	wl := []windowTotal{}
	for _, t := range windows {
		wl = append(wl, *t)
	}
	sort.Slice(wl, func(i, j int) bool { return wl[i].DurationSeconds > wl[j].DurationSeconds })
	groupList := []string{}
	for g := range groups {
		groupList = append(groupList, g)
	}
	for _, k := range cfg.ClientKeys {
		if want != "" && keyPool(cfg, k) != want {
			continue
		}
		if _, ok := groups[k.Group]; !ok {
			groups[k.Group] = 0
			groupList = append(groupList, k.Group)
		}
	}
	sort.Strings(groupList)
	clientKeys, strategy := len(cfg.ClientKeys), cfg.ForProvider(want).Routing.Strategy
	var goView *goOverview
	var tcView *tencentCloudMaaSOverview
	if want == config.ProviderOpenCodeGo {
		goView = s.goOverview(cfg, views)
		bindings = goView.Bindings.Sessions + goView.Bindings.Responses
	}
	if want == config.ProviderTencentCloudMaaS {
		tcView = s.tencentCloudMaaSOverviewFor(cfg, views)
		bindings = tcView.Bindings.Sessions + tcView.Bindings.Responses
	}
	if want != "" {
		clientKeys = 0
		for _, k := range cfg.ClientKeys {
			if keyPool(cfg, k) == want {
				clientKeys++
			}
		}
	}
	bindingLimit, bindingIndependent := s.pool.BindingCapacityFor(want)
	var mistralView *mistralOverview
	var cacheRangeView *cacheRangeOverview
	if config.IsMistralFamily(want) {
		mistralView = mistralOverviewForPool(views, want, now, cfg.MistralFor(want).PlanKeyForVibe())
	}
	if want == config.ProviderMistralVIP {
		cacheRangeView = s.mistralCacheRange.overview(cfg.MistralVIP.EffectiveCacheRange(), now)
		name := func(id string) string {
			if a, ok := cfg.Account(id); ok && a.Name != "" {
				return a.Name
			}
			return id
		}
		for i := range cacheRangeView.Recent {
			if id := cacheRangeView.Recent[i].Account; id != "" {
				cacheRangeView.Recent[i].AccountName = name(id)
			}
		}
		for _, id := range cacheRangeView.Deprioritized {
			cacheRangeView.DeprioritizedNames = append(cacheRangeView.DeprioritizedNames, name(id))
		}
	}
	out := map[string]any{
		"go":                      goView,
		"mistral":                 mistralView,
		"cacheRange":              cacheRangeView,
		"factory":                 factoryOverviewFor(views),
		"deploy":                  deployOverviewFor(views),
		"tencentCloudMaaS":        tcView,
		"accounts":                len(views),
		"status":                  statusCount,
		"groups":                  groupList,
		"windows":                 wl,
		"walletUsd":               wallet,
		"walletAccounts":          walletKnown,
		"ollamaCredits":           ollamaCredits,
		"ollamaAccounts":          ollamaKnown,
		"modalEndpoints":          modalEndpoints,
		"modalAccounts":           modalKnown,
		"authFailed":              authFailed,
		"workspaces":              len(seenWS),
		"bindings":                bindings,
		"bindingLimit":            bindingLimit,
		"bindingIndependent":      bindingIndependent,
		"sharedBindingLimit":      s.pool.BindingLimit(),
		"sharedBindings":          s.pool.SharedBindingCount(),
		"globalBindings":          s.pool.BindingCount(),
		"mistralBufferedBytes":    s.mistralBufferCounter(want).Load(),
		"mistralBufferLimitBytes": s.mistralBufferLimitFor(cfg, want),
		"factoryUsage":            s.factoryUsage(cfg),
		"logQueuedBytes":          s.logs.QueuedBytes(),
		"logQueueLength":          s.logs.QueueLength(),
		"stats":                   s.stats.SummaryFor(want),
		"cacheLifetime":           s.stats.LifetimeFor(want),
		"logsDropped":             s.logs.Dropped(),
		"clientKeys":              clientKeys,
		"provider":                want,
		"uptimeSec":               int64(time.Since(s.started).Seconds()),
		"strategy":                strategy,
	}
	if _, viewer := s.sessionViewer(r); viewer {
		viewerOverview(out)
	}
	writeJSON(w, http.StatusOK, out)
}

// apiResetCacheRate deliberately requires an explicit pool: a missing or
// misspelled provider must never turn into a cross-pool statistics reset.
func (s *Server) apiResetCacheRate(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	switch provider {
	case config.ProviderOpenDesign, config.ProviderRiver, config.ProviderOllama,
		config.ProviderModal, config.ProviderMistral, config.ProviderMistralVIP, config.ProviderTokenHarbor,
		config.ProviderOpenCodeZen, config.ProviderOpenCodeGo, config.ProviderFactory, config.ProviderDeploy, config.ProviderX50, config.ProviderTencentCloudMaaS:
	default:
		apiError(w, http.StatusBadRequest, errors.New("请指定有效的号池"))
		return
	}
	s.stats.ResetCacheRates(provider)
	s.statsDirty.Store(true)
	if err := s.saveMetadata(true); err != nil {
		apiError(w, http.StatusInternalServerError, errors.New("缓存命中率已在内存清空，但保存失败，请重试"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider": provider})
}

// keyPool is the pool a downstream key belongs to: its stored provider when
// the group has no account to say otherwise.
func keyPool(cfg *config.Config, k config.ClientKey) string {
	if p := cfg.GroupProvider(k.Group); p != "" {
		return p
	}
	if k.Provider != "" {
		return k.Provider
	}
	return providerOf(cfg.GroupPool(k.Group))
}

// providerOf normalizes an account's stored provider (empty = OpenDesign).
func providerOf(p string) string {
	if p == "" {
		return config.ProviderOpenDesign
	}
	return p
}

// percentJSON reports a legacy Ollama percentage as -1 when the plan has no
// such limit, so the console can tell "no limit" from "0% left".
func percentJSON(v *int) int {
	if v == nil {
		return -1
	}
	return *v
}
