package quota

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
)

// wsUpstream counts budget requests and answers as one workspace per key token.
type wsUpstream struct {
	calls  atomic.Int32
	whoami atomic.Int32
	budget atomic.Int32
	reset  string
	mu     sync.Mutex
	fail   bool
}

func (u *wsUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	u.reset = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		failing := u.fail
		u.mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		u.calls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/vibe/whoami"):
			u.whoami.Add(1)
			fmt.Fprint(w, `{"plan_type":"API","plan_name":"EDU","customer_id":"11111111-2222-3333-4444-555555555555"}`)
		case r.URL.Path == "/v1/billing/budget":
			u.budget.Add(1)
			fmt.Fprintf(w, `{"api_budget":{"initial_budget":30,"usage_percentage":25,"currency":"USD","reset_at":%q,"payg_enabled":false}}`, u.reset)
		case r.URL.Path == "/v1/billing/subscription":
			fmt.Fprint(w, `{"plan_name":"EDU","payg_enabled":false}`)
		default:
			fmt.Fprintf(w, `{"data":[{"id":"mistral-large-4-0","enabled":true}],"base_model_id":"mistral-large-4-0","currency":"USD","reset_at":%q}`, u.reset)
		}
	}))
	return srv
}

func wsConfig(t *testing.T, base string, ids ...string) *config.Config {
	cfg := config.Default()
	cfg.Mistral.BaseURL = base + "/v1"
	cfg.Accounts = nil
	for _, id := range ids {
		cfg.Accounts = append(cfg.Accounts, config.Account{ID: id, Provider: config.ProviderMistral, Group: config.MistralGroup, RuntimeKey: "mstrl_" + id, Enabled: true})
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Sibling keys of one workspace must not spend their own three requests on
// numbers another key just fetched; the read is shared for the TTL.
func TestMistralWorkspaceBudgetSharedWithinTTL(t *testing.T) {
	u := &wsUpstream{}
	srv := u.start(t)
	defer srv.Close()
	cfg := wsConfig(t, srv.URL, "k1", "k2")
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })

	if err := p.RefreshNow(context.Background(), cfg.Accounts[0]); err != nil {
		t.Fatal(err)
	}
	firstWhoami, firstBudget := u.whoami.Load(), u.budget.Load()
	if err := p.RefreshNow(context.Background(), cfg.Accounts[1]); err != nil {
		t.Fatal(err)
	}
	if d := u.budget.Load() - firstBudget; d != 0 {
		t.Fatalf("sibling read the budget endpoint %d extra times, want 0", d)
	}
	if d := u.whoami.Load() - firstWhoami; d != 0 {
		t.Fatalf("sibling read whoami %d extra times, want 0", d)
	}
	b := p.Get("k2").Mistral
	if b == nil || b.Org != "11111111-2222-3333-4444-555555555555" || b.Budget == nil || b.Budget.Remaining != 22.5 {
		t.Fatalf("adopted state = %+v", b)
	}
	if src := p.Get("k2").Mistral.Source; src == "" {
		t.Fatal("adopted read lost its source")
	}
	// the adopting key writes its own snapshot; the owner's stays intact
	if p.Get("k1").Mistral == nil || p.Get("k1").Mistral.Budget.Total != 30 {
		t.Fatal("owner snapshot changed")
	}
}

// Without a sibling read, and after the TTL, a key reads for itself.
func TestMistralWorkspaceBudgetExpires(t *testing.T) {
	u := &wsUpstream{}
	srv := u.start(t)
	defer srv.Close()
	cfg := wsConfig(t, srv.URL, "k1", "k2")
	ttl := 1
	cfg.Mistral.WorkspaceQuotaTTLSec = &ttl
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })
	if err := p.RefreshNow(context.Background(), cfg.Accounts[0]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	before := u.calls.Load()
	if err := p.RefreshNow(context.Background(), cfg.Accounts[1]); err != nil {
		t.Fatal(err)
	}
	if u.calls.Load() == before {
		t.Fatal("expired workspace read was still reused")
	}
}

// A failed read is never shared: the second key must really try.
func TestMistralWorkspaceBudgetFailureNotShared(t *testing.T) {
	u := &wsUpstream{}
	srv := u.start(t)
	defer srv.Close()
	cfg := wsConfig(t, srv.URL, "k1", "k2")
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })
	u.mu.Lock()
	u.fail = true
	u.mu.Unlock()
	if err := p.RefreshNow(context.Background(), cfg.Accounts[0]); err == nil {
		t.Fatal("expected failure")
	}
	u.mu.Lock()
	u.fail = false
	u.mu.Unlock()
	if err := p.RefreshNow(context.Background(), cfg.Accounts[1]); err != nil {
		t.Fatal(err)
	}
	if p.Get("k2").Mistral == nil || p.Get("k2").Mistral.Budget == nil {
		t.Fatal("second key did not record its own read")
	}
}

// An older workspace record never overrides a read a key already holds.
func TestMistralWorkspaceBudgetNeverGoesBackwards(t *testing.T) {
	p := NewPoller(func() *config.Config { return config.Default() }, func(string) *http.Client { return http.DefaultClient })
	now := time.Now()
	stale := &MistralState{Org: "ws", KeyType: "API", Budget: &MistralBudget{Total: 1, Remaining: 1, Currency: "USD"}}
	newer := &MistralState{Org: "ws", KeyType: "API", Budget: &MistralBudget{Total: 30, Remaining: 22.5, Currency: "USD"}}
	p.snaps["k"] = &Snapshot{Mistral: &MistralState{Org: "ws", Source: "s", CheckedAt: now, Budget: newer.Budget}}
	p.wsQuota["ws"] = wsQuotaRead{state: stale, owner: "other", source: "s", at: now.Add(-time.Minute)}
	if got, ok := p.workspaceBudget("k", "ws", time.Hour, false); ok {
		t.Fatalf("reused an older read: %+v", got)
	}
}

// Concurrent due siblings must not each read the workspace.
func TestMistralWorkspaceBudgetCoalescesConcurrentReads(t *testing.T) {
	u := &wsUpstream{}
	srv := u.start(t)
	defer srv.Close()
	cfg := wsConfig(t, srv.URL, "k1", "k2", "k3", "k4")
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })
	var wg sync.WaitGroup
	for _, a := range cfg.Accounts {
		wg.Add(1)
		go func(a config.Account) {
			defer wg.Done()
			_ = p.RefreshNow(context.Background(), a)
		}(a)
	}
	wg.Wait()
	// A genuine budget read is one whoami and one budget call; a second flight
	// is legitimate only after the first landed, and then adds nothing.
	if got := u.budget.Load(); got > 2 {
		t.Fatalf("budget endpoint read %d times for one workspace, want <= 2", got)
	}
	for _, id := range []string{"k1", "k2", "k3", "k4"} {
		if s := p.Get(id).Mistral; s == nil || s.Budget == nil {
			t.Fatalf("%s ended without a budget", id)
		}
	}
}

// A forced refresh of a key whose workspace already has a recent read must
// not spend the three budget requests again.
func TestMistralWorkspaceForcedRefreshReuses(t *testing.T) {
	u := &wsUpstream{}
	srv := u.start(t)
	defer srv.Close()
	cfg := wsConfig(t, srv.URL, "k1", "k2")
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })
	for _, a := range cfg.Accounts {
		if err := p.RefreshNow(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	before := u.budget.Load()
	for _, a := range cfg.Accounts {
		if err := p.RefreshNow(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	if d := u.budget.Load() - before; d != 0 {
		t.Fatalf("second forced pass read the budget %d times, want 0", d)
	}
}

// A key holding a different reading of the same workspace must not be told its
// budget is current: that suppressed a real read and preserved a stale value.
func TestMistralWorkspaceFreshRequiresSameAmounts(t *testing.T) {
	p := NewPoller(func() *config.Config { return config.Default() }, func(string) *http.Client { return http.DefaultClient })
	now := time.Now()
	record := &MistralState{Org: "ws", KeyType: "API", Budget: &MistralBudget{Total: 25.5, UsedPercent: 90.94, Remaining: 2.31, Currency: "EUR"}}
	p.wsQuota["ws"] = wsQuotaRead{state: record, owner: "other", source: "s", at: now}
	// same workspace, different amounts, and a newer timestamp
	p.snaps["k"] = &Snapshot{Mistral: &MistralState{Org: "ws", CheckedAt: now.Add(time.Second),
		Budget: &MistralBudget{Total: 25.5, UsedPercent: 0, Remaining: 25.5, Currency: "EUR"}}}
	if p.workspaceFreshFor("k", config.Default(), "s", p.snaps["k"].Mistral.CheckedAt, now) {
		t.Fatal("a different reading was reported as the shared record")
	}
	// the identical reading is the record, and may be reused
	p.snaps["k"].Mistral.Budget = record.clone().Budget
	if !p.workspaceFreshFor("k", config.Default(), "s", p.snaps["k"].Mistral.CheckedAt, now) {
		t.Fatal("the identical reading should count as the shared record")
	}
}

// When a Studio (API) key refreshes a shared workspace, its stale Vibe (CHAT)
// sibling must adopt the fresh budget amounts and timestamp without spending an
// extra upstream read and without losing its own CHAT keyType/plan.
func TestMistralWorkspaceReuseUpdatesSiblingTimestampAndPreservesKeyType(t *testing.T) {
	reset := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	var whoamiCalls, budgetCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/vibe/whoami"):
			whoamiCalls.Add(1)
			fmt.Fprint(w, `{"plan_type":"API","plan_name":"Free","customer_id":"ws-shared-1"}`)
		case r.URL.Path == "/v1/billing/budget":
			budgetCalls.Add(1)
			fmt.Fprintf(w, `{"api_budget":{"initial_budget":30,"usage_percentage":10,"currency":"USD","reset_at":%q,"payg_enabled":false},"vibe_budget":{"initial_budget":300,"usage_percentage":20,"currency":"USD","reset_at":%q,"payg_enabled":false}}`, reset, reset)
		case r.URL.Path == "/v1/billing/subscription":
			fmt.Fprint(w, `{"plan_name":"Pro","payg_enabled":false,"vibe_payg_enabled":false}`)
		default:
			fmt.Fprint(w, `{"data":[{"id":"deepseek-v4-1-flash-1017","enabled":true}]}`)
		}
	}))
	defer srv.Close()

	cfg := wsConfig(t, srv.URL, "studio", "vibe")
	zero := 0
	cfg.Mistral.ModelSyncSec = &zero
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })

	// Seed a stale CHAT snapshot for the Vibe sibling (from 2 hours ago, with an
	// old transient error and outdated vibe remaining).
	old := time.Now().Add(-2 * time.Hour)
	vibeSrc := ResponseBindingSource(cfg, cfg.Accounts[1])
	p.store("vibe", &Snapshot{
		CatalogSource: vibeSrc,
		Catalog:       map[string]bool{"deepseek-v4-1-flash-1017": true},
		CatalogAt:     old,
		Mistral: &MistralState{
			Source:     vibeSrc,
			Org:        "ws-shared-1",
			KeyType:    "CHAT",
			Plan:       "Pro",
			Budget:     &MistralBudget{Total: 30, Remaining: 30, Currency: "USD", ResetsAt: time.Now().Add(24 * time.Hour)},
			VibeBudget: &MistralBudget{Total: 300, Remaining: 300, Currency: "USD", ResetsAt: time.Now().Add(24 * time.Hour)},
			At:         old,
			CheckedAt:  old,
			Error:      "Mistral 账号类型读取失败: HTTP 429",
			Failures:   1,
		},
	})

	// Studio key performs the fresh workspace read.
	if err := p.fetchMistral(context.Background(), cfg, cfg.Accounts[0], false); err != nil {
		t.Fatal(err)
	}
	if whoamiCalls.Load() != 1 || budgetCalls.Load() != 1 {
		t.Fatalf("studio read calls: whoami=%d budget=%d, want 1/1", whoamiCalls.Load(), budgetCalls.Load())
	}

	// Vibe sibling runs its periodic poll within WorkspaceQuotaTTL.
	if err := p.fetchMistral(context.Background(), cfg, cfg.Accounts[1], false); err != nil {
		t.Fatal(err)
	}
	if whoamiCalls.Load() != 1 || budgetCalls.Load() != 1 {
		t.Fatalf("vibe sibling spent extra upstream calls: whoami=%d budget=%d", whoamiCalls.Load(), budgetCalls.Load())
	}
	got := p.Get("vibe")
	if !got.FreshMistral(time.Now(), 15*time.Minute) {
		t.Fatalf("vibe sibling stayed stale after workspace reuse: at=%v err=%q", got.Mistral.At, got.Mistral.Error)
	}
	if got.Mistral.KeyType != "CHAT" || got.Mistral.Plan != "Pro" {
		t.Fatalf("workspace reuse clobbered per-key identity: keyType=%q plan=%q", got.Mistral.KeyType, got.Mistral.Plan)
	}
	if got.Mistral.VibeBudget == nil || got.Mistral.VibeBudget.Remaining != 240 || got.Mistral.Budget.Remaining != 27 {
		t.Fatalf("vibe sibling did not adopt fresh amounts: api=%+v vibe=%+v", got.Mistral.Budget, got.Mistral.VibeBudget)
	}
	if !got.Mistral.ReusedFromWorkspace || got.Mistral.Error != "" || got.Mistral.Failures != 0 {
		t.Fatalf("unexpected reuse state: %+v", got.Mistral)
	}
}

// Background Mistral polling must skip disabled accounts and dispatch the most
// overdue / never-polled accounts first so tail accounts are never starved.
func TestMistralPollerSkipsDisabledAndPreventsTailStarvation(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	reset := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			started <- strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"deepseek-v4-1-flash-1017","enabled":true}]}`)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/vibe/whoami"):
			fmt.Fprint(w, `{"plan_type":"CHAT","plan_name":"Pro","customer_id":"ws-tail"}`)
		case r.URL.Path == "/v1/billing/budget":
			fmt.Fprintf(w, `{"api_budget":{"initial_budget":15,"usage_percentage":0,"currency":"USD","reset_at":%q,"payg_enabled":false}}`, reset)
		default:
			fmt.Fprint(w, `{"plan_name":"Pro","payg_enabled":false}`)
		}
	}))
	defer srv.Close()

	cfg := wsConfig(t, srv.URL, "disabled", "head", "tail")
	cfg.Accounts[0].Enabled = false
	q := config.Quota{Enabled: true, IntervalSec: 300, Concurrency: 1, StaleSec: 900}
	cfg.Mistral.Quota = &q
	p := NewPoller(func() *config.Config { return cfg }, func(string) *http.Client { return srv.Client() })

	// head was polled recently and is just 1m overdue; tail has never been polled (NextAt zero).
	p.store("head", &Snapshot{NextAt: time.Now().Add(-time.Minute)})

	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); p.workers.Wait() }()
	p.dispatch(ctx)

	select {
	case key := <-started:
		if key != "mstrl_tail" {
			close(release)
			t.Fatalf("first dispatched key = %q, want mstrl_tail (disabled skipped, never-polled tail prioritized)", key)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("no worker started")
	}
	close(release)
	p.workers.Wait()

	// Manual urgent refresh still works on a disabled Mistral account.
	p.mu.Lock()
	p.urgent["disabled"] = true
	p.mu.Unlock()
	p.dispatch(ctx)
	p.workers.Wait()
	if s := p.Get("disabled"); s == nil || s.Mistral == nil {
		t.Fatal("manual urgent refresh did not run for disabled Mistral account")
	}
}
