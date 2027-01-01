package opencode

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// BanRuleID is the pool hard-quarantine rule ID used when upstream explicitly
// reports an OpenCode Go account is banned, suspended, disabled, or terminated.
const BanRuleID = "opencode-go-account-banned"

// HTTPError is a non-2xx OpenCode endpoint response carrying only status and a
// fixed sanitized classification, never arbitrary upstream body text.
type HTTPError struct {
	Status  int
	Banned  bool
	BanCode string
}

func (e *HTTPError) Error() string {
	if e.Banned && e.BanCode != "" {
		return fmt.Sprintf("OpenCode endpoint returned HTTP %d (%s)", e.Status, e.BanCode)
	}
	return fmt.Sprintf("OpenCode endpoint returned HTTP %d", e.Status)
}

var explicitBanCodes = map[string]string{
	"account_banned":         "account_banned",
	"user_banned":            "user_banned",
	"owner_banned":           "owner_banned",
	"workspace_banned":       "workspace_banned",
	"key_banned":             "key_banned",
	"banned":                 "account_banned",
	"account_suspended":      "account_suspended",
	"user_suspended":         "user_suspended",
	"workspace_suspended":    "workspace_suspended",
	"subscription_suspended": "subscription_suspended",
	"suspended":              "account_suspended",
	"account_disabled":       "account_disabled",
	"user_disabled":          "user_disabled",
	"workspace_disabled":     "workspace_disabled",
	"account_deactivated":    "account_deactivated",
	"account_terminated":     "account_terminated",
	"account_blocked":        "account_blocked",
	"account_closed":         "account_closed",
}

var explicitBanPhrases = []struct {
	needle string
	code   string
}{
	{"account_banned", "account_banned"},
	{"account banned", "account_banned"},
	{"account has been banned", "account_banned"},
	{"account is banned", "account_banned"},
	{"user_banned", "user_banned"},
	{"user banned", "user_banned"},
	{"user has been banned", "user_banned"},
	{"user is banned", "user_banned"},
	{"owner banned", "owner_banned"},
	{"workspace_banned", "workspace_banned"},
	{"workspace banned", "workspace_banned"},
	{"workspace has been banned", "workspace_banned"},
	{"key has been banned", "key_banned"},
	{"you have been banned", "account_banned"},
	{"your access has been banned", "account_banned"},
	{"account_suspended", "account_suspended"},
	{"account suspended", "account_suspended"},
	{"account has been suspended", "account_suspended"},
	{"account is suspended", "account_suspended"},
	{"access has been suspended", "account_suspended"},
	{"user_suspended", "user_suspended"},
	{"user suspended", "user_suspended"},
	{"user has been suspended", "user_suspended"},
	{"workspace_suspended", "workspace_suspended"},
	{"workspace suspended", "workspace_suspended"},
	{"workspace has been suspended", "workspace_suspended"},
	{"subscription_suspended", "subscription_suspended"},
	{"subscription suspended", "subscription_suspended"},
	{"subscription has been suspended", "subscription_suspended"},
	{"account_disabled", "account_disabled"},
	{"account disabled", "account_disabled"},
	{"account has been disabled", "account_disabled"},
	{"account is disabled", "account_disabled"},
	{"workspace_disabled", "workspace_disabled"},
	{"workspace disabled", "workspace_disabled"},
	{"workspace has been disabled", "workspace_disabled"},
	{"account_deactivated", "account_deactivated"},
	{"account deactivated", "account_deactivated"},
	{"account has been deactivated", "account_deactivated"},
	{"account_terminated", "account_terminated"},
	{"account terminated", "account_terminated"},
	{"account has been terminated", "account_terminated"},
	{"account_blocked", "account_blocked"},
	{"account blocked", "account_blocked"},
	{"account has been blocked", "account_blocked"},
	{"account_closed", "account_closed"},
	{"account closed", "account_closed"},
}

// ClassifyBan reports whether an HTTP response explicitly indicates that the
// OpenCode account itself is banned, suspended, disabled, or terminated.
// Generic 403 model permission errors, prompt policy_violation refusals,
// FreeTierError, IP abusive-traffic refusals, 429 rate limits, and 5xx errors
// never classify as banned.
func ClassifyBan(status int, body string) (bool, string) {
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return false, ""
	}
	if len(body) > 64<<10 {
		body = body[:64<<10]
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false, ""
	}
	// Check structured JSON error codes/types first so exact machine codes take precedence.
	var env struct {
		Code  string          `json:"code"`
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(trimmed), &env) == nil {
		for _, candidate := range []string{env.Code, env.Type} {
			if code, ok := explicitBanCodes[strings.ToLower(strings.TrimSpace(candidate))]; ok {
				return true, code
			}
		}
		if len(env.Error) > 0 {
			var errStr string
			if json.Unmarshal(env.Error, &errStr) == nil {
				if code, ok := explicitBanCodes[strings.ToLower(strings.TrimSpace(errStr))]; ok {
					return true, code
				}
			} else {
				var errObj struct {
					Code string `json:"code"`
					Type string `json:"type"`
				}
				if json.Unmarshal(env.Error, &errObj) == nil {
					for _, candidate := range []string{errObj.Code, errObj.Type} {
						if code, ok := explicitBanCodes[strings.ToLower(strings.TrimSpace(candidate))]; ok {
							return true, code
						}
					}
				}
			}
		}
	}
	lower := strings.ToLower(trimmed)
	for _, p := range explicitBanPhrases {
		if strings.Contains(lower, p.needle) {
			return true, p.code
		}
	}
	return false, ""
}
