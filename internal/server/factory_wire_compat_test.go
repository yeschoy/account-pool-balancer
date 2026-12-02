package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const factoryBogusBeta = "bogus-beta-2099-01-01"

func factoryBetaRefusal(w http.ResponseWriter, flag string, compressed bool) {
	body := fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected value(s) `+"`%s`"+` for the `+"`anthropic-beta`"+` header. Please consult our documentation at docs.claude.com or try again without the header."}}`, flag)
	w.Header().Set("Content-Type", "application/json")
	if compressed {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		gz.Write([]byte(body))
		gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(400)
		w.Write(b.Bytes())
		return
	}
	w.WriteHeader(400)
	fmt.Fprint(w, body)
}

// A beta Factory refuses is dropped and the same request resent once on the
// same account; the refusal is remembered so the next request skips it.
func TestFactoryRejectedBetaRetriedOnceAndLearned(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint("gzip-", compressed), func(t *testing.T) {
			e := newFactoryEnv(t)
			e.mu.Lock()
			e.handler = func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.Header.Get("Anthropic-Beta"), factoryBogusBeta) {
					factoryBetaRefusal(w, factoryBogusBeta, compressed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"type":"message","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`)
			}
			e.mu.Unlock()
			body := `{"model":"claude-sonnet-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
			betas := map[string]string{"Anthropic-Beta": "claude-code-20250219, interleaved-thinking-2025-05-14," + factoryBogusBeta}
			rsp, out := e.do(t, "/v1/messages", body, betas)
			if rsp.StatusCode != 200 || !strings.Contains(out, "OK") {
				t.Fatal(rsp.StatusCode, out)
			}
			calls := e.snapshot()
			if len(calls) != 2 {
				t.Fatalf("want one refused call and one resend, got %d", len(calls))
			}
			if got := calls[0].header.Get("Anthropic-Beta"); got != "interleaved-thinking-2025-05-14,"+factoryBogusBeta {
				t.Fatalf("identity flag forwarded or caller flags lost: %q", got)
			}
			if got := calls[1].header.Get("Anthropic-Beta"); got != "interleaved-thinking-2025-05-14" {
				t.Fatalf("resend kept the refused flag: %q", got)
			}
			if calls[0].header.Get("Authorization") != calls[1].header.Get("Authorization") || calls[0].body != calls[1].body {
				t.Fatal("resend changed account or body")
			}
			if v := e.s.pool.Views(e.s.cfg.Get())["f1"]; v.Health != nil && *v.Health < 1 || v.State != nil && !v.State.CooldownUntil.IsZero() {
				t.Fatalf("beta refusal charged the account: %+v", v)
			}
			rsp, out = e.do(t, "/v1/messages", body, betas)
			if rsp.StatusCode != 200 {
				t.Fatal(rsp.StatusCode, out)
			}
			calls = e.snapshot()
			if len(calls) != 3 || calls[2].header.Get("Anthropic-Beta") != "interleaved-thinking-2025-05-14" {
				t.Fatalf("learned refusal not applied: %d calls, %q", len(calls), calls[len(calls)-1].header.Get("Anthropic-Beta"))
			}
		})
	}
}

// A refusal of a flag the gateway itself needs is relayed, not retried:
// dropping it would only trade one 400 for another.
func TestFactoryRequiredBetaRefusalNotRetried(t *testing.T) {
	e := newFactoryEnv(t)
	e.mu.Lock()
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		factoryBetaRefusal(w, factoryFastBeta, false)
	}
	e.mu.Unlock()
	rsp, out := e.do(t, "/v1/messages", `{"model":"claude-opus-5-fast","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rsp.StatusCode == 200 || len(e.snapshot()) != 1 {
		t.Fatal(rsp.StatusCode, out, len(e.snapshot()))
	}
	if e.s.factoryBetas.rejected(factoryFastBeta) {
		t.Fatal("gateway-required flag learned as refused")
	}
}

func TestFactoryContextManagementCarriesItsBeta(t *testing.T) {
	e := newFactoryEnv(t)
	body := `{"model":"claude-sonnet-5","max_tokens":64,"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]},"messages":[{"role":"user","content":"hi"}]}`
	for _, caller := range []string{"", "context-management-2025-06-27"} {
		headers := map[string]string{}
		if caller != "" {
			headers["Anthropic-Beta"] = caller
		}
		rsp, out := e.do(t, "/v1/messages", body, headers)
		if rsp.StatusCode != 200 {
			t.Fatal(rsp.StatusCode, out)
		}
		calls := e.snapshot()
		c := calls[len(calls)-1]
		if c.header.Get("Anthropic-Beta") != "context-management-2025-06-27" || !strings.Contains(c.body, `"context_management"`) {
			t.Fatalf("context_management sent without its beta (caller %q): %q", caller, c.header.Get("Anthropic-Beta"))
		}
	}
	rsp, _ := e.do(t, "/v1/messages", `{"model":"claude-sonnet-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	calls := e.snapshot()
	if rsp.StatusCode != 200 || calls[len(calls)-1].header.Get("Anthropic-Beta") != "" {
		t.Fatalf("beta added to a body without context_management: %q", calls[len(calls)-1].header.Get("Anthropic-Beta"))
	}
}

func TestFactoryAdaptiveThinkingOnTheWire(t *testing.T) {
	e := newFactoryEnv(t)
	for _, v := range []struct{ model, thinking, wantType, wantEffort string }{
		{"claude-opus-5-5", `{"type":"enabled","budget_tokens":10000}`, "adaptive", "medium"},
		{"claude-opus-5-5", `{"type":"disabled"}`, "adaptive", "low"},
		{"claude-sonnet-5-5", `{"type":"disabled"}`, "between_tools", ""},
		{"claude-sonnet-5", `{"type":"disabled"}`, "disabled", ""},
		{"claude-sonnet-4-6", `{"type":"enabled","budget_tokens":2048}`, "enabled", ""},
	} {
		body := fmt.Sprintf(`{"model":%q,"max_tokens":64,"thinking":%s,"messages":[{"role":"user","content":"hi"}]}`, v.model, v.thinking)
		rsp, out := e.do(t, "/v1/messages", body, nil)
		if rsp.StatusCode != 200 {
			t.Fatal(v.model, rsp.StatusCode, out)
		}
		calls := e.snapshot()
		var sent struct {
			Thinking struct {
				Type   string `json:"type"`
				Budget *int   `json:"budget_tokens"`
			} `json:"thinking"`
			Output struct {
				Effort string `json:"effort"`
			} `json:"output_config"`
		}
		if err := json.Unmarshal([]byte(calls[len(calls)-1].body), &sent); err != nil {
			t.Fatal(err)
		}
		if sent.Thinking.Type != v.wantType || sent.Output.Effort != v.wantEffort {
			t.Fatalf("%s %s: sent %+v", v.model, v.thinking, sent)
		}
		if v.wantType == "adaptive" && sent.Thinking.Budget != nil {
			t.Fatalf("%s kept budget_tokens", v.model)
		}
	}
}

func TestFactoryErrorCodeRules(t *testing.T) {
	for _, v := range []struct {
		status     int
		body, rule string
		downstream int
		cooled     bool
	}{
		{403, `{"code":"no_active_subscription","detail":"No active subscription"}`, "factory-no-subscription", 503, true},
		{402, `{"error":{"code":"no_active_subscription"}}`, "factory-no-subscription", 503, true},
		{403, `{"code":"reasoning_effort_policy_rejected","detail":"effort not allowed"}`, "factory-reasoning-effort-policy", 400, false},
	} {
		e := newFactoryEnv(t)
		e.mu.Lock()
		e.handler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(v.status)
			fmt.Fprint(w, v.body)
		}
		e.mu.Unlock()
		rsp, out := e.do(t, "/v1/messages", `{"model":"claude-sonnet-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rsp.StatusCode != v.downstream || len(e.snapshot()) != 1 {
			t.Fatalf("%s: status %d calls %d %s", v.rule, rsp.StatusCode, len(e.snapshot()), out)
		}
		st := e.s.pool.Views(e.s.cfg.Get())["f1"].State
		if cooled := st != nil && !st.CooldownUntil.IsZero(); cooled != v.cooled || cooled && st.RuleID != v.rule {
			t.Fatalf("%s: cooldown %+v", v.rule, st)
		}
	}
}
