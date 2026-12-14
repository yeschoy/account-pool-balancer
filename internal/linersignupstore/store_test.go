package linersignupstore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreRoundTripAndDedupe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "liner-signup.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a := NewRow("a@example.com")
	a.MailboxURL = "https://mail/a"
	b := NewRow("b@example.com")
	b.MailboxURL = "https://mail/b"
	added, errs, err := st.AddMany([]Row{a, b, NewRow("A@example.com")})
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 2 || len(errs) != 1 {
		t.Fatalf("added=%d errs=%d", len(added), len(errs))
	}
	if _, err := st.Update(added[0].ID, func(r *Row) error {
		r.Status = Keyed
		r.APIKey = "sk_test"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	set := st.Settings()
	set.Concurrency = 4
	set.ProxyPool = []string{"socks5://u:p@h:1"}
	set.CaptchaToken = "tok"
	set.RedeemPromo = false
	if _, err := st.SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm=%v err=%v", fi.Mode().Perm(), err)
	}
	next, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rows := next.List()
	if len(rows) != 2 || rows[0].APIKey != "sk_test" || rows[0].Status != Keyed {
		t.Fatalf("rows=%+v", rows)
	}
	got := next.Settings()
	if got.Concurrency != 4 || len(got.ProxyPool) != 1 || got.CaptchaToken != "tok" || got.RedeemPromo ||
		got.EntryURL != "https://hey.liner.com/azr7vwx" {
		t.Fatalf("settings=%+v", got)
	}
	removed, err := next.ClearFinished()
	if err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
}

func TestOpenResetsInterruptedRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "liner-signup.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRow("busy@example.com")
	r.MailboxURL = "https://mail/busy"
	r.Status = Running
	if _, err := st.Add(r); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	next, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := next.Get(r.ID)
	if got.Status != Failed || got.Error == "" {
		t.Fatalf("interrupted row not reset: %+v", got)
	}
}
