package server

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/stats"
)

// Sub-accounts ("viewers") are read-only console logins. Their sessions go
// through viewerGate, which allows only an explicit list of routes and checks
// the pool and page grants on every request, so a changed or revoked grant
// takes effect without a re-login. Anything not listed is refused: a route
// added later stays admin-only until it is deliberately opened here.

var viewerNameRe = regexp.MustCompile(`^[A-Za-z0-9_.@-]{2,64}$`)

func (s *Server) viewerGate(w http.ResponseWriter, r *http.Request, user string, h http.HandlerFunc) {
	v, ok := s.cfg.Get().ViewerByID(user)
	if !ok || !v.Enabled {
		s.admin.destroyUser(user)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	switch r.Pattern {
	case "GET /api/pools", "POST /api/password":
		h(w, r)
		return
	case "GET /api/logs/{kind}", "GET /api/viewer/accounts", "GET /api/overview", "GET /api/accounts":
		page := r.PathValue("kind")
		switch r.Pattern {
		case "GET /api/overview":
			page = config.ViewerPageOverview
		case "GET /api/accounts":
			page = config.ViewerPageAccounts
		}
		if r.Pattern == "GET /api/viewer/accounts" || v.CanPage(page) {
			if p := r.URL.Query().Get("provider"); p != "" && v.CanPool(p) {
				h(w, r)
				return
			}
		}
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权限访问"})
}

// sessionViewer is the sub-account behind the request's session, if any.
func (s *Server) sessionViewer(r *http.Request) (config.Viewer, bool) {
	_, sess := s.admin.get(r)
	if sess == nil || sess.user == "" {
		return config.Viewer{}, false
	}
	return s.cfg.Get().ViewerByID(sess.user)
}

// apiViewerAccounts lists only account IDs and names, for the log filters of a
// sub-account that may not read /api/accounts (it carries keys and proxies).
func (s *Server) apiViewerAccounts(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("provider")
	out := []map[string]string{}
	for _, a := range s.cfg.Get().Accounts {
		if a.Provider == p {
			out = append(out, map[string]string{"id": a.ID, "name": a.Name})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

// viewerAccount is the account row a sub-account sees. It is an allowlist:
// keys, proxies, egress addresses, user agents, contact details, notes and
// upstream error texts (which can name a proxy) are left out, and a field
// added to accountView later stays hidden until it is copied here.
func viewerAccount(a accountView) accountView {
	v := accountView{ID: a.ID, Provider: a.Provider, Name: a.Name, Group: a.Group, Enabled: a.Enabled,
		MaxConcurrent: a.MaxConcurrent, MaxRPM: a.MaxRPM, Weight: a.Weight, Priority: a.Priority,
		CreatedAt: a.CreatedAt, Runtime: a.Runtime, QuotaFresh: a.QuotaFresh, MistralBudgetWindow: a.MistralBudgetWindow,
		RoutableModels: a.RoutableModels, SharedWith: a.SharedWith, TokenIncomplete: a.TokenIncomplete, Usage24h: a.Usage24h,
		ModelStudioPlan: a.ModelStudioPlan, ModelStudioQuotaState: a.ModelStudioQuotaState, ModelStudioQuotaNote: a.ModelStudioQuotaNote}
	if a.Diagnosis != nil {
		d := *a.Diagnosis
		d.Detail = ""
		v.Diagnosis = &d
	}
	if a.Deploy != nil {
		d := *a.Deploy
		d.CatalogError = ""
		v.Deploy = &d
	}
	if a.TencentCloudMaaS != nil {
		d := *a.TencentCloudMaaS
		d.CatalogError = ""
		v.TencentCloudMaaS = &d
	}
	if a.Factory != nil {
		f := *a.Factory
		f.UserID, f.OrgID, f.QuotaError = "", "", ""
		v.Factory = &f
	}
	if a.Quota != nil {
		q := *a.Quota
		q.WorkspaceMemberID, q.LastError, q.CatalogError, q.PerchError = "", "", "", ""
		if q.Factory != nil {
			f := *q.Factory
			f.UserID, f.OrgID, f.QuotaError = "", "", ""
			q.Factory = &f
		}
		if q.ALTAPI != nil {
			alt := *q.ALTAPI
			alt.UserID, alt.Username, alt.BalanceSource = 0, "", ""
			q.ALTAPI = &alt
		}
		v.Quota = &q
	}
	if a.FactoryUsage != nil {
		fu := *a.FactoryUsage
		fu.Email = ""
		v.FactoryUsage = &fu
	}
	return v
}

// viewerOverview strips what a sub-account may not see from an overview:
// per-egress statistics (keyed by proxy), account e-mails and the VIP
// cache-range strategy and its sessions.
func viewerOverview(o map[string]any) {
	if st, ok := o["stats"].(stats.Summary); ok {
		st.Proxies = map[string]stats.Bucket{}
		o["stats"] = st
	}
	if fu, ok := o["factoryUsage"].(factoryUsageTotals); ok {
		accounts := make([]factoryUsageAccount, len(fu.Accounts))
		for i, a := range fu.Accounts {
			a.Email = ""
			accounts[i] = a
		}
		fu.Accounts = accounts
		o["factoryUsage"] = fu
	}
	o["cacheRange"] = nil
}

type viewerView struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	Enabled   bool      `json:"enabled"`
	Pools     []string  `json:"pools"`
	Pages     []string  `json:"pages"`
	CreatedAt time.Time `json:"createdAt"`
}

func viewerViews(c *config.Config) []viewerView {
	out := make([]viewerView, 0, len(c.Viewers))
	for _, v := range c.Viewers {
		out = append(out, viewerView{ID: v.ID, Username: v.Username, Enabled: v.Enabled, Pools: v.Pools, Pages: v.Pages, CreatedAt: v.CreatedAt})
	}
	return out
}

func (s *Server) apiViewers(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Get()
	writeJSON(w, http.StatusOK, map[string]any{"viewers": viewerViews(c), "pools": config.ViewerPools(), "pages": config.ViewerPages})
}

type viewerInput struct {
	Username string   `json:"username"`
	Password string   `json:"password"`
	Enabled  *bool    `json:"enabled"`
	Pools    []string `json:"pools"`
	Pages    []string `json:"pages"`
}

func (in *viewerInput) read(r *http.Request, create bool) (hash string, err error) {
	if err := readBody(r, in); err != nil {
		return "", err
	}
	in.Username = strings.TrimSpace(in.Username)
	if !viewerNameRe.MatchString(in.Username) {
		return "", errors.New("用户名需为 2–64 位字母、数字或 _ . @ -")
	}
	if create || in.Password != "" {
		if hash, err = hashPassword(in.Password); err != nil {
			return "", errors.New("密码至少 8 位")
		}
	}
	return hash, nil
}

func (s *Server) apiCreateViewer(w http.ResponseWriter, r *http.Request) {
	var in viewerInput
	hash, err := in.read(r, true)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	v := config.Viewer{ID: "usr_" + randHex(8), Username: in.Username, PasswordHash: hash, Enabled: in.Enabled == nil || *in.Enabled, Pools: in.Pools, Pages: in.Pages, CreatedAt: time.Now().UTC()}
	c, err := s.cfg.Update(-1, func(c *config.Config) error {
		if strings.EqualFold(v.Username, c.Admin.EffectiveUsername()) {
			return errors.New("用户名与管理员账号冲突")
		}
		if _, dup := c.ViewerByName(v.Username); dup {
			return errors.New("用户名已存在")
		}
		c.Viewers = append(c.Viewers, v)
		return nil
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	got, _ := c.ViewerByID(v.ID)
	writeJSON(w, http.StatusOK, viewerViews(&config.Config{Viewers: []config.Viewer{got}})[0])
}

func (s *Server) apiUpdateViewer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in viewerInput
	hash, err := in.read(r, false)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	logout := false
	c, err := s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.Viewers {
			v := &c.Viewers[i]
			if v.ID != id {
				continue
			}
			if strings.EqualFold(in.Username, c.Admin.EffectiveUsername()) {
				return errors.New("用户名与管理员账号冲突")
			}
			if o, dup := c.ViewerByName(in.Username); dup && o.ID != id {
				return errors.New("用户名已存在")
			}
			v.Username, v.Pools, v.Pages = in.Username, in.Pools, in.Pages
			if in.Enabled != nil {
				logout = logout || (v.Enabled && !*in.Enabled)
				v.Enabled = *in.Enabled
			}
			if hash != "" {
				v.PasswordHash, logout = hash, true
			}
			return nil
		}
		return errViewerNotFound
	})
	if errors.Is(err, errViewerNotFound) {
		apiError(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		s.configError(w, err)
		return
	}
	if logout {
		s.admin.destroyUser(id)
	}
	got, _ := c.ViewerByID(id)
	writeJSON(w, http.StatusOK, viewerViews(&config.Config{Viewers: []config.Viewer{got}})[0])
}

var errViewerNotFound = errors.New("子账号不存在")

// viewerPassword lets a sub-account change its own password; its other
// sessions end, the current one is replaced.
func (s *Server) viewerPassword(w http.ResponseWriter, r *http.Request, v config.Viewer, old, next string) {
	if !checkPassword(v.PasswordHash, old) {
		ip, _ := requestIP(r)
		s.admin.fail(ip)
		apiError(w, http.StatusUnauthorized, errors.New("原密码错误"))
		return
	}
	hash, err := hashPassword(next)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	_, err = s.cfg.Update(-1, func(c *config.Config) error {
		for i := range c.Viewers {
			if c.Viewers[i].ID == v.ID {
				c.Viewers[i].PasswordHash = hash
				return nil
			}
		}
		return errViewerNotFound
	})
	if err != nil {
		s.configError(w, err)
		return
	}
	s.admin.destroyUser(v.ID)
	sess := s.admin.createFor(w, r, v.ID)
	writeJSON(w, http.StatusOK, map[string]any{"csrf": sess.csrf})
}

func (s *Server) apiDeleteViewer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, err := s.cfg.Update(-1, func(c *config.Config) error {
		for i, v := range c.Viewers {
			if v.ID == id {
				c.Viewers = append(c.Viewers[:i], c.Viewers[i+1:]...)
				return nil
			}
		}
		return errViewerNotFound
	})
	if errors.Is(err, errViewerNotFound) {
		apiError(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		s.configError(w, err)
		return
	}
	s.admin.destroyUser(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
