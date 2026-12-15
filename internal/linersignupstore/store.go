// Package linersignupstore persists Liner (platform.liner.com) registration jobs.
//
// 明文 JSON 存储：邮箱、接码链接、代理、API Key、会话 refresh token 以可读形式
// 落盘，便于直接查看与导出。文件权限 0600，依赖文件系统权限与 data 目录隔离。
// 一个 path 只属于一个 Store 实例；方法均为 goroutine-safe。
package linersignupstore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("liner 注册任务不存在")
	ErrInvalid  = errors.New("liner 注册任务参数无效")
	ErrCorrupt  = errors.New("liner 注册任务存储损坏")
)

// Status is the lifecycle shown in the console.
type Status string

const (
	Queued    Status = "queued"    // 待注册
	Running   Status = "running"   // 注册中（发码/等信/建 Key）
	Waiting   Status = "waiting"   // 已发验证码邮件，正在等信
	Verified  Status = "verified"  // 邮箱验证通过，正在建 Key/读余额
	Keyed     Status = "keyed"     // 已创建 API Key，注册完成
	Failed    Status = "failed"    // 失败（可重试）
	Cancelled Status = "cancelled" // 已取消
)

// Done reports whether the row reached the success terminal state.
func (s Status) Done() bool { return s == Keyed }

// Retryable reports whether the console may offer a retry.
func (s Status) Retryable() bool {
	return s == Queued || s == Failed || s == Cancelled
}

// Row is one mailbox → Liner account attempt.
type Row struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	MailboxURL string `json:"mailbox_url"`
	ProxyURL   string `json:"proxy_url,omitempty"`
	Status     Status `json:"status"`
	// Stage is the human-readable position in the worker flow.
	Stage string `json:"stage,omitempty"`

	// Registration results.
	UserID         string  `json:"user_id,omitempty"`
	AccountID      string  `json:"account_id,omitempty"`
	TeamID         string  `json:"team_id,omitempty"`
	APIKey         string  `json:"api_key,omitempty"`
	KeyID          string  `json:"key_id,omitempty"`
	KeyName        string  `json:"key_name,omitempty"`
	Balance        float64 `json:"balance,omitempty"`
	BalanceDisplay string  `json:"balance_display,omitempty"`
	PromoDisplay   string  `json:"promo_display,omitempty"`
	PromoLabel     string  `json:"promo_label,omitempty"`
	PromoExpiresAt string  `json:"promo_expires_at,omitempty"`
	PromoError     string  `json:"promo_error,omitempty"`
	// RefreshToken / AccessToken are the Liner session cookies. The API Key
	// alone cannot read billing; a future quota refresher needs these.
	RefreshToken string    `json:"refresh_token,omitempty"`
	AccessToken  string    `json:"access_token,omitempty"`
	EgressIP     string    `json:"egress_ip,omitempty"`
	KeyedAt      time.Time `json:"keyed_at,omitempty"`
	// Card binding (Paddle card setup, no charge). Card numbers are never stored.
	CardBound   bool      `json:"card_bound,omitempty"`
	CardType    string    `json:"card_type,omitempty"`
	CardLast4   string    `json:"card_last4,omitempty"`
	CardError   string    `json:"card_error,omitempty"`
	BonusState  string    `json:"bonus_state,omitempty"`
	CardBoundAt time.Time `json:"card_bound_at,omitempty"`

	// Error is the last failure reason. It never contains credentials.
	Error string `json:"error,omitempty"`
	// Attempts counts completed registration passes.
	Attempts  int       `json:"attempts,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Settings holds registration-machine defaults and the ordered proxy pool.
//
// A row pins one proxy for the whole run: Turnstile and the magic-link poll
// cookie both belong to the session that requested them.
type Settings struct {
	// Concurrency is how many registrations run at once (1–10).
	Concurrency int `json:"concurrency"`
	// MailTimeoutSec bounds the wait for the Liner sign-in mail.
	MailTimeoutSec int `json:"mail_timeout_sec"`
	// MailPollSec is the inbox poll cadence.
	MailPollSec int `json:"mail_poll_sec"`
	// RequestTimeoutSec bounds one HTTP request.
	RequestTimeoutSec int `json:"request_timeout_sec"`

	// CaptchaToken is the captcha.run API token.
	CaptchaToken string `json:"captcha_token,omitempty"`
	// SiteKey / TurnstileAction must match the widget that renders on /redeem.
	SiteKey         string `json:"site_key,omitempty"`
	TurnstileAction string `json:"turnstile_action,omitempty"`
	// CaptchaAttempts is how many fresh tokens one magic-link request may burn.
	CaptchaAttempts int `json:"captcha_attempts,omitempty"`

	// EntryType / PromotionType / PromoCode are sent with magic-link/request.
	EntryType     string `json:"entry_type,omitempty"`
	PromotionType string `json:"promotion_type,omitempty"`
	PromoCode     string `json:"promo_code,omitempty"`
	// RedeemPromo posts the promo code after key creation. Failure is non-fatal.
	RedeemPromo bool `json:"redeem_promo"`
	// KeyName is the name given to the created API key.
	KeyName string `json:"key_name,omitempty"`
	// PaceScale multiplies inter-step pauses (0 disables them; tests only).
	PaceScale float64 `json:"pace_scale"`

	// ProxyPool is the ordered list; empty means direct egress.
	ProxyPool []string `json:"proxy_pool"`
	// AutoBindProxy assigns the next proxy in order on import.
	AutoBindProxy bool `json:"auto_bind_proxy"`
	// PythonBin optionally overrides the worker interpreter (absolute path wins).
	PythonBin string `json:"python_bin,omitempty"`

	// BindCard runs Paddle card setup after the API key is created. It is
	// optional and non-fatal: a failed bind leaves the row Keyed with CardError.
	BindCard bool `json:"bind_card"`
	// CardLines is the card pool, one line per card:
	//   number----MM/YY----CVV[----cardholder[----postal]]
	CardLines []string `json:"card_lines,omitempty"`
	// Cardholder / CardCountry / CardPostal fill the Paddle billing form.
	Cardholder     string `json:"cardholder,omitempty"`
	CardCountry    string `json:"card_country,omitempty"`
	CardPostal     string `json:"card_postal,omitempty"`
	BindTimeoutSec int    `json:"bind_timeout_sec,omitempty"`

	// EntryURL is the promotion entry short link. The worker visits it first and
	// follows the redirect to /redeem?code=..., so the gift credit is attached
	// to the same session. Empty keeps the default link.
	EntryURL string `json:"entry_url,omitempty"`
	// PlatformBase / MailBase / RedeemPath override the official endpoints.
	// Empty keeps the defaults; setting them lets a run target a fixture.
	PlatformBase string `json:"platform_base,omitempty"`
	MailBase     string `json:"mail_base,omitempty"`
	RedeemPath   string `json:"redeem_path,omitempty"`
}

// DefaultSettings returns usable defaults matching the verified flow.
func DefaultSettings() Settings {
	return Settings{
		Concurrency:       2,
		MailTimeoutSec:    240,
		MailPollSec:       3,
		RequestTimeoutSec: 45,
		SiteKey:           "0x4AAAAAAFh6RSQt-8ocmVs5",
		TurnstileAction:   "magic-link-request",
		CaptchaAttempts:   3,
		EntryType:         "enter_service_domain",
		PromotionType:     "sales_promo_code",
		PromoCode:         "LNR-PW6Y-JAZD",
		RedeemPromo:       true,
		KeyName:           "liner-reg",
		EntryURL:          "https://hey.liner.com/azr7vwx",
		PaceScale:         1,
		BindCard:          true,
		Cardholder:        "timstone",
		CardCountry:       "US",
		CardPostal:        "94612",
		BindTimeoutSec:    150,
		AutoBindProxy:     true,
		RedeemPath:        "/redeem",
	}
}

const (
	MinConcurrency = 1
	MaxConcurrency = 10
)

type envelope struct {
	Version  int      `json:"version"`
	Rows     []Row    `json:"rows"`
	Settings Settings `json:"settings"`
}

// Store is a single plaintext JSON file.
type Store struct {
	mu       sync.Mutex
	path     string
	rows     []Row
	settings Settings
	dirty    bool
}

const storeVersion = 1

// Open loads (or creates) the store at path.
func Open(path string) (*Store, error) {
	s := &Store{path: path, settings: DefaultSettings()}
	buf, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, err
	}
	if len(buf) == 0 {
		return s, nil
	}
	var env envelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	s.rows = env.Rows
	s.settings = mergeSettings(env.Settings)
	// A previous process that stopped mid-run leaves rows in Running/Waiting/
	// Verified. No worker owns them anymore; mark them failed so the console can
	// offer a retry instead of leaving them stuck forever.
	for i := range s.rows {
		switch s.rows[i].Status {
		case Running, Waiting, Verified:
			s.rows[i].Status = Failed
			if s.rows[i].Error == "" {
				s.rows[i].Error = "服务重启中断，可重试"
			}
			s.dirty = true
		}
	}
	if s.dirty {
		if err := s.flushLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// mergeSettings fills zero fields from defaults so an older file still loads.
func mergeSettings(in Settings) Settings {
	def := DefaultSettings()
	if in.Concurrency == 0 {
		in.Concurrency = def.Concurrency
	}
	if in.MailTimeoutSec == 0 {
		in.MailTimeoutSec = def.MailTimeoutSec
	}
	if in.MailPollSec == 0 {
		in.MailPollSec = def.MailPollSec
	}
	if in.RequestTimeoutSec == 0 {
		in.RequestTimeoutSec = def.RequestTimeoutSec
	}
	if in.CaptchaAttempts == 0 {
		in.CaptchaAttempts = def.CaptchaAttempts
	}
	if in.SiteKey == "" {
		in.SiteKey = def.SiteKey
	}
	if in.TurnstileAction == "" {
		in.TurnstileAction = def.TurnstileAction
	}
	if in.EntryType == "" {
		in.EntryType = def.EntryType
	}
	if in.PromotionType == "" {
		in.PromotionType = def.PromotionType
	}
	if in.KeyName == "" {
		in.KeyName = def.KeyName
	}
	if in.PaceScale == 0 {
		in.PaceScale = def.PaceScale
	}
	if in.RedeemPath == "" {
		in.RedeemPath = def.RedeemPath
	}
	if in.EntryURL == "" {
		in.EntryURL = def.EntryURL
	}
	if in.Cardholder == "" {
		in.Cardholder = def.Cardholder
	}
	if in.CardCountry == "" {
		in.CardCountry = def.CardCountry
	}
	if in.CardPostal == "" {
		in.CardPostal = def.CardPostal
	}
	if in.BindTimeoutSec <= 0 {
		in.BindTimeoutSec = def.BindTimeoutSec
	}
	return in
}

// NewRow builds a queued row with a fresh ID and timestamps.
func NewRow(email string) Row {
	now := time.Now().UTC()
	return Row{
		ID:        newID(),
		Email:     email,
		Status:    Queued,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// List returns a copy of every row, oldest first.
func (s *Store) List() []Row {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Row, len(s.rows))
	copy(out, s.rows)
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Snapshot is an alias kept for the console's naming.
func (s *Store) Snapshot() []Row { return s.List() }

// Get returns one row by ID.
func (s *Store) Get(id string) (Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ID == id {
			return r, nil
		}
	}
	return Row{}, ErrNotFound
}

// Add inserts one row.
func (s *Store) Add(r Row) (Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(r)
}

// AddMany inserts rows, skipping duplicate emails.
func (s *Store) AddMany(rows []Row) (added []Row, errs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		got, aerr := s.addLocked(r)
		if aerr != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", r.Email, aerr))
			continue
		}
		added = append(added, got)
	}
	if len(added) > 0 {
		if ferr := s.flushLocked(); ferr != nil {
			return added, errs, ferr
		}
	}
	return added, errs, nil
}

func (s *Store) addLocked(r Row) (Row, error) {
	if r.Email == "" {
		return Row{}, ErrInvalid
	}
	for _, x := range s.rows {
		if equalFold(x.Email, r.Email) {
			return Row{}, fmt.Errorf("邮箱已存在")
		}
	}
	if r.ID == "" {
		r.ID = newID()
	}
	now := time.Now().UTC()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	s.rows = append(s.rows, r)
	s.dirty = true
	return r, nil
}

// Update mutates one row through fn.
func (s *Store) Update(id string, fn func(*Row) error) (Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		if s.rows[i].ID != id {
			continue
		}
		if err := fn(&s.rows[i]); err != nil {
			return s.rows[i], err
		}
		s.rows[i].UpdatedAt = time.Now().UTC()
		s.dirty = true
		return s.rows[i], nil
	}
	return Row{}, ErrNotFound
}

// Delete removes one row.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		if s.rows[i].ID == id {
			s.rows = append(s.rows[:i], s.rows[i+1:]...)
			s.dirty = true
			return nil
		}
	}
	return ErrNotFound
}

// ClearFinished drops every terminal row and reports how many went.
func (s *Store) ClearFinished() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.rows[:0]
	removed := 0
	for _, r := range s.rows {
		switch r.Status {
		case Keyed, Failed, Cancelled:
			removed++
		default:
			kept = append(kept, r)
		}
	}
	s.rows = kept
	if removed > 0 {
		s.dirty = true
	}
	return removed, nil
}

// Settings returns the current defaults.
func (s *Store) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// SaveSettings validates and stores the defaults.
func (s *Store) SaveSettings(in Settings) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Concurrency < MinConcurrency {
		in.Concurrency = MinConcurrency
	}
	if in.Concurrency > MaxConcurrency {
		in.Concurrency = MaxConcurrency
	}
	if in.MailTimeoutSec <= 0 {
		in.MailTimeoutSec = 240
	}
	if in.MailPollSec <= 0 {
		in.MailPollSec = 3
	}
	if in.RequestTimeoutSec <= 0 {
		in.RequestTimeoutSec = 45
	}
	if in.CaptchaAttempts <= 0 {
		in.CaptchaAttempts = 3
	}
	if in.PaceScale < 0 {
		in.PaceScale = 0
	}
	in = mergeSettings(in)
	s.settings = in
	s.dirty = true
	return in, nil
}

// Flush writes the store to disk.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushLocked()
}

func (s *Store) flushLocked() error {
	if !s.dirty {
		return nil
	}
	env := envelope{Version: storeVersion, Rows: s.rows, Settings: s.settings}
	buf, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func newID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
