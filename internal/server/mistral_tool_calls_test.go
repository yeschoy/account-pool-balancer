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

const mistralForeignToolSignature = `"signature":"synthetic-sig","extra_content":{"google":{"thoughtSignature":"synthetic-sig"}}`
const mistralForeignToolSnakeSignature = `"extra_content":{"google":{"thought_signature":"synthetic-snake-sig"}}`

func TestMistralDeepSeekForeignToolSignaturesHTTP(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			e := newMistralEnv(t)
			wire := `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":2}}`
			if stream {
				wire = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
			}
			e.setHandler(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var req struct {
					Messages []struct {
						ToolCalls []map[string]json.RawMessage `json:"tool_calls"`
					} `json:"messages"`
				}
				if json.Unmarshal([]byte(e.call(0).body), &req) != nil || len(req.Messages) != 8 || len(req.Messages[4].ToolCalls) != 4 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				for i, call := range req.Messages[4].ToolCalls {
					if call["signature"] != nil || call["extra_content"] != nil {
						w.WriteHeader(http.StatusUnprocessableEntity)
						fmt.Fprintf(w, `{"detail":[{"loc":["body","messages",4,"assistant","tool_calls",%d,"signature"],"type":"extra_forbidden"},{"loc":["body","messages",4,"assistant","tool_calls",%d,"extra_content"],"type":"extra_forbidden"}]}`, i, i)
						return
					}
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				fmt.Fprint(w, wire)
			})
			const oldCall = `{"id":"call-A","type":"function","function":{"name":"lookup","arguments":"{\"n\":9007199254740993}"}}`
			const oldCall2 = `{"id":"call-B","function":{"name":"read","arguments":"{}"},"type":"function"}`
			const oldCall3 = `{"id":"call-D","type":"function","function":{"name":"write","arguments":"{\"ok\":true}"}}`
			const escaped = `"extra_\u0063ontent":{"g\u006fogle":{"thought\u0053ignature":"synthetic-\u0073ig"}},"s\u0069gnature":"synthetic-sig"`
			const native = `{"id":"call-C","type":"function","function":{"name":"native","arguments":"{\"signature\":\"not a field to remove\"}"}}`
			base := fmt.Sprintf(` {"model":"deepseek-v4-1-flash-1017","stream":%v,"reasoning_effort":"max","prompt_cache_key":"tool-cache","tools":[{"type":"function","function":{"name":"lookup","parameters":{"n":9007199254740993}}}],"messages":[{"role":"system","content":"instructions"},{"role":"user","content":"first"},{"role":"assistant","content":"earlier answer"},{"role":"user","content":"run tools"},{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"native thought"}],"signature":null}],"tool_calls":[%s,%s,%s,%s]},{"role":"tool","tool_call_id":"call-A","content":"first result"},{"role":"tool","tool_call_id":"call-B","content":"second result"},{"role":"tool","tool_call_id":"call-C","content":"third result"}]} `, stream, oldCall, native, oldCall2, oldCall3)
			body := strings.Replace(base, oldCall, `{`+escaped+`,`+oldCall[1:], 1)
			body = strings.Replace(body, oldCall2, strings.TrimSuffix(oldCall2, `}`)+`,`+mistralForeignToolSignature+`}`, 1)
			body = strings.Replace(body, oldCall3, strings.TrimSuffix(oldCall3, `}`)+`,`+mistralForeignToolSnakeSignature+`}`, 1)
			status, reply := e.post(t, "/v1/chat/completions", body, nil)
			if status != 200 || e.count() != 1 || reply != wire {
				t.Fatalf("tool metadata triggered upstream rejection, replay or changed reply: %d calls=%d %s", status, e.count(), reply)
			}
			if sent := e.call(0); sent.body != base || sent.header.Get("X-Affinity") != "tool-cache" {
				t.Fatal("changed bytes outside the foreign metadata or changed cache affinity")
			}
			rec := mistralTerminalRequestLog(t, e)
			if rec.Result != "success" || len(rec.Attempts) != 1 || rec.InputTokens == nil || *rec.InputTokens != 100 {
				t.Fatal("lost usage or attempt accounting")
			}
		})
	}
}

func TestMistralDeepSeekStandaloneGoogleThoughtSignatures(t *testing.T) {
	const native = `"id":"call","type":"function","function":{"name":"lookup","arguments":"{\"n\":9007199254740993}"}`
	const wantCall = `{` + native + `}`
	for _, tc := range []struct{ name, call string }{
		{"standalone snake_case", `{` + native + `,"extra_content":{"google":{"thought_signature":"EtoFCtcFAVjVB3t4"}}}`},
		{"standalone snake_case leading", `{"extra_content":{"google":{"thought_signature":"EtoFCtcFAVjVB3t4"}},` + native + `}`},
		{"standalone snake_case escaped", `{` + native + `,"extra_\u0063ontent":{"g\u006fogle":{"thought_\u0073ignature":"EtoFCtcFAVjVB3t4"}}}`},
		{"paired snake_case", `{` + native + `,"signature":"EtoFCtcFAVjVB3t4","extra_content":{"google":{"thought_signature":"EtoFCtcFAVjVB3t4"}}}`},
		{"standalone camelCase", `{` + native + `,"extra_content":{"google":{"thoughtSignature":"synthetic-sig"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"deepseek-v4-1-flash-1017","reasoning_effort":"max","messages":[{"role":"assistant","tool_calls":[` + tc.call + `]}]}`)
			want := []byte(`{"model":"deepseek-v4-1-flash-1017","reasoning_effort":"max","messages":[{"role":"assistant","tool_calls":[` + wantCall + `]}]}`)
			out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
			if err != nil || !bytes.Equal(out, want) {
				t.Fatalf("got %s (%v), want %s", out, err, want)
			}
		})
	}
	t.Run("combined with legacy reasoning_content across multiple turns", func(t *testing.T) {
		body := []byte(`{"model":"deepseek-v4-1-flash-1017","stream":false,"messages":[` +
			`{"role":"user","content":"run"},` +
			`{"role":"assistant","content":null,"reasoning_content":"step 1","tool_calls":[{` + native + `,"extra_content":{"google":{"thought_signature":"sig-1"}}}]},` +
			`{"role":"tool","tool_call_id":"call","content":"ok-1"},` +
			`{"role":"assistant","content":"","reasoning_content":"step 2","tool_calls":[{` + native + `,"extra_content":{"google":{"thought_signature":"sig-2"}}}]}` +
			`]}`)
		out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
		if err != nil {
			t.Fatalf("prepareMistralRequest failed: %v", err)
		}
		if bytes.Contains(out, []byte("extra_content")) || bytes.Contains(out, []byte("thought_signature")) || bytes.Contains(out, []byte("reasoning_content")) {
			t.Fatalf("foreign metadata leaked into outbound request: %s", out)
		}
		if !json.Valid(out) {
			t.Fatalf("spliced output is not valid JSON: %s", out)
		}
		var parsed struct {
			Messages []struct {
				Role      string            `json:"role"`
				Content   json.RawMessage   `json:"content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(out, &parsed); err != nil || len(parsed.Messages) != 4 {
			t.Fatalf("unexpected structure: %v (%s)", err, out)
		}
		for _, idx := range []int{1, 3} {
			if len(parsed.Messages[idx].ToolCalls) != 1 || string(parsed.Messages[idx].ToolCalls[0]) != wantCall {
				t.Fatalf("message %d tool_calls = %s, want %s", idx, parsed.Messages[idx].ToolCalls, wantCall)
			}
			if !bytes.Contains(parsed.Messages[idx].Content, []byte(`"type":"thinking"`)) {
				t.Fatalf("message %d lost native thinking chunk: %s", idx, parsed.Messages[idx].Content)
			}
		}
	})
}

func TestMistralDeepSeekForeignToolSignaturesScope(t *testing.T) {
	const native = `"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"}`
	const exact = `{` + native + `,` + mistralForeignToolSignature + `}`
	const snake = `{` + native + `,` + mistralForeignToolSnakeSignature + `}`
	for _, tc := range []struct{ name, model, path, role, call string }{
		{"GLM", "zai-glm-5-3", "/v1/chat/completions", "assistant", exact},
		{"GLM snake_case", "zai-glm-5-3", "/v1/chat/completions", "assistant", snake},
		{"non-exact model", "deepseek-v4-1-flash-1017-other", "/v1/chat/completions", "assistant", exact},
		{"non-exact model snake_case", "deepseek-v4-1-flash-1017-other", "/v1/chat/completions", "assistant", snake},
		{"non-chat", "deepseek-v4-1-flash-1017", "/v1/responses", "assistant", exact},
		{"non-assistant", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "user", exact},
		{"non-assistant snake_case", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "user", snake},
		{"unpaired flat signature", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"signature":"standalone"}`},
		{"conflicting values", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"signature":"different","extra_content":{"google":{"thoughtSignature":"synthetic-sig"}}}`},
		{"conflicting snake_case values", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"signature":"different","extra_content":{"google":{"thought_signature":"synthetic-sig"}}}`},
		{"empty values", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"signature":"","extra_content":{"google":{"thoughtSignature":""}}}`},
		{"empty standalone snake_case", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"extra_content":{"google":{"thought_signature":""}}}`},
		{"null standalone snake_case", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"extra_content":{"google":{"thought_signature":null}}}`},
		{"both camel and snake", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"extra_content":{"google":{"thought_signature":"a","thoughtSignature":"a"}}}`},
		{"additional metadata", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"signature":"synthetic-sig","extra_content":{"google":{"thoughtSignature":"synthetic-sig","other":true}}}`},
		{"additional metadata snake_case", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"extra_content":{"google":{"thought_signature":"synthetic-sig","other":true}}}`},
		{"additional provider", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"signature":"synthetic-sig","extra_content":{"google":{"thoughtSignature":"synthetic-sig"},"other":true}}`},
		{"additional provider snake_case", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"extra_content":{"google":{"thought_signature":"synthetic-sig"},"other":true}}`},
		{"unknown google key", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", `{` + native + `,"extra_content":{"google":{"other":"synthetic-sig"}}}`},
		{"unknown call type", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", strings.Replace(exact, `"function"`, `"custom"`, 1)},
		{"unknown call type snake_case", "deepseek-v4-1-flash-1017", "/v1/chat/completions", "assistant", strings.Replace(snake, `"function"`, `"custom"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effort := `"reasoning_effort":"high"`
			if tc.path == "/v1/responses" {
				effort = `"reasoning":{"effort":"high"}`
			}
			body := []byte(fmt.Sprintf(` {"model":%q,%s,"messages":[{"role":%q,"tool_calls":[%s]}]} `, tc.model, effort, tc.role, tc.call))
			out, _, err := prepareMistralRequest(body, tc.path, "")
			if err != nil || !bytes.Equal(out, body) {
				t.Fatalf("changed data outside the observed scope: %s %v", out, err)
			}
		})
	}
	t.Run("other provider", func(t *testing.T) {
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
		body := ` {"model":"deepseek-v4-1-flash-1017","messages":[{"role":"assistant","tool_calls":[` + exact + `,` + snake + `]}]} `
		status, reply := e.post(t, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer other-client"})
		if status != 200 || e.count() != 1 || e.call(0).body != body {
			t.Fatalf("foreign tool metadata adaptation escaped Mistral: %d %s", status, reply)
		}
	})
}

func TestMistralDeepSeekForeignToolSignatureDuplicatesAreLocal(t *testing.T) {
	e := newMistralEnv(t)
	for _, tc := range []struct{ field, calls string }{
		{"tool_calls", `"tool_calls":null,"tool_\u0063alls":[{` + mistralForeignToolSignature + `}]`},
		{"tool_calls", `"tool_\u0063alls":[{` + mistralForeignToolSignature + `}],"tool_calls":null`},
		{"tool_calls", `"tool_calls":null,"tool_\u0063alls":[{` + mistralForeignToolSnakeSignature + `}]`},
		{"signature", `"tool_calls":[{"s\u0069gnature":"other",` + mistralForeignToolSignature + `}]`},
		{"extra_content", `"tool_calls":[{"extra_\u0063ontent":null,` + mistralForeignToolSignature + `}]`},
		{"extra_content", `"tool_calls":[{"extra_\u0063ontent":null,` + mistralForeignToolSnakeSignature + `}]`},
		{"google", `"tool_calls":[{"signature":"synthetic-sig","extra_content":{"g\u006fogle":null,"google":{"thoughtSignature":"synthetic-sig"}}}]`},
		{"google", `"tool_calls":[{"extra_content":{"g\u006fogle":null,"google":{"thought_signature":"synthetic-sig"}}}]`},
		{"thoughtSignature", `"tool_calls":[{"signature":"synthetic-sig","extra_content":{"google":{"thought\u0053ignature":null,"thoughtSignature":"synthetic-sig"}}}]`},
		{"thought_signature", `"tool_calls":[{"extra_content":{"google":{"thought_\u0073ignature":null,"thought_signature":"synthetic-sig"}}}]`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			body := `{"model":"deepseek-v4-1-flash-1017","messages":[{"role":"assistant",` + tc.calls + `}]}`
			status, reply := e.post(t, "/v1/chat/completions", body, nil)
			if status != 400 || e.count() != 0 || !strings.Contains(reply, "duplicate "+tc.field) || strings.Contains(reply, "synthetic-sig") || strings.Contains(reply, "synthetic-snake-sig") {
				t.Fatalf("duplicate did not fail locally or echoed input: %d %s", status, reply)
			}
		})
	}
}

func TestMistralToolCallExtraContentValidationLocation(t *testing.T) {
	body := []byte(`{"detail":[{"loc":["body","messages",4,"assistant","tool_calls",1,"extra_content"],"type":"extra_forbidden","input":{"google":{"thought_signature":"synthetic-sig"}}},{"loc":["body","extra_content"],"type":"extra_forbidden","input":"private"}]}`)
	got, err := json.Marshal(mistralValidationDetails(body))
	const want = `[{"loc":["body","messages",4,"assistant","tool_calls",1,"extra_content"],"type":"extra_forbidden"},{"loc":["body","[other]"],"type":"extra_forbidden"}]`
	if err != nil || string(got) != want {
		t.Fatalf("structured diagnostics must contain only the scoped coordinate and validation type: %s (%v)", got, err)
	}
}
