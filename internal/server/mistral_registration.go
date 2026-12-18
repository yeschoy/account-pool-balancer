package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/mistralcards"
	"account-pool-balancer/internal/mistralsignupstore"
)

// providerMistralVIP 与 config.ProviderMistralVIP 同值；用字面量是为了
// 让不支持 VIP 常量的旧分支也能编译。
const providerMistralVIP = "mistral-vip"

// mistralManager serializes registration attempts and keeps the store in sync.
// A single worker at a time keeps proxy sessions and mailbox polling predictable.
type mistralManager struct {
	srv   *Server
	store *mistralsignupstore.Store

	mu      sync.Mutex
	running map[string]context.CancelFunc
	seq     chan struct{} // capacity 1: one registration at a time

	// 协议开 Pro 串行化 + 单账号冷却，避免短时间连打 Stripe/Mistral。
	proMu   sync.Mutex
	proLast map[string]time.Time

	// 统一日志流（所有账号的注册/开 Pro 日志按发生顺序汇总）
	logMu   sync.Mutex
	logSeq  int64
	logs    []mistralLogEntry
	logPrev map[string][]string
}

type mistralLogEntry struct {
	Seq   int64  `json:"seq"`
	Time  string `json:"time"`
	ID    string `json:"id"`
	Email string `json:"email"`
	Line  string `json:"line"`
}

func (s *Server) registerMistral(mux *http.ServeMux, a func(string, http.HandlerFunc)) {
	// 懒初始化：store 需要 routingSecret，而它在 New() 后期才就绪
	a("GET /api/mistral/candidates", s.apiMistralCandidates)
	a("POST /api/mistral/candidates", s.apiMistralCandidateAdd)
	a("POST /api/mistral/candidates/bulk", s.apiMistralCandidateBulk)
	a("GET /api/mistral/candidates/{id}", s.apiMistralCandidateGet)
	a("DELETE /api/mistral/candidates/{id}", s.apiMistralCandidateDelete)
	a("POST /api/mistral/candidates/{id}/register", s.apiMistralCandidateRegister)
	a("POST /api/mistral/candidates/{id}/subscribe-pro", s.apiMistralCandidateSubscribePro)
	a("POST /api/mistral/candidates/{id}/proxy", s.apiMistralCandidateSetProxy)
	a("POST /api/mistral/candidates/{id}/import", s.apiMistralCandidateImport)
	a("POST /api/mistral/candidates/bulk-import", s.apiMistralCandidatesBulkImport)
	a("POST /api/mistral/candidates/{id}/card", s.apiMistralCandidateSetCard)
	a("POST /api/mistral/candidates/bulk-proxy", s.apiMistralCandidatesBulkProxy)
	a("POST /api/mistral/candidates/assign-proxy", s.apiMistralCandidatesAssignProxy)
	a("POST /api/mistral/candidates/bulk-unsubscribe", s.apiMistralCandidatesBulkUnsubscribe)
	a("POST /api/mistral/candidates/{id}/unimport", s.apiMistralCandidateUnimport)
	a("POST /api/mistral/candidates/{id}/refresh-plan", s.apiMistralCandidateRefreshPlan)
	a("POST /api/mistral/candidates/{id}/cancel", s.apiMistralCandidateCancel)
	a("GET /api/mistral/status", s.apiMistralStatus)
	a("GET /api/mistral/settings", s.apiMistralSettings)
	a("GET /api/mistral/cards", s.apiMistralCards)
	a("GET /api/mistral/logs", s.apiMistralLogs)
	a("PUT /api/mistral/settings", s.apiMistralSaveSettings)
	a("POST /api/mistral/settings/test", s.apiMistralTestProxy)
	a("POST /api/mistral/unbind", s.apiMistralUnbind)
	a("POST /api/mistral/refresh-plans", s.apiMistralRefreshPlans)
}

// mistralStore returns the lazily-opened encrypted store.
func (s *Server) mistralStore() (*mistralsignupstore.Store, error) {
	s.mistralMu.Lock()
	defer s.mistralMu.Unlock()
	if s.mistralStoreRef != nil {
		return s.mistralStoreRef, nil
	}
	path := filepath.Join(s.dataDir, "mistral-signup.json")
	st, err := mistralsignupstore.Open(path, s.secret)
	if err != nil {
		return nil, err
	}
	s.mistralStoreRef = st
	return st, nil
}

func (s *Server) mistralMgr() (*mistralManager, error) {
	// 注意：不能持有 mistralMu 时再调 mistralStore（同一把锁）
	st, err := s.mistralStore()
	if err != nil {
		return nil, err
	}
	s.mistralMu.Lock()
	defer s.mistralMu.Unlock()
	if s.mistralMgrRef != nil {
		return s.mistralMgrRef, nil
	}
	m := &mistralManager{srv: s, store: st, running: map[string]context.CancelFunc{}, seq: make(chan struct{}, 1), proLast: map[string]time.Time{}, logPrev: map[string][]string{}}
	s.mistralMgrRef = m
	return m, nil
}

// ---------------------------------------------------------------- handlers

func (s *Server) apiMistralCandidates(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// "queued" in the store only means not finished yet; whether a worker was
	// actually started for a row is known only here, and the page needs it to
	// offer "start" for a row nobody has started.
	m.mu.Lock()
	active := make([]string, 0, len(m.running))
	for id := range m.running {
		active = append(active, id)
	}
	m.mu.Unlock()
	sort.Strings(active)
	scope := r.URL.Query().Get("scope")
	rows := m.store.List()
	out := make([]mistralsignupstore.Candidate, 0, len(rows))
	for _, c := range rows {
		imported := strings.TrimSpace(c.ImportedAccountID) != ""
		switch scope {
		case "imported":
			if !imported {
				continue
			}
		case "all":
		default:
			if imported {
				continue
			}
		}
		out = append(out, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": out, "active": active})
}

func (s *Server) apiMistralCandidateAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email        string `json:"email"`
		MailboxURL   string `json:"mailbox_url"`
		Password     string `json:"password"`
		Region       string `json:"region"`
		ProxyURL     string `json:"proxy_url"`
		SkipRegister bool   `json:"skip_register"`
		ImportToPool bool   `json:"import_to_pool"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	body.Email = strings.TrimSpace(body.Email)
	body.MailboxURL = strings.TrimSpace(body.MailboxURL)
	if body.Email == "" || body.MailboxURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email and mailbox_url are required"})
		return
	}
	if body.Region == "" {
		body.Region = "CA"
	}

	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// ProxyIndex 按已有序号往后排：第 n 个账号取第 n % len 个代理，
	// 同一代理可被多个账号复用；重跑时沿用自己已绑定的代理。
	proxyIndex := len(m.store.List())
	for _, x := range m.store.List() {
		if x.ProxyIndex >= proxyIndex {
			proxyIndex = x.ProxyIndex + 1
		}
	}
	c, err := m.store.Add(mistralsignupstore.Candidate{
		Email:        body.Email,
		Password:     body.Password,
		MailboxURL:   body.MailboxURL,
		Region:       body.Region,
		ProxyURL:     body.ProxyURL,
		Status:       mistralsignupstore.Queued,
		ImportToPool: body.ImportToPool,
		ProxyIndex:   proxyIndex,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidate": c})
}

func (s *Server) apiMistralCandidateGet(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidate": c})
}

func (s *Server) apiMistralCandidateDelete(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := m.store.Delete(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiMistralStatus(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	m.mu.Lock()
	n := len(m.running)
	m.mu.Unlock()

	worker := mistralWorkerPath()
	_, statErr := os.Stat(worker)
	python := os.Getenv("MISTRAL_WORKER_PYTHON")
	if python == "" {
		python = "python3"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"running":      n,
		"worker_path":  worker,
		"worker_found": statErr == nil,
		"python":       python,
		"total":        len(m.store.List()),
	})
}

func (s *Server) apiMistralCandidateRegister(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	c, err := m.store.Get(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}

	var body struct {
		SkipRegister bool `json:"skip_register"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)

	// 已有同账号在跑则拒绝
	m.mu.Lock()
	if _, busy := m.running[id]; busy {
		m.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "already running"})
		return
	}
	ctx, cancel := context.WithTimeout(s.poolWorkContext("mistral"), 15*time.Minute)
	m.running[id] = cancel
	m.mu.Unlock()

	// 异步执行，前端轮询列表
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.running, id)
			m.mu.Unlock()
			cancel()
		}()

		// 串行闸门：一次只跑一个注册
		select {
		case m.seq <- struct{}{}:
			defer func() { <-m.seq }()
		case <-ctx.Done():
			return
		}

		_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
			x.Status = mistralsignupstore.Running
			x.Error = ""
			x.Detail = ""
			x.Log = ""
			return nil
		})

		res, runErr := m.srv.runMistralWorker(ctx, c, body.SkipRegister, c.ProxyIndex)
		if runErr != nil {
			_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
				x.Status = mistralsignupstore.Failed
				x.Error = runErr.Error()
				x.Detail = mistralErrDetail(res)
				if len(res.Session) > 0 {
					x.Session = res.Session
				}
				if res.Proxy != "" {
					x.ProxyURL = res.Proxy
				}
				return nil
			})
			return
		}

		_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
			if res.Password != "" {
				x.Password = res.Password
			}
			x.OrgUUID = res.OrgUUID
			x.WorkspaceID = res.WorkspaceUUID
			x.ExitIP = res.ExitIP
			x.Country = res.Country
			if len(res.Session) > 0 {
				x.Session = res.Session
			}
			if res.Proxy != "" {
				x.ProxyURL = res.Proxy
			}
			x.Keys = mistralsignupstore.Keys{
				API:     res.Keys["API"],
				Vibe:    res.Keys["Vibe"],
				Studio:  res.Keys["Studio"],
				VibeCLI: res.VibeCLIKey,
			}
			if res.OK {
				x.Status = mistralsignupstore.Ready
			} else {
				x.Status = mistralsignupstore.Failed
				x.Error = res.Error
			}
			return nil
		})

		// 勾选了「入池」就在注册成功后自动写入 Mistral 账号池
		if res.OK && c.ImportToPool {
			refreshed, err := m.store.Get(id)
			if err == nil {
				if acctID, impErr := m.srv.importMistralCandidate(refreshed); impErr == nil {
					_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
						x.ImportedAccountID = acctID
						x.ImportedPool = config.ProviderMistral
						return nil
					})
				} else {
					_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
						x.Detail = "入池失败：" + impErr.Error()
						return nil
					})
				}
			}
		}
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "id": id})
}

func (s *Server) apiMistralCandidateCancel(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	m.mu.Lock()
	cancel, ok := m.running[id]
	m.mu.Unlock()
	if ok {
		cancel()
	}
	_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
		// A started row still waiting behind the serial gate is "queued".
		if x.Status == mistralsignupstore.Running || (ok && x.Status == mistralsignupstore.Queued) {
			x.Status = mistralsignupstore.Cancelled
		}
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- worker

type mistralWorkerResult struct {
	OK            bool              `json:"ok"`
	Email         string            `json:"email"`
	Password      string            `json:"password"`
	OrgUUID       string            `json:"org_uuid"`
	WorkspaceUUID string            `json:"workspace_uuid"`
	Keys          map[string]string `json:"keys"`
	VibeCLIKey    string            `json:"vibe_cli_key"`
	ExitIP        string            `json:"exit_ip"`
	Country       string            `json:"country"`
	Status        string            `json:"status"`
	Error         string            `json:"error"`
	// captcharun 过盾次数（0 表示本次没触发 Cloudflare challenge）。
	CFSolved int `json:"cf_solved,omitempty"`
	// 本次注册实际使用的代理 URL，用于账号-IP 绑定。
	Proxy string `json:"proxy,omitempty"`
	// 浏览器 storage_state（cookies），用于统一解绑支付方式。
	Session json.RawMessage `json:"session,omitempty"`
	// 分配到的银行卡（脱敏）。当前不参与注册，供订阅步骤关联使用。
	CardMasked string `json:"card_masked,omitempty"`
	CardExpiry string `json:"card_expiry,omitempty"`
}

func mistralWorkerPath() string {
	if p := os.Getenv("MISTRAL_WORKER"); p != "" {
		return p
	}
	for _, cand := range []string{
		filepath.Join("tools", "mistral", "worker.py"),
		"/usr/local/share/mistral-signup/worker.py",
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return filepath.Join("tools", "mistral", "worker.py")
}

func mistralPythonPath() string {
	if p := os.Getenv("MISTRAL_WORKER_PYTHON"); p != "" {
		return p
	}
	return "python3"
}

func (s *Server) runMistralWorker(ctx context.Context, c mistralsignupstore.Candidate, skipRegister bool, proxyIndex int) (mistralWorkerResult, error) {
	ctx, cancel := s.poolJobContext(ctx, "mistral")
	defer cancel()
	if ctx.Err() != nil {
		return mistralWorkerResult{}, errors.New("Mistral pool disabled")
	}
	var out mistralWorkerResult

	used := s.usedExitIPs()
	if c.ExitIP != "" {
		out := used[:0]
		for _, ip := range used {
			if ip != c.ExitIP {
				out = append(out, ip)
			}
		}
		used = out
	}
	payload := map[string]any{
		"email":         c.Email,
		"mailbox_url":   c.MailboxURL,
		"password":      c.Password,
		"region":        c.Region,
		"skip_register": skipRegister,
		"proxy_index":   proxyIndex,
		"used_exit_ips": used,
	}
	if c.ProxyURL != "" {
		payload["proxy"] = c.ProxyURL
	}
	input, err := json.Marshal(payload)
	if err != nil {
		return out, err
	}

	cfg := s.cfg.Get().MistralSignup

	python := mistralPythonPath()
	if cfg.WorkerPython != "" {
		python = cfg.WorkerPython
	}
	worker := mistralWorkerPath()
	if cfg.WorkerPath != "" {
		worker = cfg.WorkerPath
	}

	cmd := exec.CommandContext(ctx, python, worker)
	setupMistralCmd(cmd)
	cmd.Stdin = bytes.NewReader(input)
	// 把界面里配置的代理注入 worker 环境
	env := os.Environ()
	var stdout, stderr bytes.Buffer
	// 代理列表：一行一个完整 URL
	if urls := cfg.AllProxies(); len(urls) > 0 {
		env = append(env, "MISTRAL_PROXY_URLS="+strings.Join(urls, "\n"))
	}
	// 银行卡列表：一行一张，格式 卡号----有效期----CVV
	// 只注入解析通过的行，避免把明显的脏数据带进 worker。
	if cards := cfg.AllCards(); len(cards) > 0 {
		if parsed, errs := mistralcards.ParseLines(cards); len(parsed) > 0 {
			lines := make([]string, 0, len(parsed))
			for _, c := range parsed {
				lines = append(lines, fmt.Sprintf("%s----%s----%s",
					c.Number, c.Expiry(), c.CVV))
			}
			env = append(env, "MISTRAL_CARDS="+strings.Join(lines, "\n"))
			if len(errs) > 0 {
				// 只记条数，不记明文
				fmt.Fprintf(&stderr, "mistral: %d card line(s) skipped (invalid)\n", len(errs))
			}
		}
	}
	if cfg.MailboxProxy != "" {
		env = append(env, "MIDA_PROXY="+cfg.MailboxProxy)
	}
	if token := strings.TrimSpace(cfg.CaptchaToken); token != "" {
		env = append(env, "CAPTCHA_TOKEN="+token)
		// 兼容旧 worker：只认 CAPTCHARUN_TOKEN 的版本仍能读到
		env = append(env, "CAPTCHARUN_TOKEN="+token)
	}
	if p := strings.TrimSpace(cfg.CaptchaProvider); p != "" {
		env = append(env, "CAPTCHA_PROVIDER="+p)
	}
	cmd.Env = env
	cmd.Stdout = &stdout

	// stderr 是 worker 的进度日志：一边原样收集（错误详情用），
	// 一边按行节流写进 candidate.Log，界面轮询 candidates 就能看到进度。
	lw := &mistralLogWriter{
		onFlush: func(snapshot string) {
			s.updateMistralLog(c.ID, snapshot)
		},
	}
	cmd.Stderr = io.MultiWriter(&stderr, lw)

	runErr := cmd.Run()
	lw.Flush()
	parsed, perr := parseMistralWorkerOutput(stdout.Bytes())
	if runErr != nil {
		// worker 可能已经把有意义的 JSON 写到 stdout
		if perr == nil {
			out = parsed
			if out.Error == "" {
				out.Error = runErr.Error()
			}
			out.Status = "failed"
			return out, fmt.Errorf("%s", out.Error)
		}
		detail := strings.TrimSpace(strings.Join([]string{runErr.Error(), tailLines(stderr.String(), 20), tailLines(stdout.String(), 10)}, "\n"))
		return out, errors.New("mistral worker failed: " + redactSecrets(s.cfg.Get(), detail))
	}

	if perr != nil {
		return out, fmt.Errorf("worker returned no JSON result (stderr: %s; stdout: %s)", tailLines(stderr.String(), 5), redactSecrets(s.cfg.Get(), tailLines(stdout.String(), 5)))
	}
	out = parsed
	if !out.OK {
		if out.Error == "" {
			out.Error = "registration failed"
		}
		return out, errors.New(out.Error)
	}
	return out, nil
}

// mistralLogWriter 按行收集 worker stderr，节流回调完整日志快照。
type mistralLogWriter struct {
	mu      sync.Mutex
	partial strings.Builder
	lines   []string
	last    time.Time
	onFlush func(string)
}

func (w *mistralLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.partial.Write(p)
	for {
		s := w.partial.String()
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(s[:i], "\r")
		w.partial.Reset()
		w.partial.WriteString(s[i+1:])
		w.lines = append(w.lines,
			time.Now().Format("15:04:05")+" "+line)
		if len(w.lines) > 120 {
			w.lines = w.lines[len(w.lines)-120:]
		}
	}
	snapshot := strings.Join(w.lines, "\n")
	flush := time.Since(w.last) >= 900*time.Millisecond
	if flush {
		w.last = time.Now()
	}
	w.mu.Unlock()
	if flush && w.onFlush != nil {
		w.onFlush(snapshot)
	}
	return len(p), nil
}

func (w *mistralLogWriter) Flush() {
	w.mu.Lock()
	snapshot := strings.Join(w.lines, "\n")
	w.mu.Unlock()
	if w.onFlush != nil {
		w.onFlush(snapshot)
	}
}

// updateMistralLog 把 worker 日志快照写入候选，供界面轮询展示。
func (s *Server) updateMistralLog(id, log string) {
	if id == "" {
		return
	}
	m, err := s.mistralMgr()
	if err != nil {
		return
	}
	email := ""
	if c, gerr := m.store.Get(id); gerr == nil {
		email = c.Email
	}
	_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
		x.Log = log
		return nil
	})
	s.appendMistralLogFeed(id, email, log)
}

// appendMistralLogFeed 把某个账号日志快照中新增的行追加到全局统一日志流。
func (s *Server) appendMistralLogFeed(id, email, snapshot string) {
	m, err := s.mistralMgr()
	if err != nil || id == "" {
		return
	}
	text := strings.TrimRight(snapshot, "\n")
	var lines []string
	if text != "" {
		lines = strings.Split(text, "\n")
	}
	m.logMu.Lock()
	defer m.logMu.Unlock()
	prev := m.logPrev[id]
	start := 0
	if len(prev) > 0 && len(lines) >= len(prev) {
		prefix := true
		for i := range prev {
			if prev[i] != lines[i] {
				prefix = false
				break
			}
		}
		if prefix {
			start = len(prev)
		}
	}
	for _, ln := range lines[start:] {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		m.logSeq++
		m.logs = append(m.logs, mistralLogEntry{
			Seq: m.logSeq, Time: time.Now().Format("15:04:05"),
			ID: id, Email: email, Line: ln,
		})
	}
	if len(m.logs) > 2000 {
		m.logs = m.logs[len(m.logs)-2000:]
	}
	m.logPrev[id] = append([]string(nil), lines...)
}

func (s *Server) apiMistralLogs(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	m.logMu.Lock()
	out := make([]mistralLogEntry, 0, len(m.logs))
	for _, e := range m.logs {
		if e.Seq > after {
			out = append(out, e)
		}
	}
	last := m.logSeq
	m.logMu.Unlock()
	if len(out) > 500 {
		out = out[len(out)-500:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out, "last_seq": last})
}

// usedExitIPs 返回 24 小时内已经用过的出口 IP。
//
// 一 IP 一号：worker 会跳过这些 IP 对应的代理，避免同一个住宅 IP
// 在几十分钟内连续注册多个账号（旧实现是 by_index(n) = n % len，
// 10 个代理 40 个号 => 每个 IP 4 个号，IP 信誉直接打穿）。
func (s *Server) usedExitIPs() []string {
	st, err := s.mistralStore()
	if err != nil {
		return nil
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	seen := map[string]bool{}
	var out []string
	for _, c := range st.List() {
		if c.ExitIP == "" || seen[c.ExitIP] {
			continue
		}
		switch c.Status {
		case mistralsignupstore.Ready, mistralsignupstore.Registered, mistralsignupstore.Running:
		default:
			continue
		}
		if c.UpdatedAt.Before(cutoff) {
			continue
		}
		seen[c.ExitIP] = true
		out = append(out, c.ExitIP)
	}
	return out
}

func mistralErrDetail(r mistralWorkerResult) string {
	if r.Error != "" {
		return r.Error
	}
	return ""
}

// parseMistralWorkerOutput reads the worker's result: the last stdout line
// that is a JSON object. Libraries the worker calls print progress to stdout,
// so the whole stream is not guaranteed to be one JSON document.
func parseMistralWorkerOutput(stdout []byte) (mistralWorkerResult, error) {
	var out mistralWorkerResult
	lines := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if err := json.Unmarshal([]byte(line), &out); err == nil {
			return out, nil
		}
	}
	return out, errors.New("no JSON result line")
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------- 选卡

func (s *Server) apiMistralCards(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get().MistralSignup
	parsed, _ := mistralcards.ParseLines(cfg.AllCards())
	out := make([]map[string]any, 0, len(parsed))
	for i, c := range parsed {
		masked := c.Number
		if len(masked) > 4 {
			masked = masked[len(masked)-4:]
		}
		out = append(out, map[string]any{"index": i, "masked": masked})
	}
	writeJSON(w, http.StatusOK, map[string]any{"cards": out})
}

// apiMistralCandidateSetCard 只给尚未订阅 Pro 的账号预选/更换要用的卡；
// 已订阅 Pro 的账号卡已绑定，不能通过这里改。
func (s *Server) apiMistralCandidateSetCard(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		CardIndex int `json:"card_index"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	cfg := s.cfg.Get().MistralSignup
	parsed, _ := mistralcards.ParseLines(cfg.AllCards())
	if body.CardIndex < 0 || body.CardIndex >= len(parsed) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "卡序号无效"})
		return
	}
	m.proMu.Lock()
	defer m.proMu.Unlock()
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if strings.EqualFold(strings.TrimSpace(c.Plan), "Pro") {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "该账号已绑定银行卡，不能修改"})
		return
	}
	masked := parsed[body.CardIndex].Number
	if len(masked) > 4 {
		masked = masked[len(masked)-4:]
	}
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.CardIndex = body.CardIndex
		x.CardMasked = masked
		x.CardAssigned = false
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "card_index": body.CardIndex, "card_masked": masked})
}

// apiMistralCandidatesBulkProxy 批量设置已入池账号的“大模型 API 调用”代理。
// 注册/绑卡/订阅用的 proxy_url 在候选记录上，和号池账号的 ProxyURL 相互独立。
func (s *Server) apiMistralCandidatesBulkProxy(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		IDs      []string `json:"ids"`
		ProxyURL string   `json:"proxy_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	proxy := strings.TrimSpace(body.ProxyURL)
	if proxy != "" && !strings.Contains(proxy, "://") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "代理 URL 格式不正确"})
		return
	}
	updated := 0
	failures := make([]map[string]string, 0)
	for _, id := range body.IDs {
		c, gerr := m.store.Get(id)
		if gerr != nil {
			failures = append(failures, map[string]string{"id": id, "error": gerr.Error()})
			continue
		}
		if strings.TrimSpace(c.ImportedAccountID) == "" {
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": "该候选尚未入池"})
			continue
		}
		found := false
		idSet := map[string]bool{}
		for _, id := range strings.Split(c.ImportedAccountID, ",") {
			if id = strings.TrimSpace(id); id != "" {
				idSet[id] = true
			}
		}
		_, uerr := s.cfg.Update(-1, func(cfg *config.Config) error {
			for i := range cfg.Accounts {
				if idSet[cfg.Accounts[i].ID] {
					cfg.Accounts[i].ProxyURL = proxy
					found = true
				}
			}
			if !found {
				return errors.New("号池里找不到对应账号")
			}
			return nil
		})
		if uerr != nil || !found {
			msg := "号池里找不到对应账号"
			if uerr != nil {
				msg = uerr.Error()
			}
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": msg})
			continue
		}
		updated++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "updated": updated, "failed": len(failures), "failures": failures})
}

// apiMistralCandidatesAssignProxy 按 ids 顺序轮询分配 API 调用代理，
// 代理数量不足时从头复用（每个代理可重复分配）。
func (s *Server) apiMistralCandidatesAssignProxy(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		IDs     []string `json:"ids"`
		Proxies []string `json:"proxies"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	proxies := make([]string, 0, len(body.Proxies))
	for _, px := range body.Proxies {
		px = strings.TrimSpace(px)
		if px == "" {
			continue
		}
		if !strings.Contains(px, "://") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "代理 URL 格式不正确: " + px})
			return
		}
		proxies = append(proxies, px)
	}
	updated := 0
	failures := make([]map[string]string, 0)
	i := 0
	for _, id := range body.IDs {
		c, gerr := m.store.Get(id)
		if gerr != nil {
			failures = append(failures, map[string]string{"id": id, "error": gerr.Error()})
			continue
		}
		if strings.TrimSpace(c.ImportedAccountID) == "" {
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": "该候选尚未入池"})
			continue
		}
		proxy := ""
		if len(proxies) > 0 {
			proxy = proxies[i%len(proxies)]
			i++
		}
		found := false
		idSet := map[string]bool{}
		for _, id := range strings.Split(c.ImportedAccountID, ",") {
			if id = strings.TrimSpace(id); id != "" {
				idSet[id] = true
			}
		}
		_, uerr := s.cfg.Update(-1, func(cfg *config.Config) error {
			for j := range cfg.Accounts {
				if idSet[cfg.Accounts[j].ID] {
					cfg.Accounts[j].ProxyURL = proxy
					found = true
				}
			}
			if !found {
				return errors.New("号池里找不到对应账号")
			}
			return nil
		})
		if uerr != nil || !found {
			msg := "号池里找不到对应账号"
			if uerr != nil {
				msg = uerr.Error()
			}
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": msg})
			continue
		}
		updated++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "updated": updated, "failed": len(failures),
		"proxies": len(proxies), "failures": failures})
}

// ---------------------------------------------------------------- 批量取消订阅

type mistralUnsubResult struct {
	OK       bool `json:"ok"`
	Accounts int  `json:"accounts"`
	Results  []struct {
		ID     string `json:"id"`
		Email  string `json:"email"`
		OK     bool   `json:"ok"`
		Status string `json:"status"`
		Error  string `json:"error"`
	} `json:"results"`
}

func mistralUnsubscribePath() string {
	if p := os.Getenv("MISTRAL_UNSUBSCRIBE"); p != "" {
		return p
	}
	for _, cand := range []string{
		filepath.Join("tools", "mistral", "unsubscribe.py"),
		"/usr/local/share/mistral-signup/unsubscribe.py",
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return filepath.Join("tools", "mistral", "unsubscribe.py")
}

// apiMistralCandidatesBulkUnsubscribe 只对已入池账号取消 Pro 订阅。
func (s *Server) apiMistralCandidatesBulkUnsubscribe(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	items := make([]map[string]any, 0)
	failures := make([]map[string]string, 0)
	for _, id := range body.IDs {
		c, gerr := m.store.Get(id)
		if gerr != nil {
			failures = append(failures, map[string]string{"id": id, "error": gerr.Error()})
			continue
		}
		if strings.TrimSpace(c.ImportedAccountID) == "" {
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": "仅已入池账号可以取消订阅"})
			continue
		}
		if len(c.Session) == 0 {
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": "缺少登录会话"})
			continue
		}
		items = append(items, map[string]any{
			"id": c.ID, "email": c.Email, "proxy": c.ProxyURL, "session": c.Session,
		})
	}
	succeeded := 0
	if len(items) > 0 {
		payload, _ := json.Marshal(map[string]any{"accounts": items})
		cfg := s.cfg.Get().MistralSignup
		python := mistralPythonPath()
		if cfg.WorkerPython != "" {
			python = cfg.WorkerPython
		}
		ctx, cancel := context.WithTimeout(s.poolWorkContext("mistral"), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, python, mistralUnsubscribePath())
		setupMistralCmd(cmd)
		cmd.Stdin = bytes.NewReader(payload)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		var res mistralUnsubResult
		if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); jerr != nil {
			detail := tailLines(stderr.String(), 12)
			if detail == "" && runErr != nil {
				detail = runErr.Error()
			}
			writeJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "取消订阅失败: " + detail})
			return
		}
		now := time.Now()
		for _, item := range res.Results {
			if item.OK {
				succeeded++
				_, _ = m.store.Update(item.ID, func(x *mistralsignupstore.Candidate) error {
					x.Plan = "Free"
					x.PlanStatus = ""
					x.PlanRenew = ""
					x.PlanCheckedAt = now
					return nil
				})
			} else {
				failures = append(failures, map[string]string{
					"id": item.ID, "email": item.Email, "error": item.Error})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "succeeded": succeeded, "failed": len(failures), "failures": failures})
}

// ---------------------------------------------------------------- 批量入池

func (s *Server) apiMistralCandidatesBulkImport(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		IDs  []string `json:"ids"`
		Pool string   `json:"pool"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	providers, poolLabel := mistralImportProviders(body.Pool)
	imported, skipped := 0, 0
	failures := make([]map[string]string, 0)
	for _, id := range body.IDs {
		c, gerr := m.store.Get(id)
		if gerr != nil {
			failures = append(failures, map[string]string{"id": id, "error": gerr.Error()})
			continue
		}
		if strings.TrimSpace(c.ImportedAccountID) != "" {
			skipped++
			continue
		}
		ids := make([]string, 0, 4)
		failed := ""
		for _, provider := range providers {
			acctID, ierr := s.importMistralCandidatePool(c, provider)
			if ierr != nil {
				failed = ierr.Error()
				break
			}
			ids = append(ids, acctID)
		}
		if failed != "" {
			failures = append(failures, map[string]string{
				"id": id, "email": c.Email, "error": failed})
			continue
		}
		joined := strings.Join(ids, ",")
		_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
			x.ImportedAccountID = joined
			x.ImportedPool = poolLabel
			return nil
		})
		imported++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "imported": imported, "skipped": skipped,
		"failed": len(failures), "failures": failures, "pool": poolLabel,
	})
}

// mistralImportProviders 解析 pool 参数：both = 普通池 + VIP 池。
func mistralImportProviders(pool string) ([]string, string) {
	switch strings.ToLower(strings.TrimSpace(pool)) {
	case "both", "all", "dual":
		return []string{config.ProviderMistral, providerMistralVIP}, "both"
	case "vip", providerMistralVIP:
		return []string{providerMistralVIP}, providerMistralVIP
	default:
		return []string{config.ProviderMistral}, config.ProviderMistral
	}
}

// ---------------------------------------------------------------- 入池 / 回退

func (s *Server) apiMistralCandidateImport(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(c.ImportedAccountID) != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true,
			"account_id": c.ImportedAccountID, "pool": c.ImportedPool})
		return
	}
	var body struct {
		Pool string `json:"pool"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	providers, poolLabel := mistralImportProviders(body.Pool)
	ids := make([]string, 0, 4)
	for _, provider := range providers {
		acctID, ierr := s.importMistralCandidatePool(c, provider)
		if ierr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": ierr.Error()})
			return
		}
		ids = append(ids, acctID)
	}
	acctID := strings.Join(ids, ",")
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.ImportedAccountID = acctID
		x.ImportedPool = poolLabel
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true,
		"account_id": acctID, "pool": poolLabel})
}

func (s *Server) apiMistralCandidateUnimport(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	acctID := strings.TrimSpace(c.ImportedAccountID)
	if acctID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "该候选未入池"})
		return
	}
	remove := map[string]bool{}
	for _, id := range strings.Split(acctID, ",") {
		if id = strings.TrimSpace(id); id != "" {
			remove[id] = true
		}
	}
	_, cfgErr := s.cfg.Update(-1, func(cfg *config.Config) error {
		out := cfg.Accounts[:0]
		for _, a := range cfg.Accounts {
			if remove[a.ID] {
				continue
			}
			out = append(out, a)
		}
		cfg.Accounts = out
		return nil
	})
	if cfgErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": cfgErr.Error()})
		return
	}
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.ImportedAccountID = ""
		x.ImportedPool = ""
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- 单账号刷新套餐

func (s *Server) apiMistralCandidateRefreshPlan(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if len(c.Session) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "该候选没有会话，无法刷新套餐"})
		return
	}
	payload, _ := json.Marshal(map[string]any{"accounts": []map[string]any{{
		"id": c.ID, "email": c.Email, "proxy": c.ProxyURL, "session": c.Session,
	}}})
	cfg := s.cfg.Get().MistralSignup
	python := mistralPythonPath()
	if cfg.WorkerPython != "" {
		python = cfg.WorkerPython
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, mistralRefreshPlanPath())
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil && stdout.Len() == 0 {
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "刷新套餐失败: " + tailLines(stderr.String(), 10)})
		return
	}
	var res mistralPlanResult
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); jerr != nil {
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "刷新套餐失败: " + tailLines(stderr.String(), 10)})
		return
	}
	if len(res.Results) == 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "刷新套餐无返回"})
		return
	}
	item := res.Results[0]
	if item.Error != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": item.Error})
		return
	}
	now := time.Now()
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.Plan = item.Plan
		x.PlanStatus = item.Status
		x.PlanRenew = item.Renew
		x.PlanCheckedAt = now
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plan": item.Plan,
		"status": item.Status, "renew": item.Renew})
}

// ---------------------------------------------------------------- 账号-IP 绑定

// apiMistralCandidateSetProxy 手动更换账号绑定的代理。
func (s *Server) apiMistralCandidateSetProxy(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	proxy := strings.TrimSpace(body.ProxyURL)
	cfg := s.cfg.Get().MistralSignup
	if proxy == "" {
		all := cfg.AllProxies()
		if len(all) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未配置代理池"})
			return
		}
		next := c.ProxyIndex + 1
		proxy = cfg.PickProxyByIndex(next)
		c.ProxyIndex = next
	} else if !strings.Contains(proxy, "://") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "代理 URL 格式不正确"})
		return
	}
	var out mistralsignupstore.Candidate
	_, err = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.ProxyURL = proxy
		x.ProxyIndex = c.ProxyIndex
		x.ExitIP = ""
		out = *x
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "candidate": out})
}

// setupMistralCmd 让 Python/Chrome 处在独立进程组里；ctx 取消或超时时
// 直接杀整个进程组，避免只杀 Python 而留下 Chrome/Playwright/Xvfb 孤儿进程。
func setupMistralCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second
}

// ---------------------------------------------------------------- Pro 订阅

type mistralProResult struct {
	OK           bool            `json:"ok"`
	Email        string          `json:"email"`
	Status       string          `json:"status"`
	Last4        string          `json:"last4"`
	VibeCLIKey   string          `json:"vibe_cli_key,omitempty"`
	Subscription json.RawMessage `json:"subscription,omitempty"`
	Error        string          `json:"error"`
}

// apiMistralCandidateSubscribePro 用候选的账号+配置里的卡绑卡并订阅 Pro。
// 这是真实扣费操作；请求体 dry_run=true 时只填卡不点 Subscribe。
func (s *Server) apiMistralCandidateSubscribePro(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	c, err := m.store.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	// 核心操作频率控制：同一账号 45 秒内只允许发起一次开 Pro
	m.proMu.Lock()
	defer m.proMu.Unlock()
	if last, ok := m.proLast[c.ID]; ok && time.Since(last) < 45*time.Second {
		rem := int(math.Ceil((45*time.Second - time.Since(last)).Seconds()))
		if rem < 1 {
			rem = 1
		}
		writeJSON(w, http.StatusTooManyRequests,
			map[string]string{"error": fmt.Sprintf("操作过于频繁，请 %d 秒后再试", rem)})
		return
	}
	var body struct {
		DryRun bool `json:"dry_run"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)

	cfg := s.cfg.Get().MistralSignup
	cards := cfg.AllCards()
	if len(cards) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未配置银行卡"})
		return
	}
	// 一张卡最多绑 3 个账号：优先复用已经分配给本候选的卡，
	// 否则找第一张未满 3 个账号的卡。
	// 配额按卡号后四位统计，避免调整卡列表顺序/替换卡后旧账号占用新卡名额
	maskOf := make([]string, len(cards))
	for i, line := range cards {
		if mc, perr := mistralcards.ParseLine(line); perr == nil {
			msk := mc.Number
			if len(msk) > 4 {
				msk = msk[len(msk)-4:]
			}
			maskOf[i] = msk
		}
	}
	used := map[string]int{}
	for _, x := range m.store.List() {
		if !x.CardAssigned || x.ID == c.ID {
			continue
		}
		key := strings.TrimSpace(x.CardMasked)
		if key == "" && x.CardIndex >= 0 && x.CardIndex < len(maskOf) {
			key = maskOf[x.CardIndex]
		}
		used[key]++
	}
	cardIdx := -1
	// 优先使用该账号预选/已分配的卡
	if c.CardIndex >= 0 && c.CardIndex < len(cards) &&
		maskOf[c.CardIndex] != "" && used[maskOf[c.CardIndex]] < 3 {
		cardIdx = c.CardIndex
	} else {
		for i := range cards {
			if maskOf[i] != "" && used[maskOf[i]] < 3 {
				cardIdx = i
				break
			}
		}
	}
	if cardIdx < 0 {
		writeJSON(w, http.StatusConflict,
			map[string]string{"error": "所有银行卡都已绑满 3 个账号，请先在设置里加新卡"})
		return
	}
	card := cards[cardIdx]
	masked := ""
	if mc, perr := mistralcards.ParseLine(card); perr == nil {
		masked = mc.Number
		if len(masked) > 4 {
			masked = masked[len(masked)-4:]
		}
		card = fmt.Sprintf("%s----%s----%s", mc.Number, mc.Expiry(), mc.CVV)
	}
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.CardAssigned = true
		x.CardIndex = cardIdx
		if masked != "" {
			x.CardMasked = masked
		}
		return nil
	})
	m.proLast[c.ID] = time.Now()
	proxy := strings.TrimSpace(c.ProxyURL)
	if proxy == "" {
		proxy = cfg.PickProxyByIndex(c.ProxyIndex)
	}
	job := map[string]any{
		"email": c.Email, "password": c.Password, "card_line": card,
		"proxy": proxy, "dry_run": body.DryRun, "session": c.Session,
	}
	payload, _ := json.Marshal(job)
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.Detail = "Pro 订阅中…"
		x.Log = ""
		return nil
	})
	python := mistralPythonPath()
	if cfg.WorkerPython != "" {
		python = cfg.WorkerPython
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, mistralSubscribeProPath())
	env := os.Environ()
	if cfg.CaptchaToken != "" {
		env = append(env, "CAPTCHARUN_TOKEN="+cfg.CaptchaToken,
			"CAPTCHA_TOKEN="+cfg.CaptchaToken)
	}
	if cfg.TwoCaptchaToken != "" {
		env = append(env, "TWOCAPTCHA_TOKEN="+cfg.TwoCaptchaToken)
	}
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	lw := &mistralLogWriter{onFlush: func(snapshot string) {
		s.updateMistralLog(c.ID, snapshot)
	}}
	cmd.Stderr = io.MultiWriter(&stderr, lw)
	runErr := cmd.Run()
	lw.Flush()

	var res mistralProResult
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); jerr != nil {
		detail := tailLines(stderr.String(), 15)
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		msg := "Pro 订阅失败：" + detail
		if len(msg) > 300 {
			msg = msg[:300]
		}
		_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
			x.Detail = msg
			return nil
		})
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": msg})
		return
	}
	detail := fmt.Sprintf("Pro 订阅：%s（卡 ****%s）", res.Status, res.Last4)
	if res.Error != "" {
		detail += "；" + res.Error
	}
	_, _ = m.store.Update(c.ID, func(x *mistralsignupstore.Candidate) error {
		x.Detail = detail
		if res.VibeCLIKey != "" {
			x.Keys.VibeCLI = res.VibeCLIKey
		}
		return nil
	})
	writeJSON(w, http.StatusOK, res)
}

func mistralSubscribeProPath() string {
	if p := os.Getenv("MISTRAL_SUBSCRIBE_PRO"); p != "" {
		return p
	}
	for _, cand := range []string{
		filepath.Join("tools", "mistral", "subscribe_pro.py"),
		"/usr/local/share/mistral-signup/subscribe_pro.py",
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return filepath.Join("tools", "mistral", "subscribe_pro.py")
}

// ---------------------------------------------------------------- 刷新套餐

type mistralPlanResult struct {
	OK       bool `json:"ok"`
	Accounts int  `json:"accounts"`
	Results  []struct {
		ID             string `json:"id"`
		Email          string `json:"email"`
		Plan           string `json:"plan"`
		Status         string `json:"status"`
		Renew          string `json:"renew"`
		IsBillingSetup bool   `json:"is_billing_setup"`
		IsPaymentSetup bool   `json:"is_payment_setup"`
		Error          string `json:"error"`
	} `json:"results"`
}

func mistralRefreshPlanPath() string {
	if p := os.Getenv("MISTRAL_REFRESH_PLAN"); p != "" {
		return p
	}
	for _, cand := range []string{
		filepath.Join("tools", "mistral", "refresh_plan.py"),
		"/usr/local/share/mistral-signup/refresh_plan.py",
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return filepath.Join("tools", "mistral", "refresh_plan.py")
}

// apiMistralRefreshPlans 用已保存会话批量刷新订阅套餐。
func (s *Server) apiMistralRefreshPlans(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rows := m.store.List()
	items := make([]map[string]any, 0, len(rows))
	for _, c := range rows {
		if len(c.Session) == 0 {
			continue
		}
		items = append(items, map[string]any{
			"id": c.ID, "email": c.Email, "proxy": c.ProxyURL, "session": c.Session,
		})
	}
	if len(items) == 0 {
		writeJSON(w, http.StatusOK, mistralPlanResult{OK: true})
		return
	}
	payload, _ := json.Marshal(map[string]any{"accounts": items})
	cfg := s.cfg.Get().MistralSignup
	python := mistralPythonPath()
	if cfg.WorkerPython != "" {
		python = cfg.WorkerPython
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, mistralRefreshPlanPath())
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	var res mistralPlanResult
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); jerr != nil {
		detail := tailLines(stderr.String(), 12)
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "刷新套餐失败: " + detail})
		return
	}
	now := time.Now()
	for _, item := range res.Results {
		id := item.ID
		_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
			if item.Error == "" {
				x.Plan = item.Plan
				x.PlanStatus = item.Status
				x.PlanRenew = item.Renew
				x.PlanCheckedAt = now
			}
			return nil
		})
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------- unbind

type mistralUnbindItem struct {
	ID      string          `json:"id"`
	Email   string          `json:"email"`
	Proxy   string          `json:"proxy,omitempty"`
	Session json.RawMessage `json:"session"`
}

type mistralUnbindResult struct {
	OK       bool `json:"ok"`
	Accounts int  `json:"accounts"`
	Removed  int  `json:"removed"`
	Results  []struct {
		ID             string `json:"id"`
		Email          string `json:"email"`
		Removed        int    `json:"removed"`
		Remaining      int    `json:"remaining"`
		IsPaymentSetup bool   `json:"is_payment_setup"`
		Error          string `json:"error"`
	} `json:"results"`
}

func mistralUnbindPath() string {
	if p := os.Getenv("MISTRAL_UNBIND"); p != "" {
		return p
	}
	for _, cand := range []string{
		filepath.Join("tools", "mistral", "unbind.py"),
		"/usr/local/share/mistral-signup/unbind.py",
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return filepath.Join("tools", "mistral", "unbind.py")
}

// apiMistralUnbind 用已保存的会话批量删除支付方式。
func (s *Server) apiMistralUnbind(w http.ResponseWriter, r *http.Request) {
	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rows := m.store.List()
	items := make([]mistralUnbindItem, 0, len(rows))
	for _, c := range rows {
		if len(c.Session) == 0 {
			continue
		}
		items = append(items, mistralUnbindItem{
			ID: c.ID, Email: c.Email, Proxy: c.ProxyURL, Session: c.Session,
		})
	}
	if len(items) == 0 {
		writeJSON(w, http.StatusOK, mistralUnbindResult{OK: true})
		return
	}
	payload, err := json.Marshal(map[string]any{"accounts": items})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	cfg := s.cfg.Get().MistralSignup
	python := mistralPythonPath()
	if cfg.WorkerPython != "" {
		python = cfg.WorkerPython
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, mistralUnbindPath())
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	var res mistralUnbindResult
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); jerr != nil {
		detail := tailLines(stderr.String(), 12)
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "unbind failed: " + detail})
		return
	}
	for _, item := range res.Results {
		detail := fmt.Sprintf("解绑支付方式：删除 %d，剩余 %d", item.Removed, item.Remaining)
		if item.Error != "" {
			detail += "；" + item.Error
		}
		id := item.ID
		_, _ = m.store.Update(id, func(x *mistralsignupstore.Candidate) error {
			x.Detail = detail
			return nil
		})
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------- settings

// apiMistralSettings returns the signup runner settings. ProxyPassword is
// returned verbatim so the dashboard can round-trip edits; the endpoint is
// admin-only and same-origin.
func (s *Server) apiMistralSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get().MistralSignup
	parsed, cardErrs := mistralcards.ParseLines(cfg.AllCards())
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":     cfg,
		"hasProxy":     cfg.HasProxy(),
		"hasCards":     cfg.HasCards(),
		"cardCount":    len(parsed),
		"cardErrors":   cardErrorsJSON(cardErrs),
		"accountCount": len(mustMistralList(s)),
	})
}

func mustMistralList(s *Server) []mistralsignupstore.Candidate {
	m, err := s.mistralMgr()
	if err != nil {
		return nil
	}
	return m.store.List()
}

func (s *Server) apiMistralSaveSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Settings         *config.MistralSignup `json:"settings"`
		ExpectedRevision *int64                `json:"expectedRevision"`
	}
	if err := readBody(r, &in); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	if in.Settings == nil {
		apiError(w, http.StatusBadRequest, errors.New("settings is required"))
		return
	}
	next := *in.Settings
	cur := s.cfg.Get().MistralSignup
	if strings.TrimSpace(next.WorkerPython) != strings.TrimSpace(cur.WorkerPython) ||
		strings.TrimSpace(next.WorkerPath) != strings.TrimSpace(cur.WorkerPath) {
		apiError(w, http.StatusBadRequest, errors.New("出于安全限制，不允许通过 Web API 修改解释器或脚本路径"))
		return
	}
	next.WorkerPython, next.WorkerPath = cur.WorkerPython, cur.WorkerPath
	// 代理 URL 列表：去空行并校验格式
	urls := make([]string, 0, len(next.ProxyURLs))
	for _, u := range next.ProxyURLs {
		if u = strings.TrimSpace(u); u != "" {
			if err := config.ValidateProxyURL(u); err != nil {
				apiError(w, http.StatusBadRequest, fmt.Errorf("无效代理 URL: %w", err))
				return
			}
			urls = append(urls, u)
		}
	}
	next.ProxyURLs = urls

	// 银行卡列表：去空行后原样保存。
	// 解析失败的行仍然保留，这样用户能在页面上看到并修正，而不是被静默丢弃。
	cards := make([]string, 0, len(next.CardLines))
	for _, c := range next.CardLines {
		if c = strings.TrimSpace(c); c != "" {
			cards = append(cards, c)
		}
	}
	next.CardLines = cards

	// 解析结果只用于回显诊断，不影响保存
	parsed, cardErrs := mistralcards.ParseLines(cards)

	rev := int64(-1)
	if in.ExpectedRevision != nil {
		rev = *in.ExpectedRevision
	}
	if _, err := s.cfg.Update(rev, func(c *config.Config) error {
		c.MistralSignup = next
		return nil
	}); err != nil {
		apiError(w, http.StatusConflict, err)
		return
	}
	cfg := s.cfg.Get().MistralSignup
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":   cfg,
		"hasProxy":   cfg.HasProxy(),
		"hasCards":   cfg.HasCards(),
		"cardCount":  len(parsed),
		"cardErrors": cardErrorsJSON(cardErrs),
		"revision":   s.cfg.Get().Revision,
	})
}

// cardErrorsJSON 把解析错误转成前端易用的结构。
func cardErrorsJSON(errs []mistralcards.ParseError) []map[string]any {
	out := make([]map[string]any, 0, len(errs))
	for _, e := range errs {
		out = append(out, map[string]any{
			"line":   e.Line,
			"raw":    e.Raw,
			"reason": e.Reason,
		})
	}
	return out
}

// apiMistralTestProxy checks one candidate proxy by asking a public IP service
// through it. It never runs a full registration.
func (s *Server) apiMistralTestProxy(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get().MistralSignup
	if !cfg.HasProxy() {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "代理未配置，请先在代理列表里填写",
		})
		return
	}
	urls := cfg.AllProxies()
	// 每次测试随机挑一个，便于轮换验证
	idx := 0
	if len(urls) > 1 {
		idx = randIndex(len(urls))
	}
	proxyURL := urls[idx]
	sid := fmt.Sprintf("#%d", idx)
	if err := config.ValidateProxyURL(proxyURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "sid": sid, "error": err.Error(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org?format=json", nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "sid": sid, "error": err.Error(),
		})
		return
	}
	resp, err := s.httpClient(proxyURL).Do(req)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "sid": sid, "error": redactSecrets(s.cfg.Get(), err.Error()),
		})
		return
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil || resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if err != nil {
			msg = err.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "sid": sid, "error": msg,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "sid": sid, "response": string(bytes.TrimSpace(out)),
	})
}

func randIndex(n int) int {
	if n <= 1 {
		return 0
	}
	b := make([]byte, 1)
	_, _ = rand.Read(b)
	return int(b[0]) % n
}

// apiMistralCandidateBulk 批量添加候选。每行 "邮箱----接码地址"。
// 代理按候选顺序轮转分配（可重复使用）。
func (s *Server) apiMistralCandidateBulk(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Accounts     string `json:"accounts"` // 多行文本
		Region       string `json:"region"`
		SkipRegister bool   `json:"skip_register"`
		ImportToPool bool   `json:"import_to_pool"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if body.Region == "" {
		body.Region = "CA"
	}

	m, err := s.mistralMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	type badLine struct {
		Line  int    `json:"line"`
		Text  string `json:"text"`
		Error string `json:"error"`
	}
	var added []mistralsignupstore.Candidate
	var rejected []badLine
	existing := map[string]bool{}
	for _, c := range m.store.List() {
		existing[c.Email] = true
	}

	// 已有序号基数：新候选接着往后排，保证代理轮转连续
	base := len(m.store.List())

	for i, raw := range strings.Split(body.Accounts, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "----", 2)
		if len(parts) != 2 {
			rejected = append(rejected, badLine{i + 1, line, "缺少 ---- 分隔符"})
			continue
		}
		email := strings.TrimSpace(parts[0])
		mailbox := strings.TrimSpace(parts[1])
		if email == "" || mailbox == "" {
			rejected = append(rejected, badLine{i + 1, line, "邮箱或接码地址为空"})
			continue
		}
		if !strings.Contains(email, "@") {
			rejected = append(rejected, badLine{i + 1, line, "邮箱格式不正确"})
			continue
		}
		if existing[email] {
			rejected = append(rejected, badLine{i + 1, line, "该邮箱已存在"})
			continue
		}
		c, err := m.store.Add(mistralsignupstore.Candidate{
			Email:        email,
			MailboxURL:   mailbox,
			Region:       body.Region,
			Status:       mistralsignupstore.Queued,
			ImportToPool: body.ImportToPool,
			ProxyIndex:   base + len(added),
		})
		if err != nil {
			rejected = append(rejected, badLine{i + 1, line, err.Error()})
			continue
		}
		existing[email] = true
		added = append(added, c)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"added":    added,
		"rejected": rejected,
		"count":    len(added),
	})
}

// ---------------------------------------------------------------- 入池

// importMistralCandidate 把候选写入普通 Mistral 池。
func (s *Server) importMistralCandidate(c mistralsignupstore.Candidate) (string, error) {
	return s.importMistralCandidatePool(c, config.ProviderMistral)
}

// importMistralCandidatePool 把候选写入指定池（mistral / mistral-vip）。
// 每个候选导入两把 Key：一把 Vibe（优先 chat.mistral.ai 生成的 CHAT Key）、一把 Studio。
// 返回逗号分隔的账号 ID；同一池内重复 Key 会跳过。
func (s *Server) importMistralCandidatePool(c mistralsignupstore.Candidate, provider string) (string, error) {
	if provider != config.ProviderMistral && provider != providerMistralVIP {
		return "", fmt.Errorf("未知的 Mistral 池: %s", provider)
	}
	type keySpec struct {
		suffix string
		key    string
		label  string
	}
	vibeKey := strings.TrimSpace(c.Keys.VibeCLI)
	if vibeKey == "" {
		vibeKey = strings.TrimSpace(c.Keys.Vibe)
	}
	if vibeKey == "" {
		vibeKey = strings.TrimSpace(c.Keys.API)
	}
	studioKey := strings.TrimSpace(c.Keys.Studio)
	if studioKey == "" {
		studioKey = strings.TrimSpace(c.Keys.API)
	}
	specs := []keySpec{
		{"-vibe", vibeKey, "Vibe"},
		{"-studio", studioKey, "Studio"},
	}
	for _, sp := range specs {
		if sp.key == "" {
			return "", fmt.Errorf("该候选缺少 %s Key，无法入池", sp.label)
		}
		if !strings.HasPrefix(sp.key, config.MistralKeyPrefix) {
			return "", fmt.Errorf("%s Key 前缀不是 %s", sp.label, config.MistralKeyPrefix)
		}
	}
	baseName := c.Email
	if i := strings.Index(baseName, "@"); i > 0 {
		baseName = baseName[:i]
	}
	if len([]rune(baseName)) > 40 {
		baseName = string([]rune(baseName)[:40])
	}
	prefix, group, note := "mistral-", config.MistralGroup, "Mistral 注册机导入"
	if provider == providerMistralVIP {
		prefix, group, note = "mistral-vip-", providerMistralVIP, "Mistral 注册机导入（VIP）"
	}
	ids := make([]string, 0, len(specs))
	_, err := s.cfg.Update(-1, func(cfg *config.Config) error {
		for _, sp := range specs {
			dup := false
			for _, a := range cfg.Accounts {
				if a.Provider == provider && a.RuntimeKey == sp.key {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			acct := config.Account{
				ID:          prefix + c.ID + sp.suffix,
				Provider:    provider,
				Name:        baseName + sp.suffix,
				Email:       c.Email,
				Group:       group,
				Enabled:     true,
				RuntimeKey:  sp.key,
				WorkspaceID: c.WorkspaceID,
				MaxConc:     0,
				Weight:      1,
				Note:        note + "（" + sp.label + "）",
			}
			cfg.Accounts = append(cfg.Accounts, acct)
			ids = append(ids, acct.ID)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", errors.New("Vibe / Studio Key 都已在账号池中")
	}
	return strings.Join(ids, ","), nil
}
