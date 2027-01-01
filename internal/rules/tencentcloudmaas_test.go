package rules

import (
	"net/http"
	"testing"
)

func TestTencentCloudMaaSErrorAndRetryRules(t *testing.T) {
	errs := DefaultTencentCloudMaaSErrorRules()
	if err := ValidateErrorRules(errs); err != nil {
		t.Fatalf("default error rules invalid: %v", err)
	}
	for _, r := range errs {
		if r.Action == ActionCooldown {
			t.Fatalf("default rule %s must not use cooldown", r.ID)
		}
		if r.Action == ActionHardQuarantine {
			t.Fatalf("default rule %s must not use hard-quarantine", r.ID)
		}
		if r.DownstreamStatus != 0 {
			t.Fatalf("default rule %s must not rewrite downstream status (got %d)", r.ID, r.DownstreamStatus)
		}
	}
	retries := DefaultTencentCloudMaaSRetryRules()
	if err := ValidateRetryRules(retries); err != nil {
		t.Fatalf("default retry rules invalid: %v", err)
	}

	cases := []struct {
		name         string
		status       int
		body         string
		wantID       string
		wantAction   string
		wantScope    string
		wantStop     bool
	}{
		{
			name:       "invalid api key 401002",
			status:     401,
			body:       `{"error":{"code":"401002","message":"Invalid API key"}}`,
			wantID:     "tencentcloudmaas-invalid-key",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeAccount,
		},
		{
			name:       "insufficient balance 403004 (HTTP 403)",
			status:     403,
			body:       `{"error":{"code":"403004","message":"Insufficient balance"}}`,
			wantID:     "tencentcloudmaas-insufficient-balance",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeAccount,
		},
		{
			name:       "insufficient balance 403004 (HTTP 402)",
			status:     402,
			body:       `{"error":{"code":"403004","message":"Insufficient balance"}}`,
			wantID:     "tencentcloudmaas-insufficient-balance",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeAccount,
		},
		{
			name:       "account blocked 403003",
			status:     403,
			body:       `{"error":{"code":"403003","message":"Account blocked"}}`,
			wantID:     "tencentcloudmaas-account-blocked",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeAccount,
		},
		{
			name:       "model access denied 403001",
			status:     403,
			body:       `{"error":{"code":"403001","message":"Model access denied"}}`,
			wantID:     "tencentcloudmaas-model-access-denied",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeModel,
		},
		{
			name:       "rpm rate limit 429002",
			status:     429,
			body:       `{"error":{"code":"429002","message":"RPM limit exceeded"}}`,
			wantID:     "tencentcloudmaas-rate-limited",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeModel,
		},
		{
			name:       "tpd daily limit 429004",
			status:     429,
			body:       `{"error":{"code":"429004","message":"TPD limit exceeded"}}`,
			wantID:     "tencentcloudmaas-tpd-limit",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeModel,
		},
		{
			name:       "content safety filter 451001",
			status:     451,
			body:       `{"error":{"code":"451001","message":"Content filtered"}}`,
			wantID:     "tencentcloudmaas-content-filtered",
			wantAction: ActionIgnore,
			wantScope:  ScopeAccount,
			wantStop:   true,
		},
		{
			name:       "session expired 410001",
			status:     410,
			body:       `{"error":{"code":"410001","message":"Session expired"}}`,
			wantID:     "tencentcloudmaas-session-expired",
			wantAction: ActionIgnore,
			wantScope:  ScopeAccount,
			wantStop:   true,
		},
		{
			name:       "tool unavailable 403006",
			status:     403,
			body:       `{"error":{"code":"403006","message":"Tool unavailable"}}`,
			wantID:     "tencentcloudmaas-tool-unavailable",
			wantAction: ActionIgnore,
			wantScope:  ScopeAccount,
			wantStop:   true,
		},
		{
			name:       "model unactivated 401007 even on HTTP 401 must not hard-quarantine",
			status:     401,
			body:       `{"error":{"code":"401007","message":"No free package"}}`,
			wantID:     "tencentcloudmaas-model-unactivated",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeModel,
		},
		{
			name:       "invalid endpoint 401006 even on HTTP 401 must not hard-quarantine or cool down",
			status:     401,
			body:       `{"error":{"code":"401006","message":"Invalid endpoint"}}`,
			wantID:     "tencentcloudmaas-model-not-found",
			wantAction: ActionIgnore,
			wantScope:  ScopeModel,
			wantStop:   true,
		},
		{
			name:       "upstream 502001",
			status:     502,
			body:       `{"error":{"code":"502001","message":"Upstream error"}}`,
			wantID:     "tencentcloudmaas-server-error",
			wantAction: ActionSwitchAccount,
			wantScope:  ScopeAccount,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := MatchError(errs, tc.status, tc.body, http.Header{})
			if r == nil {
				t.Fatalf("expected error rule match for status=%d body=%s", tc.status, tc.body)
			}
			if r.ID != tc.wantID || r.Action != tc.wantAction || r.Scope != tc.wantScope {
				t.Fatalf("got (%s, %s, %s), want (%s, %s, %s)", r.ID, r.Action, r.Scope, tc.wantID, tc.wantAction, tc.wantScope)
			}
			stop := MatchRetry(retries, tc.status, tc.body, http.Header{}) != nil
			if stop != tc.wantStop {
				t.Fatalf("retry stop = %v, want %v", stop, tc.wantStop)
			}
		})
	}

	passthrough := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "http 400 401006 service mismatch passes through without cooldown",
			status: 400,
			body:   `{"error":{"type":"invalid_request_error","code":"401006","message":"The service ID does not exist, or the model does not match the service."}}`,
		},
		{
			name:   "http 400 400004 model not found passes through without cooldown",
			status: 400,
			body:   `{"error":{"type":"invalid_request_error","code":"400004","message":"Model not found"}}`,
		},
		{
			name:   "http 404 model not found passes through without cooldown",
			status: 404,
			body:   `{"error":{"type":"invalid_request_error","code":"400004","message":"Model not found"}}`,
		},
	}
	for _, tc := range passthrough {
		t.Run(tc.name, func(t *testing.T) {
			if r := MatchError(errs, tc.status, tc.body, http.Header{}); r != nil {
				t.Fatalf("expected no error rule match (passthrough), got %+v", r)
			}
			if MatchRetry(retries, tc.status, tc.body, http.Header{}) == nil {
				t.Fatalf("expected retry stop for status=%d body=%s", tc.status, tc.body)
			}
		})
	}
}
