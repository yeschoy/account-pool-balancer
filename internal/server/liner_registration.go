package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"account-pool-balancer/internal/linersignupstore"
)

// The Liner registration machine (platform.liner.com).
//
// Shape of a run, all steps verified against a live session on 2026-12-15:
//
//	GET /redeem → Turnstile (captcha.run, action "magic-link-request")
//	→ POST /api/auth/magic-link/request → wait for "Sign in to Liner" 6-digit mail
//	→ POST /api/auth/magic-link/verify-code → GET /api/me → POST /api/keys
//	→ optional promo redeem → GET /api/billing/balance
//
// Three properties drive the design:
//
//  1. platform.liner.com rejects a valid Turnstile token from a non-browser
//     TLS stack (requests gets 403 HUMAN_VERIFICATION_FAILED; curl_cffi with
//     Chrome impersonation gets 200). The browser-TLS HTTP flow therefore runs
//     in tools/liner/worker.py, not in Go's net/http.
//  2. The magic-link request sets an ml_poll session cookie and the verify
//     endpoint only works in that same session; one row = one worker process.
//  3. The API key plaintext appears only once, in the POST /api/keys response.
//     List responses never include it; revealing needs the explicit action.
//
// Rows hold real credentials (API key, session tokens, mailbox share token).
// This machine only registers accounts: there is no Liner inference pool yet.

const (
	linerMaxRows   = 3000
	linerMaxBatch  = 500
	linerLogLines  = 400
	linerWorkerEnv = "LINER_WORKER"
)

type linerBulkInput struct {
	Email      string `json:"email"`
	MailboxURL string `json:"mailbox_url"`
}

type linerRegisterRequest struct {
	Text        string   `json:"text"`
	Proxies     []string `json:"proxies,omitempty"`
	Concurrency int      `json:"concurrency,omitempty"`
	Seeds       []string `json:"seeds,omitempty"`
	DryRun      bool     `json:"dryRun,omitempty"`
}

type linerRowView struct {
	ID             string     `json:"id"`
	Email          string     `json:"email"`
	ProxyLabel     string     `json:"proxyLabel"`
	ProxyBound     bool       `json:"proxyBound"`
	Status         string     `json:"status"`
	StatusText     string     `json:"statusText"`
	Stage          string     `json:"stage,omitempty"`
	KeyPrefix      string     `json:"keyPrefix,omitempty"`
	HasKey         bool       `json:"hasKey"`
	HasSession     bool       `json:"hasSession"`
	UserID         string     `json:"userId,omitempty"`
	AccountID      string     `json:"accountId,omitempty"`
	BalanceDisplay string     `json:"balanceDisplay,omitempty"`
	PromoDisplay   string     `json:"promoDisplay,omitempty"`
	PromoLabel     string     `json:"promoLabel,omitempty"`
	PromoExpiresAt string     `json:"promoExpiresAt,omitempty"`
	PromoError     string     `json:"promoError,omitempty"`
	EgressIP       string     `json:"egressIp,omitempty"`
	CardBound      bool       `json:"cardBound"`
	CardType       string     `json:"cardType,omitempty"`
	CardLast4      string     `json:"cardLast4,omitempty"`
	CardError      string     `json:"cardError,omitempty"`
	BonusState     string     `json:"bonusState,omitempty"`
	Error          string     `json:"error,omitempty"`
	Attempts       int        `json:"attempts,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
	KeyedAt        *time.Time `json:"keyedAt,omitempty"`
}

func linerViewRow(r linersignupstore.Row) linerRowView {
	v := linerRowView{
		ID:             r.ID,
		Email:          r.Email,
		ProxyLabel:     linerProxyLabel(r.ProxyURL),
		ProxyBound:     r.ProxyURL != "",
		Status:         string(r.Status),
		StatusText:     linerStatusText(r.Status),
		Stage:          r.Stage,
		KeyPrefix:      linerKeyPrefix(r.APIKey),
		HasKey:         r.APIKey != "",
		HasSession:     r.RefreshToken != "",
		UserID:         r.UserID,
		AccountID:      r.AccountID,
		BalanceDisplay: r.BalanceDisplay,
		PromoDisplay:   r.PromoDisplay,
		PromoLabel:     r.PromoLabel,
		PromoExpiresAt: r.PromoExpiresAt,
		PromoError:     r.PromoError,
		EgressIP:       r.EgressIP,
		CardBound:      r.CardBound,
		CardType:       r.CardType,
		CardLast4:      r.CardLast4,
		CardError:      r.CardError,
		BonusState:     r.BonusState,
		Error:          r.Error,
		Attempts:       r.Attempts,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
	}
	if !r.KeyedAt.IsZero() {
		t := r.KeyedAt
		v.KeyedAt = &t
	}
	return v
}

func linerStatusText(s linersignupstore.Status) string {
	switch s {
	case linersignupstore.Queued:
		return "待注册"
	case linersignupstore.Running:
		return "注册中"
	case linersignupstore.Waiting:
		return "等待验证邮件"
	case linersignupstore.Verified:
		return "已验证·建 Key"
	case linersignupstore.Keyed:
		return "已完成"
	case linersignupstore.Failed:
		return "失败"
	case linersignupstore.Cancelled:
		return "已取消"
	}
	return string(s)
}

func linerKeyPrefix(k string) string {
	if k == "" {
		return ""
	}
	if len(k) > 12 {
		return k[:12]
	}
	return k
}

// linerProxyLabel strips credentials for display.
func linerProxyLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "直连"
	}
	if i := strings.LastIndex(raw, "@"); i >= 0 {
		if j := strings.Index(raw, "://"); j >= 0 {
			return raw[:j+3] + "***@" + raw[i+1:]
		}
		return "***@" + raw[i+1:]
	}
	return raw
}

type linerLogLine struct {
	At    time.Time `json:"at"`
	Type  string    `json:"type"`
	Email string    `json:"email,omitempty"`
	Msg   string    `json:"msg"`
}

type linerManager struct {
	srv   *Server
	store *linersignupstore.Store
	base  context.Context

	mu      sync.Mutex
	running map[string]context.CancelFunc
	pending int
	gate    chan struct{}
	wg      sync.WaitGroup
	logs    []linerLogLine
}

type linerJob struct {
	Email             string  `json:"email"`
	MailboxURL        string  `json:"mailbox_url"`
	Proxy             string  `json:"proxy,omitempty"`
	CaptchaToken      string  `json:"captcha_token,omitempty"`
	SiteKey           string  `json:"site_key,omitempty"`
	TurnstileAction   string  `json:"turnstile_action,omitempty"`
	CaptchaAttempts   int     `json:"captcha_attempts,omitempty"`
	EntryType         string  `json:"entry_type,omitempty"`
	PromotionType     string  `json:"promotion_type,omitempty"`
	PromoCode         string  `json:"promo_code,omitempty"`
	RedeemPromo       bool    `json:"redeem_promo"`
	KeyName           string  `json:"key_name,omitempty"`
	MailTimeoutSec    int     `json:"mail_timeout_sec,omitempty"`
	MailPollSec       int     `json:"mail_poll_sec,omitempty"`
	RequestTimeoutSec int     `json:"request_timeout_sec,omitempty"`
	PaceScale         float64 `json:"pace_scale"`
	EntryURL          string  `json:"entry_url,omitempty"`
	BindCard          bool    `json:"bind_card"`
	CardLine          string  `json:"card_line,omitempty"`
	Cardholder        string  `json:"cardholder,omitempty"`
	CardCountry       string  `json:"card_country,omitempty"`
	CardPostal        string  `json:"card_postal,omitempty"`
	BindTimeoutSec    int     `json:"bind_timeout_sec,omitempty"`
	PlatformBase      string  `json:"platform_base,omitempty"`
	MailBase          string  `json:"mail_base,omitempty"`
	RedeemPath        string  `json:"redeem_path,omitempty"`
}

type linerPromoResult struct {
	Amount        float64 `json:"amount"`
	AmountDisplay string  `json:"amountDisplay"`
	Label         string  `json:"label"`
	ExpiresAt     string  `json:"expiresAt"`
}

type linerWorkerResult struct {
	OK             bool             `json:"ok"`
	Email          string           `json:"email"`
	APIKey         string           `json:"api_key"`
	KeyID          string           `json:"key_id"`
	KeyPrefix      string           `json:"key_prefix"`
	KeyName        string           `json:"key_name"`
	UserID         string           `json:"user_id"`
	AccountID      string           `json:"account_id"`
	TeamID         string           `json:"team_id"`
	Balance        float64          `json:"balance"`
	BalanceDisplay string           `json:"balance_display"`
	Promo          linerPromoResult `json:"promo"`
	PromoError     string           `json:"promo_error"`
	RefreshToken   string           `json:"refresh_token"`
	AccessToken    string           `json:"access_token"`
	EgressIP       string           `json:"egress_ip"`
	CardBound      bool             `json:"card_bound"`
	CardType       string           `json:"card_type"`
	CardLast4      string           `json:"card_last4"`
	CardError      string           `json:"card_error"`
	BonusState     string           `json:"bonus_state"`
	Stage          string           `json:"stage"`
	Error          string           `json:"error"`
	Elapsed        float64          `json:"elapsed"`
}

func (s *Server) linerStore() (*linersignupstore.Store, error) {
	s.linerOnce.Do(func() {
		path := filepath.Join(s.dataDir, "liner-signup.json")
		st, err := linersignupstore.Open(path)
		if err != nil {
			s.linerInitErr = err
			return
		}
		s.linerStoreRef = st
	})
	return s.linerStoreRef, s.linerInitErr
}

func (s *Server) linerMgr() (*linerManager, error) {
	st, err := s.linerStore()
	if err != nil {
		return nil, err
	}
	root := s.linerBaseCtx()
	s.linerMu.Lock()
	defer s.linerMu.Unlock()
	if s.linerMgrRef != nil {
		return s.linerMgrRef, nil
	}
	// The manager shares the service-level root context. stopLiner cancels
	// that root; keeping the root's own cancel (not a child's) is what lets
	// shutdown reach every run.
	m := &linerManager{
		srv:     s,
		store:   st,
		base:    root,
		running: map[string]context.CancelFunc{},
	}
	s.linerMgrRef = m
	return m, nil
}

// linerBaseCtx is the service-level context every background run hangs off.
func (s *Server) linerBaseCtx() context.Context {
	s.linerMu.Lock()
	defer s.linerMu.Unlock()
	if s.linerCtx != nil {
		return s.linerCtx
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.linerCtx = ctx
	s.linerCtxCancel = cancel
	return ctx
}

func (m *linerManager) addLog(typ, email, msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if len(msg) > 500 {
		msg = msg[:500] + "…"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = append(m.logs, linerLogLine{At: time.Now().UTC(), Type: typ, Email: email, Msg: msg})
	if len(m.logs) > linerLogLines {
		m.logs = m.logs[len(m.logs)-linerLogLines:]
	}
}

func (m *linerManager) Logs() []linerLogLine {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]linerLogLine, len(m.logs))
	copy(out, m.logs)
	return out
}

// assignLinerProxies binds the least-loaded proxy to each target row.
// The binding is persisted so a retry keeps the same egress.
func assignLinerProxies(existing []linersignupstore.Row, targets []linersignupstore.Row, pool []string) map[string]string {
	if len(pool) == 0 {
		return nil
	}
	load := map[string]int{}
	for _, r := range existing {
		if r.ProxyURL != "" {
			load[r.ProxyURL]++
		}
	}
	out := map[string]string{}
	for _, r := range targets {
		if r.ProxyURL != "" {
			continue // keep the pinned binding
		}
		best, bestN := pool[0], -1
		for _, p := range pool {
			n := load[p]
			if bestN < 0 || n < bestN {
				best, bestN = p, n
			}
		}
		load[best]++
		out[r.ID] = best
	}
	return out
}

// scriptPaths resolves the Python worker and its interpreter.
func (m *linerManager) scriptPaths(st linersignupstore.Settings) (worker, py string, err error) {
	var candidates []string
	if v := strings.TrimSpace(os.Getenv(linerWorkerEnv)); v != "" {
		candidates = append(candidates, v)
	}
	candidates = append(candidates, "/usr/local/share/liner-signup/worker.py")
	if wd, e := os.Getwd(); e == nil {
		candidates = append(candidates,
			filepath.Join(wd, "tools", "liner", "worker.py"),
			filepath.Join(wd, "..", "tools", "liner", "worker.py"))
	}
	if exe, e := os.Executable(); e == nil {
		d := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(d, "tools", "liner", "worker.py"),
			filepath.Join(d, "..", "tools", "liner", "worker.py"),
			filepath.Join(d, "..", "..", "tools", "liner", "worker.py"))
	}
	for _, c := range candidates {
		if fi, e := os.Stat(c); e == nil && !fi.IsDir() {
			worker = c
			break
		}
	}
	if worker == "" {
		return "", "", fmt.Errorf("找不到 liner 注册 worker（已查 %d 个位置）", len(candidates))
	}
	return worker, resolveLinerPython(st.PythonBin), nil
}

func resolveLinerPython(requested string) string {
	requested = strings.TrimSpace(requested)
	if requested != "" && filepath.IsAbs(requested) {
		if fi, err := os.Stat(requested); err == nil && !fi.IsDir() {
			return requested
		}
	}
	if v := strings.TrimSpace(os.Getenv("LINER_WORKER_PYTHON")); v != "" {
		if fi, err := os.Stat(v); err == nil && !fi.IsDir() {
			return v
		}
	}
	for _, cand := range []string{"/opt/liner-signup/bin/python3", "/opt/liner-signup/bin/python"} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	if requested != "" && !strings.ContainsAny(requested, "/\\") {
		if _, err := exec.LookPath(requested); err == nil {
			return requested
		}
	}
	return "python3"
}

func (m *linerManager) startRows(ids []string, concurrency int, settings linersignupstore.Settings) (int, error) {
	if m.srv != nil && !m.srv.cfg.Get().PoolEnabled("liner") {
		return 0, errors.New("Liner注册机已关闭")
	}
	if concurrency <= 0 {
		concurrency = settings.Concurrency
	}
	concurrency = max(linersignupstore.MinConcurrency, min(concurrency, linersignupstore.MaxConcurrency))

	m.mu.Lock()
	m.gate = make(chan struct{}, concurrency)
	m.mu.Unlock()

	bound := assignLinerProxies(m.store.List(), nil, settings.ProxyPool)

	started := 0
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := m.store.Get(id)
		if err != nil {
			continue
		}
		if row.Status == linersignupstore.Keyed {
			continue // already complete: never replay and mint a second key
		}
		m.mu.Lock()
		if _, busy := m.running[id]; busy {
			m.mu.Unlock()
			continue
		}
		runCtx, cancel := context.WithCancel(m.base)
		if m.srv != nil {
			cancel()
			runCtx, cancel = m.srv.poolJobContext(m.base, "liner")
		}
		m.running[id] = cancel
		m.pending++
		m.mu.Unlock()

		proxy := row.ProxyURL
		if proxy == "" {
			proxy = bound[id]
		}
		if _, uerr := m.store.Update(id, func(r *linersignupstore.Row) error {
			r.Status = linersignupstore.Running
			r.Stage = "queued"
			r.Error = ""
			if proxy != "" {
				r.ProxyURL = proxy
			}
			return nil
		}); uerr != nil {
			m.mu.Lock()
			delete(m.running, id)
			m.pending--
			m.mu.Unlock()
			cancel()
			continue
		}
		job := linerJob{
			Email:             row.Email,
			MailboxURL:        row.MailboxURL,
			Proxy:             proxy,
			CaptchaToken:      settings.CaptchaToken,
			SiteKey:           settings.SiteKey,
			TurnstileAction:   settings.TurnstileAction,
			CaptchaAttempts:   settings.CaptchaAttempts,
			EntryType:         settings.EntryType,
			PromotionType:     settings.PromotionType,
			PromoCode:         settings.PromoCode,
			RedeemPromo:       settings.RedeemPromo,
			KeyName:           settings.KeyName,
			MailTimeoutSec:    settings.MailTimeoutSec,
			MailPollSec:       settings.MailPollSec,
			RequestTimeoutSec: settings.RequestTimeoutSec,
			PaceScale:         settings.PaceScale,
			EntryURL:          settings.EntryURL,
			BindCard:          settings.BindCard,
			CardLine:          linerCardForRow(settings.CardLines, row.ID),
			Cardholder:        settings.Cardholder,
			CardCountry:       settings.CardCountry,
			CardPostal:        settings.CardPostal,
			BindTimeoutSec:    settings.BindTimeoutSec,
			PlatformBase:      settings.PlatformBase,
			MailBase:          settings.MailBase,
			RedeemPath:        settings.RedeemPath,
		}
		started++
		m.wg.Add(1)
		go func(runID string, j linerJob, ctx context.Context) {
			defer m.wg.Done()
			m.runOne(ctx, runID, j)
		}(id, job, runCtx)
	}
	if started > 1 {
		m.addLog("info", "", fmt.Sprintf("已排队 %d 个，并发上限 %d", started, concurrency))
	}
	return started, nil
}

func (m *linerManager) runOne(ctx context.Context, id string, job linerJob) {
	if m.srv != nil {
		var cancel context.CancelFunc
		ctx, cancel = m.srv.poolJobContext(ctx, "liner")
		defer cancel()
	}
	if m.gate != nil {
		select {
		case m.gate <- struct{}{}:
			defer func() { <-m.gate }()
		case <-ctx.Done():
			m.finish(id, linersignupstore.Cancelled, ctx.Err())
			m.dropRunning(id)
			return
		}
	}
	defer m.dropRunning(id)

	settings := m.store.Settings()
	workerPath, py, err := m.scriptPaths(settings)
	if err != nil {
		m.addLog("error", job.Email, err.Error())
		m.finish(id, linersignupstore.Failed, err)
		return
	}
	payload, err := json.Marshal(job)
	if err != nil {
		m.finish(id, linersignupstore.Failed, err)
		return
	}
	cmd := exec.CommandContext(ctx, py, workerPath)
	cmd.Stdin = bytes.NewReader(payload)
	var out bytes.Buffer
	cmd.Stdout = &out
	errPipe, err := cmd.StderrPipe()
	if err != nil {
		m.addLog("error", job.Email, "创建 stderr 管道失败: "+err.Error())
		m.finish(id, linersignupstore.Failed, err)
		return
	}
	if err := cmd.Start(); err != nil {
		m.addLog("error", job.Email, "启动注册 worker 失败: "+err.Error())
		m.finish(id, linersignupstore.Failed, fmt.Errorf("启动注册 worker 失败: %w", err))
		return
	}
	m.addLog("start", job.Email, "开始注册")
	sc := bufio.NewScanner(errPipe)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.Contains(line, "NotOpenSSLWarning") ||
			strings.HasPrefix(line, "warnings.warn(") {
			continue
		}
		if strings.HasPrefix(line, "STAGE ") {
			rest := strings.TrimPrefix(line, "STAGE ")
			stage, msg := rest, ""
			if i := strings.IndexByte(rest, ' '); i > 0 {
				stage, msg = rest[:i], strings.TrimSpace(rest[i+1:])
			}
			m.progress(id, job.Email, stage, msg)
		} else {
			m.addLog("log", job.Email, line)
		}
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		m.addLog("warn", job.Email, "已取消")
		m.finish(id, linersignupstore.Cancelled, ctx.Err())
		return
	}
	var res linerWorkerResult
	parseErr := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res)
	if waitErr != nil || parseErr != nil || !res.OK {
		msg := ""
		if parseErr == nil && res.Error != "" {
			msg = res.Error
		} else if waitErr != nil {
			msg = "worker 退出异常: " + waitErr.Error()
		} else {
			msg = "worker 没有返回结果"
		}
		m.addLog("error", job.Email, msg)
		m.finish(id, linersignupstore.Failed, errors.New(msg))
		return
	}
	now := time.Now().UTC()
	m.finish(id, linersignupstore.Keyed, nil, func(r *linersignupstore.Row) {
		r.APIKey = res.APIKey
		r.KeyID = res.KeyID
		r.KeyName = res.KeyName
		r.UserID = res.UserID
		r.AccountID = res.AccountID
		r.TeamID = res.TeamID
		r.Balance = res.Balance
		r.BalanceDisplay = res.BalanceDisplay
		r.PromoDisplay = res.Promo.AmountDisplay
		r.PromoLabel = res.Promo.Label
		r.PromoExpiresAt = res.Promo.ExpiresAt
		r.PromoError = res.PromoError
		r.RefreshToken = res.RefreshToken
		r.AccessToken = res.AccessToken
		r.EgressIP = res.EgressIP
		r.CardBound = res.CardBound
		r.CardType = res.CardType
		r.CardLast4 = res.CardLast4
		r.CardError = res.CardError
		r.BonusState = res.BonusState
		if res.CardBound {
			r.CardBoundAt = now
		}
		r.KeyedAt = now
		r.Stage = "done"
	})
	m.addLog("ok", job.Email, fmt.Sprintf("注册完成，余额 %s，Key %s…%s",
		orDash(res.BalanceDisplay), linerKeyPrefix(res.APIKey), "…"))
	if res.CardBound {
		m.addLog("ok", job.Email, fmt.Sprintf("绑卡成功 %s ****%s",
			orDash(res.CardType), res.CardLast4))
	} else if res.CardError != "" {
		m.addLog("warn", job.Email, "绑卡失败（账号已注册）: "+res.CardError)
	}
}

func (m *linerManager) dropRunning(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.running[id]; ok {
		cancel()
		delete(m.running, id)
	}
	if m.pending > 0 {
		m.pending--
	}
}

func (m *linerManager) progress(id, email, stage, msg string) {
	_, _ = m.store.Update(id, func(r *linersignupstore.Row) error {
		if stage != "" {
			r.Stage = stage
		}
		if r.Status != linersignupstore.Keyed {
			switch stage {
			case "mail_wait":
				r.Status = linersignupstore.Waiting
			case "verify", "me", "key", "promo", "billing":
				r.Status = linersignupstore.Verified
			}
		}
		return nil
	})
	if msg == "" {
		msg = stage
	}
	m.addLog("stage", email, "["+stage+"] "+msg)
}

// finish records the terminal state of one attempt.
func (m *linerManager) finish(id string, status linersignupstore.Status, cause error, mutators ...func(*linersignupstore.Row)) {
	_, _ = m.store.Update(id, func(r *linersignupstore.Row) error {
		for _, fn := range mutators {
			fn(r)
		}
		r.Status = status
		r.Attempts++
		if status == linersignupstore.Failed {
			r.Error = linerErrorText(cause)
			r.Stage = ""
		} else {
			r.Error = ""
		}
		return nil
	})
	_ = m.store.Flush()
}

func linerErrorText(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(msg) > 400 {
		msg = msg[:400] + "…"
	}
	return msg
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// stopLiner cancels every in-flight registration and waits for them.
func (s *Server) stopLiner() {
	s.linerMu.Lock()
	mgr := s.linerMgrRef
	cancel := s.linerCtxCancel
	s.linerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if mgr != nil {
		mgr.wg.Wait()
	}
	if st, err := s.linerStore(); err == nil {
		_ = st.Flush()
	}
}

// registerLiner wires the console's endpoints.
func (s *Server) registerLiner(_ *http.ServeMux, a func(string, http.HandlerFunc)) {
	a("GET /api/liner/candidates", s.apiLinerCandidates)
	a("POST /api/liner/candidates/bulk", s.apiLinerBulkImport)
	a("DELETE /api/liner/candidates/{id}", s.apiLinerDeleteRow)
	a("POST /api/liner/candidates/{id}/register", s.apiLinerRegisterOne)
	a("POST /api/liner/candidates/{id}/retry", s.apiLinerRetryOne)
	a("POST /api/liner/candidates/{id}/cancel", s.apiLinerCancel)
	a("POST /api/liner/candidates/bulk-register", s.apiLinerRegisterPending)
	a("POST /api/liner/candidates/clear-finished", s.apiLinerClearFinished)
	a("GET /api/liner/candidates/{id}/key", s.apiLinerRevealKey)
	a("GET /api/liner/status", s.apiLinerStatus)
	a("GET /api/liner/logs", s.apiLinerLogs)
	a("GET /api/liner/settings", s.apiLinerSettings)
	a("PUT /api/liner/settings", s.apiLinerSaveSettings)
	a("GET /api/liner/export", s.apiLinerExport)
}

func (s *Server) linerRowViews() ([]linerRowView, error) {
	st, err := s.linerStore()
	if err != nil {
		return nil, err
	}
	rows := st.List()
	out := make([]linerRowView, 0, len(rows))
	for _, r := range rows {
		out = append(out, linerViewRow(r))
	}
	return out, nil
}

func (s *Server) apiLinerCandidates(w http.ResponseWriter, r *http.Request) {
	views, err := s.linerRowViews()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": views, "settings": s.linerSettingsView()})
}

func (s *Server) linerSettingsView() map[string]any {
	st, err := s.linerStore()
	if err != nil {
		return map[string]any{}
	}
	set := st.Settings()
	mask := func(v string) string {
		if v == "" {
			return ""
		}
		if len(v) <= 8 {
			return "***"
		}
		return v[:4] + "…" + v[len(v)-4:]
	}
	proxies := make([]string, 0, len(set.ProxyPool))
	for _, p := range set.ProxyPool {
		proxies = append(proxies, linerProxyLabel(p))
	}
	return map[string]any{
		"concurrency":        set.Concurrency,
		"mailTimeoutSec":     set.MailTimeoutSec,
		"mailPollSec":        set.MailPollSec,
		"requestTimeoutSec":  set.RequestTimeoutSec,
		"captchaTokenSet":    set.CaptchaToken != "",
		"captchaTokenMasked": mask(set.CaptchaToken),
		"siteKey":            set.SiteKey,
		"turnstileAction":    set.TurnstileAction,
		"captchaAttempts":    set.CaptchaAttempts,
		"entryType":          set.EntryType,
		"promotionType":      set.PromotionType,
		"promoCode":          set.PromoCode,
		"redeemPromo":        set.RedeemPromo,
		"keyName":            set.KeyName,
		"paceScale":          set.PaceScale,
		"proxyPoolCount":     len(set.ProxyPool),
		"proxies":            proxies,
		"autoBindProxy":      set.AutoBindProxy,
		"pythonBin":          set.PythonBin,
		"entryUrl":           set.EntryURL,
		"bindCard":           set.BindCard,
		"cardCount":          len(set.CardLines),
		"cards":              linerCardMasks(set.CardLines),
		"cardholder":         set.Cardholder,
		"cardCountry":        set.CardCountry,
		"cardPostal":         set.CardPostal,
		"bindTimeoutSec":     set.BindTimeoutSec,
		"platformBase":       set.PlatformBase,
		"mailBase":           set.MailBase,
		"redeemPath":         set.RedeemPath,
	}
}

func (s *Server) apiLinerBulkImport(w http.ResponseWriter, r *http.Request) {
	var req linerRegisterRequest
	if err := linerDecodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	inputs, perr := parseLinerLines(req.Text)
	if len(inputs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "没有可导入的行", "errors": perr})
		return
	}
	if len(inputs) > linerMaxBatch {
		inputs = inputs[:linerMaxBatch]
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"parsed": inputs, "dryRun": true})
		return
	}
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if len(st.List()) >= linerMaxRows {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": fmt.Sprintf("队列已满（%d），请先清理已完成的行", linerMaxRows)})
		return
	}
	rows := make([]linersignupstore.Row, 0, len(inputs))
	for _, in := range inputs {
		row := linersignupstore.NewRow(in.Email)
		row.MailboxURL = in.MailboxURL
		rows = append(rows, row)
	}
	set := st.Settings()
	if len(req.Proxies) > 0 {
		set.ProxyPool = normalizeProxies(req.Proxies)
		if _, err := st.SaveSettings(set); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	if set.AutoBindProxy && len(set.ProxyPool) > 0 {
		bind := assignLinerProxies(st.List(), rows, set.ProxyPool)
		for i := range rows {
			if p, ok := bind[rows[i].ID]; ok {
				rows[i].ProxyURL = p
			}
		}
	}
	added, errs, err := st.AddMany(rows)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	allErrs := append(perr, errs...)
	_ = st.Flush()
	writeJSON(w, http.StatusOK, map[string]any{
		"added": len(added), "skipped": len(allErrs), "errors": allErrs,
	})
}

// parseLinerLines accepts "email----mailbox_url" (also tab / whitespace).
func parseLinerLines(text string) ([]linerBulkInput, []string) {
	var out []linerBulkInput
	var errs []string
	seen := map[string]bool{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var email, mailbox string
		switch {
		case strings.Contains(line, "----"):
			parts := strings.SplitN(line, "----", 2)
			email, mailbox = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		case strings.Contains(line, "\t"):
			parts := strings.SplitN(line, "\t", 2)
			email, mailbox = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		default:
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				email, mailbox = fields[0], fields[1]
			}
		}
		if email == "" || !strings.Contains(email, "@") || mailbox == "" {
			errs = append(errs, "无法解析: "+line[:min(len(line), 80)])
			continue
		}
		if seen[strings.ToLower(email)] {
			continue
		}
		seen[strings.ToLower(email)] = true
		out = append(out, linerBulkInput{Email: email, MailboxURL: mailbox})
	}
	return out, errs
}

func (s *Server) apiLinerDeleteRow(w http.ResponseWriter, r *http.Request) {
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	if m, merr := s.linerMgr(); merr == nil {
		m.mu.Lock()
		if cancel, ok := m.running[id]; ok {
			cancel()
		}
		m.mu.Unlock()
	}
	if err := st.Delete(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	_ = st.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiLinerRegisterOne(w http.ResponseWriter, r *http.Request) {
	s.linerStart(w, r, []string{r.PathValue("id")})
}

func (s *Server) apiLinerRetryOne(w http.ResponseWriter, r *http.Request) {
	s.linerStart(w, r, []string{r.PathValue("id")})
}

func (s *Server) apiLinerCancel(w http.ResponseWriter, r *http.Request) {
	m, err := s.linerMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	m.mu.Lock()
	cancel, busy := m.running[id]
	m.mu.Unlock()
	if busy {
		cancel()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": true})
		return
	}
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	_, uerr := st.Update(id, func(row *linersignupstore.Row) error {
		if row.Status == linersignupstore.Keyed {
			return errors.New("已完成的行不能取消")
		}
		row.Status = linersignupstore.Cancelled
		return nil
	})
	if uerr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": uerr.Error()})
		return
	}
	_ = st.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiLinerRegisterPending(w http.ResponseWriter, r *http.Request) {
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	var ids []string
	for _, row := range st.List() {
		if row.Status.Retryable() {
			ids = append(ids, row.ID)
		}
	}
	s.linerStart(w, r, ids)
}

func (s *Server) linerStart(w http.ResponseWriter, r *http.Request, ids []string) {
	m, err := s.linerMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	st, _ := s.linerStore()
	set := st.Settings()
	var req linerRegisterRequest
	_ = linerDecodeJSON(r, &req)
	if req.Concurrency > 0 {
		set.Concurrency = req.Concurrency
	}
	if len(ids) == 0 && len(req.Seeds) > 0 {
		ids = req.Seeds
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "没有待注册的行"})
		return
	}
	n, err := m.startRows(ids, set.Concurrency, set)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": n})
}

func (s *Server) apiLinerClearFinished(w http.ResponseWriter, r *http.Request) {
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	n, err := st.ClearFinished()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	_ = st.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"removed": n})
}

// apiLinerRevealKey returns the full API key for one row.
func (s *Server) apiLinerRevealKey(w http.ResponseWriter, r *http.Request) {
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	row, err := st.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if row.APIKey == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "该行还没有 API Key"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"email": row.Email, "apiKey": row.APIKey, "keyId": row.KeyID,
		"balanceDisplay": row.BalanceDisplay, "promoDisplay": row.PromoDisplay,
	})
}

func (s *Server) apiLinerStatus(w http.ResponseWriter, r *http.Request) {
	m, err := s.linerMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	views, _ := s.linerRowViews()
	m.mu.Lock()
	pending := m.pending
	running := len(m.running)
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"pending": pending, "running": running,
		"candidates": views, "settings": s.linerSettingsView(),
	})
}

func (s *Server) apiLinerLogs(w http.ResponseWriter, r *http.Request) {
	m, err := s.linerMgr()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": m.Logs()})
}

func (s *Server) apiLinerSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.linerSettingsView())
}

func (s *Server) apiLinerSaveSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Concurrency       *int     `json:"concurrency"`
		MailTimeoutSec    *int     `json:"mailTimeoutSec"`
		MailPollSec       *int     `json:"mailPollSec"`
		RequestTimeoutSec *int     `json:"requestTimeoutSec"`
		CaptchaToken      *string  `json:"captchaToken"`
		SiteKey           *string  `json:"siteKey"`
		TurnstileAction   *string  `json:"turnstileAction"`
		CaptchaAttempts   *int     `json:"captchaAttempts"`
		EntryType         *string  `json:"entryType"`
		PromotionType     *string  `json:"promotionType"`
		PromoCode         *string  `json:"promoCode"`
		RedeemPromo       *bool    `json:"redeemPromo"`
		KeyName           *string  `json:"keyName"`
		PaceScale         *float64 `json:"paceScale"`
		Proxies           []string `json:"proxies"`
		AutoBindProxy     *bool    `json:"autoBindProxy"`
		PythonBin         *string  `json:"pythonBin"`
		EntryURL          *string  `json:"entryUrl"`
		BindCard          *bool    `json:"bindCard"`
		Cards             []string `json:"cards"`
		Cardholder        *string  `json:"cardholder"`
		CardCountry       *string  `json:"cardCountry"`
		CardPostal        *string  `json:"cardPostal"`
		BindTimeoutSec    *int     `json:"bindTimeoutSec"`
		PlatformBase      *string  `json:"platformBase"`
		MailBase          *string  `json:"mailBase"`
		RedeemPath        *string  `json:"redeemPath"`
	}
	if err := linerDecodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	set := st.Settings()
	if in.Concurrency != nil {
		set.Concurrency = *in.Concurrency
	}
	if in.MailTimeoutSec != nil {
		set.MailTimeoutSec = *in.MailTimeoutSec
	}
	if in.MailPollSec != nil {
		set.MailPollSec = *in.MailPollSec
	}
	if in.RequestTimeoutSec != nil {
		set.RequestTimeoutSec = *in.RequestTimeoutSec
	}
	// An empty captchaToken means "keep the stored one": the console never
	// receives the real value, so it cannot echo it back.
	if in.CaptchaToken != nil && *in.CaptchaToken != "" {
		set.CaptchaToken = *in.CaptchaToken
	}
	if in.SiteKey != nil && *in.SiteKey != "" {
		set.SiteKey = *in.SiteKey
	}
	if in.TurnstileAction != nil && *in.TurnstileAction != "" {
		set.TurnstileAction = *in.TurnstileAction
	}
	if in.CaptchaAttempts != nil {
		set.CaptchaAttempts = *in.CaptchaAttempts
	}
	if in.EntryType != nil && *in.EntryType != "" {
		set.EntryType = *in.EntryType
	}
	if in.PromotionType != nil && *in.PromotionType != "" {
		set.PromotionType = *in.PromotionType
	}
	if in.PromoCode != nil {
		set.PromoCode = strings.TrimSpace(*in.PromoCode)
	}
	if in.RedeemPromo != nil {
		set.RedeemPromo = *in.RedeemPromo
	}
	if in.KeyName != nil && *in.KeyName != "" {
		set.KeyName = *in.KeyName
	}
	if in.PaceScale != nil {
		set.PaceScale = *in.PaceScale
	}
	if in.Proxies != nil {
		set.ProxyPool = normalizeProxies(in.Proxies)
	}
	if in.AutoBindProxy != nil {
		set.AutoBindProxy = *in.AutoBindProxy
	}
	if in.PythonBin != nil && strings.TrimSpace(*in.PythonBin) != strings.TrimSpace(set.PythonBin) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "出于安全限制，不允许通过 Web API 修改解释器路径"})
		return
	}
	if in.EntryURL != nil {
		set.EntryURL = strings.TrimSpace(*in.EntryURL)
	}
	if in.BindCard != nil {
		set.BindCard = *in.BindCard
	}
	if in.Cards != nil {
		set.CardLines = normalizeCardLines(in.Cards)
	}
	if in.Cardholder != nil {
		set.Cardholder = strings.TrimSpace(*in.Cardholder)
	}
	if in.CardCountry != nil {
		set.CardCountry = strings.ToUpper(strings.TrimSpace(*in.CardCountry))
	}
	if in.CardPostal != nil {
		set.CardPostal = strings.TrimSpace(*in.CardPostal)
	}
	if in.BindTimeoutSec != nil {
		set.BindTimeoutSec = *in.BindTimeoutSec
	}
	if in.PlatformBase != nil {
		set.PlatformBase = strings.TrimRight(strings.TrimSpace(*in.PlatformBase), "/")
	}
	if in.MailBase != nil {
		set.MailBase = strings.TrimRight(strings.TrimSpace(*in.MailBase), "/")
	}
	if in.RedeemPath != nil {
		p := strings.TrimSpace(*in.RedeemPath)
		if p != "" && !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		set.RedeemPath = p
	}
	if _, err := st.SaveSettings(set); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := st.Flush(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.linerSettingsView())
}

// normalizeCardLines removes comments/empty lines/duplicates from the card pool.
func normalizeCardLines(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		out = append(out, line)
	}
	return out
}

// linerCardMasks projects the card pool without revealing the PAN/CVV.
func linerCardMasks(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		parts := strings.Split(line, "----")
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, parts[0])
		if len(digits) >= 4 {
			out = append(out, "****"+digits[len(digits)-4:])
		} else {
			out = append(out, "****")
		}
	}
	return out
}

// linerCardForRow deterministically assigns a card by row id so parallel runs
// spread across the pool without sharing mutable state.
func linerCardForRow(cards []string, rowID string) string {
	if len(cards) == 0 {
		return ""
	}
	var h uint32 = 2166136261
	for i := 0; i < len(rowID); i++ {
		h ^= uint32(rowID[i])
		h *= 16777619
	}
	return cards[int(h%uint32(len(cards)))]
}

// apiLinerExport writes finished accounts as "email<TAB>apiKey<TAB>balance".
func (s *Server) apiLinerExport(w http.ResponseWriter, r *http.Request) {
	st, err := s.linerStore()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	var b strings.Builder
	for _, row := range st.List() {
		if row.APIKey == "" {
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\n", row.Email, row.APIKey, row.BalanceDisplay)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="liner_accounts.txt"`)
	_, _ = w.Write([]byte(b.String()))
}

// linerDecodeJSON reads a bounded JSON body; an empty body is accepted.
func linerDecodeJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<20))
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}
