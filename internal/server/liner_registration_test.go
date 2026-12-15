package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"account-pool-balancer/internal/linersignupstore"
)

func TestParseLinerLines(t *testing.T) {
	text := strings.Join([]string{
		"a@icloud.com----https://icloud.mida.vip/messages/a%40icloud.com?token=t1",
		"b@icloud.com\thttps://icloud.mida.vip/messages/b%40icloud.com?token=t2",
		"c@icloud.com https://icloud.mida.vip/messages/c%40icloud.com?token=t3",
		"",
		"# comment",
		"a@icloud.com----https://icloud.mida.vip/messages/a%40icloud.com?token=dup",
		"bad-line-without-mailbox",
		"d@icloud.com----",
	}, "\n")
	got, errs := parseLinerLines(text)
	if len(got) != 3 {
		t.Fatalf("want 3 parsed, got %d: %+v (errs=%v)", len(got), got, errs)
	}
	if got[0].Email != "a@icloud.com" || !strings.Contains(got[0].MailboxURL, "token=t1") {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].Email != "b@icloud.com" || got[2].Email != "c@icloud.com" {
		t.Errorf("tab/space lines = %+v", got[1:])
	}
	if len(errs) != 2 {
		t.Errorf("want 2 bad-line errors, got %v", errs)
	}
}

func TestAssignLinerProxiesPinsExisting(t *testing.T) {
	pool := []string{"socks5://u:p@h1:1", "socks5://u:p@h2:1"}
	existing := []linersignupstore.Row{
		{ID: "old", ProxyURL: pool[0]},
	}
	targets := []linersignupstore.Row{
		{ID: "pinned", ProxyURL: pool[1]},
		{ID: "new1"},
		{ID: "new2"},
	}
	got := assignLinerProxies(existing, targets, pool)
	if _, ok := got["pinned"]; ok {
		t.Fatal("pinned row rebound")
	}
	if got["new1"] != pool[1] {
		t.Errorf("least loaded proxy = %q, want %q", got["new1"], pool[1])
	}
	if got["new2"] == "" {
		t.Error("new2 unbound")
	}
}

func TestLinerManagerRunsWorkerContract(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	dir := t.TempDir()
	worker := filepath.Join(dir, "fake_worker.py")
	script := `import sys, json
job = json.load(sys.stdin)
print("STAGE captcha 获取 token", file=sys.stderr)
print("STAGE mail_wait 等待邮件", file=sys.stderr)
print("STAGE key 创建 Key", file=sys.stderr)
print(json.dumps({
  "ok": True, "email": job["email"], "api_key": "sk_live_testkey",
  "key_id": "key_1", "key_name": job.get("key_name", "liner-reg"),
  "user_id": "usr_1", "account_id": "acct_1", "team_id": "acct_1",
  "balance": 20000000, "balance_display": "$20.000000",
  "promo": {"amount": 20000000, "amountDisplay": "$20.000000", "label": "Test Promo",
            "expiresAt": "2026-12-28T00:00:00Z"},
  "promo_error": "", "refresh_token": "rt", "access_token": "at",
  "card_bound": True, "card_type": "mastercard", "card_last4": "1879",
  "card_error": "", "bonus_state": "OFFER",
  "egress_ip": job.get("entry_url", ""), "stage": "done", "error": ""
}))
`
	if err := os.WriteFile(worker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LINER_WORKER", worker)

	st, err := linersignupstore.Open(filepath.Join(dir, "liner-signup.json"))
	if err != nil {
		t.Fatal(err)
	}
	row := linersignupstore.NewRow("u@example.com")
	row.MailboxURL = "https://mail.example/messages/u%40example.com?token=t"
	if _, err := st.Add(row); err != nil {
		t.Fatal(err)
	}
	set := linersignupstore.DefaultSettings()
	set.PythonBin = py
	if _, err := st.SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	m := &linerManager{store: st, base: context.Background(), running: map[string]context.CancelFunc{}}
	n, err := m.startRows([]string{row.ID}, 1, set)
	if err != nil || n != 1 {
		t.Fatalf("started=%d err=%v", n, err)
	}
	m.wg.Wait()
	got, err := st.Get(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != linersignupstore.Keyed || got.APIKey != "sk_live_testkey" ||
		got.BalanceDisplay != "$20.000000" || got.PromoDisplay != "$20.000000" ||
		got.RefreshToken != "rt" || got.EgressIP != "https://hey.liner.com/azr7vwx" {
		t.Fatalf("row = %+v", got)
	}
	if got.KeyID != "key_1" || got.UserID != "usr_1" || got.AccountID != "acct_1" {
		t.Fatalf("ids lost: %+v", got)
	}
	if !got.CardBound || got.CardType != "mastercard" || got.CardLast4 != "1879" ||
		got.BonusState != "OFFER" || got.CardError != "" {
		t.Fatalf("card state lost: %+v", got)
	}
	if len(m.Logs()) == 0 {
		t.Fatal("no progress logs captured")
	}
	// A keyed row must not be replayed into a second Key.
	n, err = m.startRows([]string{row.ID}, 1, set)
	if err != nil || n != 0 {
		t.Fatalf("keyed row restarted: %d %v", n, err)
	}
}

func TestLinerCardHelpers(t *testing.T) {
	lines := normalizeCardLines([]string{
		"  ",
		"# comment",
		"5378727166231879----12/28----034----timstone----94612",
		"5378727166231879----12/28----034----timstone----94612",
		"4633433883347213----05/28----913",
	})
	if len(lines) != 2 {
		t.Fatalf("normalized = %v", lines)
	}
	masks := linerCardMasks(lines)
	if len(masks) != 2 || masks[0] != "****1879" || masks[1] != "****7213" {
		t.Fatalf("masks = %v", masks)
	}
	a := linerCardForRow(lines, "row-1")
	b := linerCardForRow(lines, "row-1")
	if a != b || a == "" {
		t.Fatalf("assignment not deterministic: %q %q", a, b)
	}
	if linerCardForRow(nil, "row-1") != "" {
		t.Fatal("empty pool should yield empty card")
	}
}

func TestParseLinerLinesDryRunAndSettings(t *testing.T) {
	text := "u@icloud.com----https://x/messages/u%40icloud.com?token=abc\n"
	got, errs := parseLinerLines(text)
	if len(got) != 1 || len(errs) != 0 {
		t.Fatalf("got=%+v errs=%v", got, errs)
	}
	if got[0].MailboxURL != "https://x/messages/u%40icloud.com?token=abc" {
		t.Fatal("mailbox url corrupted")
	}
}
