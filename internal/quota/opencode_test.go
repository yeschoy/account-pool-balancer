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

func TestOpenCodeLateCredentialReadCannotRestoreOldPermissions(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/models":
			id := "new-model"
			if strings.Contains(key, "old-key") {
				id = "old-model"
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, id)
		case "/cap":
			fmt.Fprint(w, `{"opencode-go":{"npm":"@ai-sdk/openai-compatible","models":{"old-model":{},"new-model":{}}}}`)
		case "/v1/usage":
			fmt.Fprint(w, `{"usage":{"rolling":{"status":"ok","percent":5,"resetsAt":"2099-01-01T00:00:00Z"},"weekly":{"status":"ok","percent":10,"resetsAt":"2099-02-01T00:00:00Z"},"monthly":{"status":"ok","percent":20,"resetsAt":"2099-03-01T00:00:00Z"}}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer up.Close()
	c := config.Default()
	c.OpenCode.Enabled = true
	c.OpenCode.GoBase = up.URL + "/v1"
	c.OpenCode.CapabilitiesURL = up.URL + "/cap"
	c.Accounts = []config.Account{{ID: "a", Provider: config.ProviderOpenCodeGo, RuntimeKey: "old-key-123", Enabled: true}}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[config.Config]
	current.Store(c)
	p := NewPoller(current.Load, func(string) *http.Client { return up.Client() })
	var updates atomic.Int32
	p.OnUpdate = func(string) { updates.Add(1) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.RefreshNow(ctx, c.Accounts[0]) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("old read not started")
	}
	next := c.Clone()
	next.Revision++
	next.Accounts[0].RuntimeKey = "new-key-123"
	current.Store(next)
	p.Forget("a")
	once.Do(func() { close(release) })
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if p.View("a") != nil || updates.Load() != 0 {
		t.Fatal("late old-key data restored permissions")
	}
	if err := p.RefreshNow(ctx, next.Accounts[0]); err != nil {
		t.Fatal(err)
	}
	snap := p.Get("a")
	if snap == nil || !snap.Catalog["new-model"] || snap.Catalog["old-model"] || snap.OpenCode.Source != OpenCodeSource(next, next.Accounts[0]) {
		t.Fatal("new key polluted by old catalog")
	}
	all := p.All()
	all["a"].Catalog["fake"] = true
	delete(all["a"].OpenCode.Models, "new-model")
	if p.View("a").Catalog["fake"] || p.View("a").OpenCode.Models["new-model"].Protocol == "" {
		t.Fatal("reader mutation changed immutable snapshot")
	}
}

func TestOpenCodeNoteModelDoesNotReschedule(t *testing.T) {
	c := config.Default()
	c.OpenCode.Enabled = true
	c.Accounts = []config.Account{
		{ID: "go1", Provider: config.ProviderOpenCodeGo, RuntimeKey: "go-secret-key-123", Enabled: true},
		{ID: "od1", Provider: config.ProviderOpenDesign, RuntimeKey: "sk-amr-od-key", Enabled: true},
	}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	p := NewPoller(func() *config.Config { return c }, nil)
	future := time.Now().Add(time.Hour)
	p.Load(map[string]*Snapshot{
		"go1": {Catalog: map[string]bool{"m": true}},
		"od1": {Catalog: map[string]bool{"m": true}},
	})
	p.mu.Lock()
	p.snaps["go1"].NextAt = future
	p.snaps["od1"].NextAt = future
	p.mu.Unlock()
	p.NoteModel("brand-new-model")
	if !p.View("go1").NextAt.Equal(future) {
		t.Fatalf("NoteModel rescheduled OpenCode Go account: %v", p.View("go1").NextAt)
	}
	if p.View("od1").NextAt.Equal(future) {
		t.Fatal("NoteModel did not reschedule OpenDesign account")
	}
}

func TestOpenCodeGoQuotaPollingRespectsIndependentConfigAndInterval(t *testing.T) {
	var usageCalls atomic.Int32
	var odCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"m1"}]}`)
		case "/cap":
			fmt.Fprint(w, `{"opencode-go":{"npm":"@ai-sdk/openai-compatible","models":{"m1":{}}}}`)
		case "/v1/usage":
			usageCalls.Add(1)
			fmt.Fprint(w, `{"usage":{"rolling":{"status":"ok","percent":7,"resetsAt":"2099-01-01T00:00:00Z"},"weekly":{"status":"ok","percent":16,"resetsAt":"2099-02-01T00:00:00Z"},"monthly":{"status":"ok","percent":8,"resetsAt":"2099-03-01T00:00:00Z"}}}`)
		default:
			odCalls.Add(1)
			w.WriteHeader(404)
		}
	}))
	defer up.Close()

	c := config.Default()
	c.Quota = config.Quota{Enabled: false, IntervalSec: 60, Concurrency: 2, StaleSec: 900}
	c.OpenCode.Enabled = true
	c.OpenCode.RefreshSec = 600
	c.OpenCode.GoBase = up.URL + "/v1"
	c.OpenCode.CapabilitiesURL = up.URL + "/cap"
	goQ := config.Quota{Enabled: true, IntervalSec: 300, Concurrency: 2, StaleSec: 900}
	c.OpenCode.GoQuota = &goQ
	c.Upstream.RuntimeBase = up.URL + "/od"
	c.Upstream.ControlBase = up.URL + "/od"
	c.Accounts = []config.Account{
		{ID: "go1", Provider: config.ProviderOpenCodeGo, RuntimeKey: "go-key-1234", Enabled: true},
		{ID: "od1", Provider: config.ProviderOpenDesign, RuntimeKey: "sk-amr-od-key", Enabled: true},
	}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[config.Config]
	current.Store(c)
	p := NewPoller(current.Load, func(string) *http.Client { return up.Client() })

	// 1. Even with global quota.enabled=false, poller dispatches opencode-go automatically and skips opendesign.
	p.dispatch(context.Background())
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap := p.View("go1"); snap != nil && snap.OpenCode != nil && !snap.OpenCode.UsageAt.IsZero() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap := p.View("go1")
	if snap == nil || snap.OpenCode == nil || snap.OpenCode.UsageAt.IsZero() {
		t.Fatal("opencode-go was not polled automatically when global quota.enabled=false")
	}
	if odCalls.Load() != 0 {
		t.Fatalf("legacy opendesign account should not poll when global quota.enabled=false, got %d calls", odCalls.Load())
	}
	waitDur := time.Until(snap.NextAt)
	if waitDur < 280*time.Second || waitDur > 310*time.Second {
		t.Fatalf("expected NextAt ~300s (goQuota.intervalSec), got %v", waitDur)
	}
	if usageCalls.Load() != 1 {
		t.Fatalf("expected 1 usage call, got %d", usageCalls.Load())
	}

	// 2. Two minutes later (< 300s interval): non-forced fetch must NOT re-hit /usage.
	p.mu.Lock()
	p.snaps["go1"].OpenCode.UsageAt = time.Now().Add(-2 * time.Minute)
	p.mu.Unlock()
	if err := p.fetchOpenCode(context.Background(), c, c.Accounts[0]); err != nil {
		t.Fatal(err)
	}
	if usageCalls.Load() != 1 {
		t.Fatalf("usage polled before 300s interval elapsed: calls=%d", usageCalls.Load())
	}

	// 3. Six minutes later (>= 300s interval): non-forced fetch MUST re-hit /usage.
	p.mu.Lock()
	p.snaps["go1"].OpenCode.UsageAt = time.Now().Add(-6 * time.Minute)
	p.mu.Unlock()
	if err := p.fetchOpenCode(context.Background(), c, c.Accounts[0]); err != nil {
		t.Fatal(err)
	}
	if usageCalls.Load() != 2 {
		t.Fatalf("usage did not poll after 300s interval elapsed: calls=%d", usageCalls.Load())
	}

	// 4. Disabling opencode.goQuota stops automatic polling even when NextAt is past due.
	next := c.Clone()
	off := config.Quota{Enabled: false, IntervalSec: 300, Concurrency: 2, StaleSec: 900}
	next.OpenCode.GoQuota = &off
	current.Store(next)
	p.mu.Lock()
	p.snaps["go1"].NextAt = time.Now().Add(-time.Minute)
	p.snaps["go1"].OpenCode.UsageAt = time.Now().Add(-10 * time.Minute)
	p.mu.Unlock()
	p.dispatch(context.Background())
	time.Sleep(50 * time.Millisecond)
	if usageCalls.Load() != 2 {
		t.Fatalf("opencode-go polled despite goQuota.enabled=false: calls=%d", usageCalls.Load())
	}
}

func TestOpenCodeGoBanDetectionAndRecovery(t *testing.T) {
	var mode atomic.Int32 // 0 = usage 403 banned, 1 = usage 500 transient, 2 = 200 ok, 3 = models 403 suspended
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if mode.Load() == 3 {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":{"code":"account_suspended","message":"account has been suspended"}}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"m1"}]}`)
		case "/cap":
			fmt.Fprint(w, `{"opencode-go":{"npm":"@ai-sdk/openai-compatible","models":{"m1":{}}}}`)
		case "/v1/usage":
			switch mode.Load() {
			case 0:
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":{"code":"account_banned","message":"Your account has been banned"}}`)
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `upstream error`)
			default:
				fmt.Fprint(w, `{"usage":{"rolling":{"status":"ok","percent":5,"resetsAt":"2099-01-01T00:00:00Z"},"weekly":{"status":"ok","percent":10,"resetsAt":"2099-02-01T00:00:00Z"},"monthly":{"status":"ok","percent":20,"resetsAt":"2099-03-01T00:00:00Z"}}}`)
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer up.Close()

	c := config.Default()
	c.OpenCode.Enabled = true
	c.OpenCode.GoBase = up.URL + "/v1"
	c.OpenCode.CapabilitiesURL = up.URL + "/cap"
	c.Accounts = []config.Account{{ID: "go1", Provider: config.ProviderOpenCodeGo, RuntimeKey: "go-key-1234", Enabled: true}}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	p := NewPoller(func() *config.Config { return c }, func(string) *http.Client { return up.Client() })
	ctx := context.Background()

	// 1. /v1/usage returns 403 account_banned -> snapshot marked Banned with backoff >= 30m.
	mode.Store(0)
	_ = p.RefreshNow(ctx, c.Accounts[0])
	snap := p.View("go1")
	if snap == nil || snap.OpenCode == nil || !snap.OpenCode.Banned || snap.OpenCode.BanCode != "account_banned" || snap.OpenCode.BanStatus != 403 {
		t.Fatalf("expected OpenCode.Banned from /v1/usage 403, got %+v", snap)
	}
	if time.Until(snap.NextAt) < 25*time.Minute {
		t.Fatalf("expected >=30m backoff for banned account, got %v", time.Until(snap.NextAt))
	}

	// 2. Subsequent transient 500 must NOT erase Banned.
	mode.Store(1)
	_ = p.RefreshNow(ctx, c.Accounts[0])
	snap = p.View("go1")
	if snap == nil || snap.OpenCode == nil || !snap.OpenCode.Banned {
		t.Fatalf("transient 500 erased confirmed ban: %+v", snap)
	}

	// 3. Subsequent fresh 200 OK clears Banned.
	mode.Store(2)
	if err := p.RefreshNow(ctx, c.Accounts[0]); err != nil {
		t.Fatalf("expected 200 recovery to succeed: %v", err)
	}
	snap = p.View("go1")
	if snap == nil || snap.OpenCode == nil || snap.OpenCode.Banned {
		t.Fatalf("200 OK did not clear ban: %+v", snap)
	}

	// 4. /v1/models returning 403 account_suspended marks Banned; ClearOpenCodeBan clears it.
	mode.Store(3)
	_ = p.RefreshNow(ctx, c.Accounts[0])
	snap = p.View("go1")
	if snap == nil || snap.OpenCode == nil || !snap.OpenCode.Banned || snap.OpenCode.BanCode != "account_suspended" {
		t.Fatalf("expected OpenCode.Banned from /v1/models 403, got %+v", snap)
	}
	p.ClearOpenCodeBan("go1")
	snap = p.View("go1")
	if snap == nil || snap.OpenCode == nil || snap.OpenCode.Banned {
		t.Fatalf("ClearOpenCodeBan did not clear ban: %+v", snap)
	}
}
