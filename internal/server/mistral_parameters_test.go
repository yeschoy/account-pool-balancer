package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"account-pool-balancer/internal/config"
)

func TestMistralThinkingParameters(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"thinking":{"type":"enabled"}`, "high"},
		{`"thinking":{"type":"disabled"}`, "none"},
		{`"enable_thinking":true`, "high"},
		{`"enable_thinking":false`, "none"},
		{`"thinking":{"type":"enabled"},"enable_thinking":true,"reasoning_effort":null`, "high"},
		{`"thinking":{"type":"disabled"},"enable_thinking":false,"reasoning_effort":"none"`, "none"},
		{`"enable_thinking":true,"reasoning_effort":"medium"`, "high"},
		{`"enable_thinking":false,"reasoning_effort":null`, "none"},
	} {
		body := []byte(`{` + tc.fields + `,"model":"deepseek-v4-1-flash-1017","messages":[]}`)
		out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
		var got map[string]json.RawMessage
		if err != nil || json.Unmarshal(out, &got) != nil || string(got["reasoning_effort"]) != `"`+tc.want+`"` || got["thinking"] != nil || got["enable_thinking"] != nil {
			t.Fatalf("%s: %s %v", tc.fields, out, err)
		}
	}
	for _, effort := range []string{"low", "high", "max"} {
		body := []byte(fmt.Sprintf(`{"model":"deepseek-v4-1-flash-1017","reasoning_effort":%q,"thinking":{"type":"enabled"}}`, effort))
		out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
		if err != nil || !bytes.Contains(out, []byte(`"reasoning_effort":"`+effort+`"`)) {
			t.Fatalf("valid explicit effort lost: %s %v", out, err)
		}
	}
}

func TestMistralParameterRejectionsAreLocal(t *testing.T) {
	e := newMistralEnv(t)
	for _, tc := range []struct{ fields, message string }{

		{`"thinking":{"type":"enabled","budget_tokens":1024}`, "budgets"},
		{`"thinking":{"type":"disabled","budget_tokens":null}`, "budgets"},
		{`"thinking":{"type":"enabled","type":"disabled"}`, "requires only"},
		{`"thinking":{"type":"adaptive"}`, "enabled or disabled"},
		{`"thinking":null`, "requires only"},
		{`"thinking":true`, "requires only"},
		{`"enable_thinking":null`, "boolean"},
		{`"enable_thinking":"false"`, "boolean"},

		{`"reasoning":{"effort":"low"},"reasoning_effort":"high"`, "conflict"},
		{`"reasoning":{"effort":"low"},"reasoning_effort":"max"`, "conflict"},

		{`"reasoning":{"effort":"high","summary":"private-body"}`, "only effort"},
		{`"reasoning":{"summary":"private-body"}`, "only effort"},
		{`"reasoning":{}`, "only effort"},
		{`"reasoning":null`, "only effort"},
		{`"reasoning":"high"`, "only effort"},
		{`"reasoning":[]`, "only effort"},
		{`"reasoning":42`, "only effort"},
		{`"reasoning":{"effort":"high","effort":"high"}`, "duplicate"},
		{`"reasoning":{"effort":"high","eff\u006frt":"low"}`, "duplicate"},
		{`"reasoning":{"effort":"high"},"reasoning":{"effort":"high"}`, "duplicate"},
		{`"reasoning":{"effort":"high"},"reas\u006fning":{"effort":"high"}`, "duplicate"},
		{`"enable_thinking":true,"enable_thinking":true`, "duplicate"},
		{`"thinking":{"type":"disabled"},"th\u0069nking":{"type":"enabled"}`, "duplicate"},
		{`"reasoning_effort":"none","reasoning_effort":"high"`, "duplicate"},
		{`"seed":42,"random_seed":43`, "conflict"},
		{`"seed":42,"random_seed":null`, "conflict"},
		{`"seed":1.5`, "integer"},
		{`"seed":1e2`, "integer"},
		{`"seed":"42"`, "integer"},
		{`"seed":true`, "integer"},
		{`"seed":1,"seed":1`, "duplicate"},
		{`"seed":1,"random_seed":1,"random_seed":1`, "duplicate"},
		{`"logit_bias":{"1":1}`, "logit_bias"},
		{`"logit_bias":{"1":0}`, "logit_bias"},
		{`"logit_bias":[]`, "logit_bias"},
		{`"verbosity":"low"`, "verbosity"},
		{`"verbosity":"high"`, "verbosity"},
		{`"user":{}`, "user"},
		{`"safety_identifier":123`, "safety_identifier"},
		{`"prompt_cache_retention":"forever-private-body"`, "prompt_cache_retention"},
		{`"prompt_cache_retention":24`, "prompt_cache_retention"},
		{`"prompt_cache_retention":true`, "prompt_cache_retention"},
		{`"prompt_cache_retention":{}`, "prompt_cache_retention"},
		{`"prompt_cache_retention":[]`, "prompt_cache_retention"},
		{`"prompt_cache_retention":"24h","prompt_cache_retention":"24h"`, "duplicate"},
		{`"prompt_cache_retention":"24h","prompt_cache_retent\u0069on":null`, "duplicate"},
		{`"prompt_cache_key":"a","prompt_cache_key":"b"`, "duplicate"},
		{`"metadata":{},"metadata":{}`, "duplicate"},
		{`"messages":[],"messages":[]`, "duplicate"},
		{`"messages":[{"role":"developer","role":"user","content":"private-body"}]`, "duplicate"},
		{`"messages":[{"role":"assistant","content":"a","content":"b","reasoning_content":"private-body"}]`, "duplicate"},
		{`"messages":[{"role":"assistant","reasoning_content":null,"reasoning_content":"private-body"}]`, "duplicate"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":42}}]}]`, "image_url.url"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":null}}]}]`, "image_url.url"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":42,"MimeType":""}}]}]`, "image_url.url"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"private-body","MimeType":"","MimeType":null}}]}]`, "duplicate"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"private-body","url":"other"}}]}]`, "duplicate"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"private-body"},"image_url":"other"}]}]`, "duplicate"},
		{`"store":true,"thinking":{"type":"enabled"}`, "stateless"},
		{`"store":false,"st\u006fre":null`, "stateless"},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			st, reply := e.post(t, "/v1/chat/completions", `{"model":"deepseek-v4-1-flash-1017",`+tc.fields+`}`, nil)
			if st != 400 || e.count() != 0 || !strings.Contains(reply, tc.message) || !strings.Contains(reply, `"code":"invalid_request"`) || strings.Contains(reply, "private-body") {
				t.Fatalf("not rejected safely before upstream: %d %s", st, reply)
			}
		})
	}
}

// Retention is an OpenAI client cache-performance hint, not Mistral's TTL or
// data-storage promise. Consume only known values; preserve every real input.
func TestMistralCacheRetentionHints(t *testing.T) {
	e := newMistralEnv(t)
	for _, retention := range []string{`"24h"`, `"in_memory"`, `"\u0032\u0034h"`, `"in_\u006demory"`, `null`, `""`} {
		for _, key := range []string{`"caller-cache"`, `null`, `""`} {
			body := ` { "model":"deepseek-v4-1-flash-1017", "prompt_cache_retention":` + retention + `, "prompt_cache_key":` + key + `, "reasoning_effort":"max", "metadata": {"session_id":"retention-session","n":9007199254740993}, "tools":[{"type":"function","function":{"name":"tool","parameters":{"n":9007199254740993}}}], "messages":[{"role":"user","content":"question"},{"role":"assistant","reasoning_content":"whole thought","content":"whole answer","tool_calls":[{"id":"call","function":{"name":"tool","arguments":"{\"n\":9007199254740993}"}}]},{"role":"tool","tool_call_id":"call","content":"whole result"}] } `
			before := e.count()
			status, reply := e.post(t, "/v1/chat/completions", body, nil)
			if status != 200 || e.count() != before+1 {
				t.Fatalf("known cache hint rejected or replayed: %s %d %s", retention, status, reply)
			}
			var got, original map[string]json.RawMessage
			_ = json.Unmarshal([]byte(e.call(before).body), &got)
			_ = json.Unmarshal([]byte(body), &original)
			if got["prompt_cache_retention"] != nil {
				t.Fatal("unsupported retention leaked to native Chat")
			}
			for _, field := range []string{"model", "prompt_cache_key", "reasoning_effort", "metadata", "tools"} {
				if !bytes.Equal(got[field], original[field]) {
					t.Fatalf("cache hint changed %s", field)
				}
			}
			withoutHint := strings.Replace(body, `"prompt_cache_retention":`+retention+`, `, "", 1)
			want, _, err := prepareMistralRequest([]byte(withoutHint), "/v1/chat/completions", "")
			if err != nil || !bytes.Equal([]byte(e.call(before).body), want) {
				t.Fatal("retention hint changed thought/history/tools/order/numbers")
			}
		}
		// Missing cache keys still use the same existing header/session chain.
		before := e.count()
		status, reply := e.post(t, "/v1/chat/completions", `{"model":"deepseek-v4-1-flash-1017","prompt_cache_retention":`+retention+`,"messages":[]}`, map[string]string{"X-Prompt-Cache-Key": "retention-header-cache"})
		if status != 200 || e.count() != before+1 || !strings.Contains(e.call(before).body, `"prompt_cache_key":"retention-header-cache"`) {
			t.Fatalf("cache routing lost: %d %s", status, reply)
		}
	}
}

func TestMistralDeveloperRoleOnlyAndCombinedWirePreservation(t *testing.T) {
	messages := `[ { "role" : "developer", "content" : [{"type":"text","text":"original"}], "n":9007199254740993, "tag":1,"tag":2 }, {"role":"user","content":"q"}, {"role":"developer","content":"late","tool_call_id":"opaque"}, {"role":"assistant","tool_calls":[{"id":"tool-id","function":{"arguments":"{\"large\":9007199254740993}"}}]}, {"role":"tool","tool_call_id":"tool-id","content":"result"} ]`
	body := []byte(`{ "model":"deepseek-v4-1-flash-1017", "reasoning_effort":"low", "messages":` + messages + `, "prompt_cache_key":null }`)
	out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "scope")
	// The renamed instruction's text chunks are joined like any DeepSeek system
	// turn (mistral_content_shape.go); every other byte stays as sent.
	want := strings.Replace(strings.ReplaceAll(string(body), `"developer"`, `"system"`), `[{"type":"text","text":"original"}]`, `"original"`, 1)
	if err != nil || string(out) != want {
		t.Fatalf("developer changed more than role: %s %v", out, err)
	}
	// Exercise adjacent removal runs at the beginning, middle and end together
	// with role/history rewriting and appended fields, not isolated removals.
	for _, fields := range []string{
		`"thinking":{"type":"disabled"},"store":false,"seed":9007199254740993,`,
		`"logit_bias": { },"verbosity":"medium","user":"root","safety_identifier":"label","prompt_cache_retention":null,`,
	} {
		for _, position := range []string{"first", "middle", "last"} {
			core := `"model":"deepseek-v4-1-flash-1017","messages":` + messages
			extra := `"tools": [ {"n":9007199254740993} ],"metadata": {"session_id":"client-session","n":9007199254740993,"store":true}`
			var input string
			switch position {
			case "first":
				input = `{` + fields + core + `,` + extra + `}`
			case "middle":
				input = `{` + core + `,` + fields + extra + `}`
			case "last":
				input = `{` + core + `,` + extra + `,` + strings.TrimSuffix(fields, ",") + `}`
			}
			prepared, key, err := prepareMistralRequest([]byte(input), "/v1/chat/completions", "scope")
			if err != nil || !json.Valid(prepared) || key != "scope" {
				t.Fatalf("overlapping removals %s: %s %v", position, prepared, err)
			}
			var got, original map[string]json.RawMessage
			_ = json.Unmarshal(prepared, &got)
			_ = json.Unmarshal([]byte(input), &original)
			for _, k := range []string{"model", "metadata", "tools"} {
				if !bytes.Equal(got[k], original[k]) {
					t.Fatalf("neighbor wire bytes changed: %s", k)
				}
			}
			if string(got["messages"]) != strings.Replace(strings.ReplaceAll(messages, `"developer"`, `"system"`), `[{"type":"text","text":"original"}]`, `"original"`, 1) {
				t.Fatal("message order/tool/number bytes changed")
			}
		}
	}
	// Regression: remove the only field and then append another field.
	o := scanMistralObject([]byte(` { "store":false } `))
	o.set("store", nil)
	o.set("reasoning_effort", []byte(`"none"`))
	if !json.Valid(o.render()) || bytes.Contains(o.render(), []byte("store")) {
		t.Fatal("single-field removal/insertion malformed JSON")
	}
}

func TestMistralSeedAndEmptyDefaults(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"seed":9007199254740993`, `9007199254740993`},
		{`"seed":-42`, `-42`},
		{`"seed":0,"random_seed":-0`, `-0`},
		{`"seed":9007199254740993,"random_seed":9007199254740993`, `9007199254740993`},
		{`"seed":null,"random_seed":42`, `42`},
		{`"seed":null,"logit_bias":null,"verbosity":null,"user":null,"safety_identifier":"","prompt_cache_retention":""`, ``},
	} {
		out, _, err := prepareMistralRequest([]byte(`{"model":"deepseek-v4-1-flash-1017",`+tc.fields+`}`), "/v1/chat/completions", "")
		var got map[string]json.RawMessage
		if err != nil || json.Unmarshal(out, &got) != nil || string(got["random_seed"]) != tc.want {
			t.Fatalf("seed not preserved: %s %v", out, err)
		}
		for _, k := range []string{"seed", "logit_bias", "verbosity", "user", "safety_identifier", "prompt_cache_retention"} {
			if got[k] != nil {
				t.Fatalf("default/marker remained: %s", k)
			}
		}
	}
}

func TestMistralParametersCacheIdentityAndSingleAttempt(t *testing.T) {
	e := newMistralEnv(t)
	for _, key := range []string{`"client-cache"`, `null`, `""`} {
		body := `{"model":"deepseek-v4-1-flash-1017","thinking":{"type":"enabled"},"store":false,"user":"root-user-is-not-a-session","seed":42,"prompt_cache_key":` + key + `,"metadata": {"session_id":"metadata-session","store":true,"n":9007199254740993},"messages":[{"role":"developer","content":"d"},{"role":"assistant","reasoning_content":"thought","content":"answer"}]}`
		before := e.count()
		st, reply := e.post(t, "/v1/chat/completions", body, nil)
		if st != 200 || e.count() != before+1 {
			t.Fatalf("mock did not receive one native attempt: %d %s", st, reply)
		}
		var got, original map[string]json.RawMessage
		_ = json.Unmarshal([]byte(e.call(before).body), &got)
		_ = json.Unmarshal([]byte(body), &original)
		if !bytes.Equal(got["prompt_cache_key"], original["prompt_cache_key"]) || !bytes.Equal(got["metadata"], original["metadata"]) || string(got["random_seed"]) != "42" || !bytes.Contains(got["messages"], []byte(`"thinking"`)) {
			t.Fatal("cache/metadata/seed/reasoning changed")
		}
	}
	cfg := e.s.cfg.Get().ForProvider(config.ProviderMistral)
	scope := "identity-test"
	body := map[string]any{"user": "root-user-is-not-a-session"}
	id := e.s.identity(cfg, scope, nil, body)
	if id.Fingerprint != "" {
		t.Fatal("root user became a conversation identity")
	}
	body["metadata"] = map[string]any{"session_id": "explicit-session"}
	h := http.Header{"X-Prompt-Cache-Key": []string{"new-cache-hint"}}
	id = e.s.identity(cfg, scope, h, body)
	if id.Fingerprint != e.s.fingerprint(scope, "session", "explicit-session") || id.KeyType != "session_id" {
		t.Fatal("new cache hint overrode existing explicit metadata identity")
	}
	// Native random_seed errors must remain visible; never retry without seed
	// or sweep another account to turn an unsupported setting into HTTP200.
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(422)
		fmt.Fprint(w, `{"error":{"message":"random_seed not supported by mock","type":"invalid_request_error"}}`)
	})
	before := e.count()
	st, _ := e.post(t, "/v1/chat/completions", `{"model":"deepseek-v4-1-flash-1017","seed":42,"messages":[]}`, nil)
	if st != 422 || e.count() != before+1 || !strings.Contains(e.call(before).body, `"random_seed":42`) {
		t.Fatal("unsupported seed was hidden or replayed")
	}
}

func TestMistralNewParametersScope(t *testing.T) {
	for _, tc := range []struct{ model, path string }{
		{"other-model", "/v1/chat/completions"},
		{"deepseek-v4-1-flash-1017", "/v1/responses"},
		{"deepseek-v4-1-flash-1017", "/v1/fim/completions"},
	} {
		body := []byte(` { "model":"` + tc.model + `", "reasoning":{"effort":"high"},"thinking":{"type":"disabled"},"enable_thinking":true,"chat_template_kwargs":{"enable_thinking":true},"seed":42,"store":false,"logit_bias":{},"verbosity":"high","user":"marker","safety_identifier":"label","prompt_cache_retention":"24h","metadata":{"session_id":"keep"},"messages":[{"role":"developer","content":"keep"}] } `)
		out, _, err := prepareMistralRequest(body, tc.path, "")
		if err != nil || !bytes.Equal(out, body) {
			t.Fatalf("new adaptation escaped exact scope: %s %s", tc.model, tc.path)
		}
	}
	// Another provider never invokes Mistral preparation, even for this model.
	e := newMistralEnv(t)
	_, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Upstream.RuntimeBase = e.up.URL + "/v1"
		c.Accounts = append(c.Accounts, config.Account{ID: "other-account", Group: "default", RuntimeKey: "sk-amr-other-runtime-secret", Enabled: true, MaxConc: 1})
		c.ClientKeys = append(c.ClientKeys, config.ClientKey{ID: "other-provider", Group: "default", KeyHash: config.HashKey("other-client"), Enabled: true})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		` {"model":"deepseek-v4-1-flash-1017","thinking":{"type":"disabled"},"seed":42,"store":false,"messages":[{"role":"developer","content":"keep"}]} `,
		` {"model":"deepseek-v4-1-flash-1017","messages":[{"role":"user","content":"keep"}]} `,
		` {"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"low"},"messages":[{"role":"user","content":"keep"}]} `,
		` {"model":"deepseek-v4-1-flash-1017","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png"}}]}]} `,
	} {
		before := e.count()
		st, reply := e.post(t, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer other-client"})
		if st != 200 || e.count() != before+1 || e.call(before).body != body {
			t.Fatalf("other provider changed: %d %s", st, reply)
		}
	}
}
func TestMistralChatTemplateKwargs(t *testing.T) {
	e := newMistralEnv(t)
	e.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		var sent map[string]json.RawMessage
		if json.Unmarshal([]byte(e.call(e.count()-1).body), &sent) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, found := sent["chat_template_kwargs"]; found {
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprint(w, `{"object":"error","message":"chat_template_kwargs: Extra inputs are not permitted","type":"invalid_request_invalid_args","param":"chat_template_kwargs","code":"3051","raw_status_code":422}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})

	for _, tc := range []struct {
		name, model, fields, wantEffort string
	}{
		{"deepseek enable_thinking true", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{"enable_thinking":true},`, `"high"`},
		{"deepseek enable_thinking false", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{"enable_thinking":false},`, `"none"`},
		{"deepseek thinking true", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{"thinking":true,"clear_thinking":false},`, `"high"`},
		{"deepseek thinking false", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{"thinking":false},`, `"none"`},
		{"deepseek thinking enabled obj", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{"thinking":{"type":"enabled"}},`, `"high"`},
		{"deepseek thinking disabled obj", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{"thinking":{"type":"disabled"}},`, `"none"`},
		{"deepseek empty kwargs", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":{},`, `"none"`},
		{"deepseek null kwargs", "deepseek-v4-1-flash-1017", `"chat_template_kwargs":null,`, `"none"`},
		{"deepseek escaped key", "deepseek-v4-1-flash-1017", `"chat_template_kwarg\u0073":{"enable_thinkin\u0067":true},`, `"high"`},
		{"deepseek explicit none overrides kwargs", "deepseek-v4-1-flash-1017", `"reasoning_effort":"none","chat_template_kwargs":{"enable_thinking":true},`, `"none"`},
		{"deepseek explicit low overrides kwargs", "deepseek-v4-1-flash-1017", `"reasoning_effort":"low","chat_template_kwargs":{"enable_thinking":false},`, `"low"`},
		{"glm enable_thinking false keeps high", "zai-glm-5-4", `"chat_template_kwargs":{"enable_thinking":false,"clear_thinking":false},`, `"high"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := e.count()
			body := fmt.Sprintf(`{"model":%q,%s"prompt_cache_key":"ctk-cache","tools":[{"n":9007199254740993}],"messages":[{"role":"user","content":"hi"}]}`, tc.model, tc.fields)
			status, reply := e.post(t, "/v1/chat/completions", body, nil)
			if status != http.StatusOK || e.count() != before+1 || !strings.Contains(reply, `"content":"ok"`) {
				t.Fatalf("chat_template_kwargs failed: status=%d calls=%d reply=%s", status, e.count()-before, reply)
			}
			call := e.call(before)
			var got map[string]json.RawMessage
			if err := json.Unmarshal([]byte(call.body), &got); err != nil {
				t.Fatalf("invalid outbound json: %v", err)
			}
			if _, found := got["chat_template_kwargs"]; found {
				t.Fatalf("chat_template_kwargs leaked upstream: %s", call.body)
			}
			if string(got["reasoning_effort"]) != tc.wantEffort {
				t.Fatalf("reasoning_effort = %s, want %s (body=%s)", got["reasoning_effort"], tc.wantEffort, call.body)
			}
			if string(got["tools"]) != `[{"n":9007199254740993}]` || call.header.Get("X-Affinity") != "ctk-cache" {
				t.Fatalf("unrelated wire bytes or cache affinity changed: %s", call.body)
			}
		})
	}

	// Invalid / duplicate chat_template_kwargs fail locally with zero upstream attempts.
	for _, bad := range []string{
		`"chat_template_kwargs":true`,
		`"chat_template_kwargs":[]`,
		`"chat_template_kwargs":{"enable_thinking":"yes"}`,
		`"chat_template_kwargs":{"thinking":"yes"}`,
		`"chat_template_kwargs":{"thinking":{"type":"adaptive"}}`,
		`"chat_template_kwargs":{},"chat_template_kwargs":{}`,
		`"chat_template_kwargs":{},"chat_template_kwarg\u0073":{}`,
		`"chat_template_kwargs":{"enable_thinking":true,"enable_thinkin\u0067":false}`,
	} {
		before := e.count()
		body := `{"model":"deepseek-v4-1-flash-1017",` + bad + `,"messages":[{"role":"user","content":"hi"}]}`
		status, reply := e.post(t, "/v1/chat/completions", body, nil)
		if status != http.StatusBadRequest || e.count() != before {
			t.Fatalf("invalid chat_template_kwargs was not rejected locally (%s): status=%d calls=%d reply=%s", bad, status, e.count()-before, reply)
		}
	}
}
