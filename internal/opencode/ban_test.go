package opencode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClassifyBan(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantBan  bool
		wantCode string
	}{
		{"403 account_banned code", 403, `{"error":{"code":"account_banned","message":"Account banned"}}`, true, "account_banned"},
		{"403 account_suspended code", 403, `{"error":{"code":"account_suspended","message":"Suspended"}}`, true, "account_suspended"},
		{"401 account disabled phrase", 401, `{"error":{"message":"Your account has been disabled"}}`, true, "account_disabled"},
		{"403 access suspended phrase", 403, `access has been suspended due to abuse`, true, "account_suspended"},
		{"403 api key owner banned", 403, `{"error":{"code":"forbidden_api_key","message":"api key owner banned"}}`, true, "owner_banned"},
		{"403 terminated phrase", 403, `{"error":{"message":"This account has been terminated"}}`, true, "account_terminated"},
		{"403 generic model permission NOT ban", 403, `{"error":{"message":"model permission denied"}}`, false, ""},
		{"403 policy_violation NOT ban", 403, `{"error":{"code":"policy_violation","message":"content blocked"}}`, false, ""},
		{"403 FreeTierError NOT ban", 403, `{"error":{"type":"FreeTierError","message":"abusive traffic"}}`, false, ""},
		{"429 rate limit NOT ban", 429, `{"error":{"code":"account_banned"}}`, false, ""},
		{"500 server error NOT ban", 500, `account_suspended`, false, ""},
		{"200 ok NOT ban", 200, `account_banned`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotBan, gotCode := ClassifyBan(tc.status, tc.body)
			if gotBan != tc.wantBan || (tc.wantCode != "" && gotCode != tc.wantCode) {
				t.Fatalf("ClassifyBan(%d, %q) = (%v, %q), want (%v, %q)", tc.status, tc.body, gotBan, gotCode, tc.wantBan, tc.wantCode)
			}
		})
	}
}

func TestReadJSONReturnsTypedBanHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"account_suspended","message":"Account has been suspended"}}`))
	}))
	defer srv.Close()

	_, err := FetchUsage(context.Background(), srv.Client(), srv.URL+"/v1", "sk-test-123")
	if err == nil {
		t.Fatal("expected error from 403 /usage")
	}
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("expected *HTTPError, got %T: %v", err, err)
	}
	if he.Status != 403 || !he.Banned || he.BanCode != "account_suspended" {
		t.Fatalf("unexpected HTTPError: %+v", he)
	}
}

func TestStateBannedSuppressesFresh(t *testing.T) {
	now := time.Now()
	st := &State{
		UsageAt: now,
		Usage:   Usage{"rolling": {Status: "ok", UsedPercent: 10, RemainingPercent: 90}},
		Banned:  true,
		BanCode: "account_banned",
	}
	if !st.IsBanned() {
		t.Fatal("expected IsBanned() == true")
	}
	if st.Fresh(now, time.Hour) {
		t.Fatal("banned state must not report Fresh")
	}
}
