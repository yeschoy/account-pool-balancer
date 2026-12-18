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

// The measured production shape: the downstream client sends its instruction
// turn as OpenAI text chunks. Mistral types that position as `string` and also
// forbids the chunk objects there, so only a joined string satisfies it.
const mistralChunkedInstruction = `[{"type":"text","text":"You are "},{"type":"text","text":"helpful."}]`

func mistralMessagesOf(t *testing.T, body []byte) []byte {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("prepared body is not JSON: %v", err)
	}
	return doc["messages"]
}

func TestMistralDeepSeekSystemContentFlattened(t *testing.T) {
	body := []byte(`{ "model":"deepseek-v4-1-flash-1017", "reasoning_effort":"max", "messages":[ {"role":"system","content":` + mistralChunkedInstruction + `}, {"role":"user","content":[{"type":"text","text":"first"},{"type":"text","text":" question"}]}, {"role":"assistant","content":"answer","reasoning_content":"thought"}, {"role":"tool","tool_call_id":"call","content":"result"} ], "tools":[{"n":9007199254740993}], "metadata":{"session_id":"keep"}, "prompt_cache_key":"keep", "n":9007199254740993 }`)
	out, key, err := prepareMistralRequest(body, "/v1/chat/completions", "scope")
	var got map[string]json.RawMessage
	if err != nil || json.Unmarshal(out, &got) != nil || key != "" {
		t.Fatalf("flattening failed: %s %v", out, err)
	}
	var original map[string]json.RawMessage
	_ = json.Unmarshal(body, &original)
	for _, field := range []string{"model", "tools", "metadata", "prompt_cache_key", "n"} {
		if !bytes.Equal(got[field], original[field]) {
			t.Fatalf("unrelated wire field changed: %s", field)
		}
	}
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(got["messages"], &messages); err != nil || len(messages) != 4 {
		t.Fatalf("message history was not preserved: %s", got["messages"])
	}
	if string(messages[0]["content"]) != `"You are helpful."` || string(messages[0]["role"]) != `"system"` {
		t.Fatalf("instruction chunks were not joined in order: %s", messages[0]["content"])
	}
	// The user turn is not this adapter's business: its chunks stay native.
	if string(messages[1]["content"]) != `[{"type":"text","text":"first"},{"type":"text","text":" question"}]` {
		t.Fatalf("a user turn was reshaped: %s", messages[1]["content"])
	}
	// Assistant reasoning still becomes a native thinking chunk, answer intact.
	if !bytes.Contains(messages[2]["content"], []byte(`"type":"thinking"`)) || !bytes.Contains(messages[2]["content"], []byte(`"answer"`)) {
		t.Fatalf("assistant reasoning compatibility regressed: %s", messages[2]["content"])
	}
	if string(messages[3]["content"]) != `"result"` {
		t.Fatal("tool result changed")
	}
}

// The chunked instruction is exactly what the upstream rejects, so a mock that
// answers 422 to a surviving array proves the call now leaves as one string.
func TestMistralDeepSeekChunkedInstructionReachesUpstreamAsString(t *testing.T) {
	e := newMistralEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		var doc struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(buf.Bytes(), &doc)
		for _, m := range doc.Messages {
			if m.Role == "system" && len(m.Content) > 0 && m.Content[0] == '[' {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(422)
				fmt.Fprint(w, `{"detail":[{"type":"string_type","loc":["body","messages",0,"system","content"]}]}`)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"mock","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	})
	before := e.count()
	st, reply := e.post(t, "/v1/chat/completions", `{"model":"deepseek-v4-1-flash-1017","stream":false,"messages":[{"role":"system","content":`+mistralChunkedInstruction+`},{"role":"user","content":"q"}]}`, nil)
	if st != 200 || e.count() != before+1 {
		t.Fatalf("chunked instruction still rejected or replayed: %d %s", st, reply)
	}
}

// Every other shape stays byte-identical: the upstream names the field, and this
// adapter must never drop, invent or reorder content to force a 200.
func TestMistralDeepSeekSystemContentStaysConservative(t *testing.T) {
	for _, tc := range []struct{ name, messages string }{
		{"an image cannot be a string", `[{"role":"system","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":"x"}]}]`},
		{"an unknown part blocks flattening", `[{"role":"system","content":[{"type":"text","text":"a"},{"type":"tool_use","id":"x"}]}]`},
		{"an unknown chunk type blocks flattening", `[{"role":"system","content":[{"type":"mystery","text":"a"}]}]`},
		{"a thought is not an instruction", `[{"role":"system","content":[{"type":"thinking","thinking":[{"type":"text","text":"t"}]}]}]`},
		{"an empty array is left to the upstream", `[{"role":"system","content":[]}]`},
		{"already a string", `[{"role":"system","content":"plain"}]`},
		{"null content", `[{"role":"system","content":null}]`},
		{"a user turn keeps its chunks", `[{"role":"user","content":[{"type":"text","text":"q"},{"type":"text","text":"r"}]}]`},
		{"a user turn with an image keeps its array", `[{"role":"user","content":[{"type":"text","text":"q"},{"type":"image_url","image_url":"x"}]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"deepseek-v4-1-flash-1017","messages":` + tc.messages + `}`)
			out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
			if err != nil || !bytes.Equal(mistralMessagesOf(t, out), []byte(tc.messages)) {
				t.Fatalf("conservative boundary was crossed: %s %v", out, err)
			}
		})
	}
}

func TestMistralDeepSeekSystemContentLocalRejections(t *testing.T) {
	e := newMistralEnv(t)
	for _, tc := range []struct{ messages, message string }{
		{`[{"role":"system","content":[{"type":"text","text":"a"}],"content":[{"type":"text","text":"b"}]}]`, "duplicate"},
		{`[{"role":"system","content":[{"type":"text","text":"a"}],"content":"b"}]`, "duplicate"},
		{`[{"role":"system","content":[{"type":"text","text":42}]}]`, "must be a string"},
	} {
		st, reply := e.post(t, "/v1/chat/completions", `{"model":"deepseek-v4-1-flash-1017","messages":`+tc.messages+`}`, nil)
		if st != 400 || e.count() != 0 || !strings.Contains(reply, tc.message) || !strings.Contains(reply, `"code":"invalid_request"`) {
			t.Fatalf("ambiguous shape reached the upstream: %d %s", st, reply)
		}
	}
}

// Growing the joined instruction must not disturb a long history: earlier turns
// keep their exact bytes and only the changed message moves.
func TestMistralDeepSeekSystemContentLongHistory(t *testing.T) {
	history := make([]string, 0, 30)
	for i := 0; i < 28; i++ {
		history = append(history, `{"role":"user","content":"turn `+fmt.Sprint(i)+`","n":9007199254740993}`)
	}
	history = append(history, `{"role":"system","content":[{"type":"text","text":"late "},{"type":"text","text":"instruction"}]}`)
	body := []byte(`{"model":"deepseek-v4-1-flash-1017","messages":[` + strings.Join(history, ",") + `],"prompt_cache_key":"keep"}`)
	out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
	var got, original map[string]json.RawMessage
	if err != nil || json.Unmarshal(out, &got) != nil {
		t.Fatalf("long history preparation failed: %v", err)
	}
	_ = json.Unmarshal(body, &original)
	if !bytes.Equal(got["prompt_cache_key"], original["prompt_cache_key"]) {
		t.Fatal("cache key changed")
	}
	var before, after []map[string]json.RawMessage
	_ = json.Unmarshal(original["messages"], &before)
	_ = json.Unmarshal(got["messages"], &after)
	if len(after) != 29 {
		t.Fatalf("history length changed: %d", len(after))
	}
	for i := 0; i < 28; i++ {
		if !bytes.Equal(before[i]["content"], after[i]["content"]) {
			t.Fatalf("earlier history turn %d changed", i)
		}
	}
	if string(after[28]["content"]) != `"late instruction"` {
		t.Fatalf("late instruction was not flattened: %s", after[28]["content"])
	}
}

// Only exact DeepSeek Chat changes; every other model, protocol and provider
// keeps the caller's bytes, which is why the boundary is this narrow.
func TestMistralDeepSeekSystemContentScope(t *testing.T) {
	history := `[{"role":"system","content":` + mistralChunkedInstruction + `},{"role":"user","content":"q"}]`
	// No reasoning request: the GLM/DeepSeek reasoning models normalize an absent
	// effort to high, which is their own documented behaviour, not this adapter.
	body := []byte(`{"model":"MODEL","messages":` + history + `}`)
	for _, model := range []string{"mistral-small-latest", "deepseek-v4-1-flash-1017"} {
		in := bytes.Replace(body, []byte("MODEL"), []byte(model), 1)
		out, _, err := prepareMistralRequest(in, "/v1/chat/completions", "")
		if model == "mistral-small-latest" && (err != nil || !bytes.Equal(out, in)) {
			t.Fatalf("instruction shaping escaped exact DeepSeek Chat scope: %s", out)
		}
	}
	for _, tc := range []struct{ model, path string }{
		{"zai-glm-5-3", "/v1/chat/completions"},
		{"deepseek-v4-1-flash-1017", "/v1/responses"},
		{"deepseek-v4-1-flash-1017", "/v1/fim/completions"},
	} {
		in := bytes.Replace(body, []byte("MODEL"), []byte(tc.model), 1)
		out, _, err := prepareMistralRequest(in, tc.path, "")
		if err != nil || !bytes.Equal(mistralMessagesOf(t, out), []byte(history)) {
			t.Fatalf("instruction shaping escaped exact DeepSeek Chat scope: %s %s -> %s", tc.model, tc.path, out)
		}
	}
	// Another provider never invokes Mistral preparation at all, so even the
	// exact model keeps its chunked instruction byte for byte.
	e := newMistralEnv(t)
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.Upstream.RuntimeBase = e.up.URL + "/v1"
		c.Accounts = append(c.Accounts, config.Account{ID: "other-pool-account", Group: "default", RuntimeKey: "sk-amr-other-pool-runtime", Enabled: true, MaxConc: 1})
		c.ClientKeys = append(c.ClientKeys, config.ClientKey{ID: "other-pool", Group: "default", KeyHash: config.HashKey("other-pool-client"), Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other := []byte(` {"model":"deepseek-v4-1-flash-1017","messages":` + history + `} `)
	before := e.count()
	st, reply := e.post(t, "/v1/chat/completions", string(other), map[string]string{"Authorization": "Bearer other-pool-client"})
	if st != 200 || e.count() != before+1 || e.call(before).body != string(other) {
		t.Fatalf("another provider's request changed: %d %s", st, reply)
	}
}

// Production 2026-12-18: 422 at body.messages[2].system.content / string_type
// with content[0].text.<field> / extra_forbidden. The instruction sat after
// earlier turns and its text chunk carried a cache hint.
func TestMistralDeepSeekLaterSystemChunkWithCacheHint(t *testing.T) {
	for _, role := range []string{"system", "developer"} {
		t.Run(role, func(t *testing.T) {
			messages := `[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"` + role + `","content":[{"type":"text","text":"Be brief.","cache_control":{"type":"ephemeral","ttl":"1h"}}]},{"role":"user","content":"c"}]`
			body := []byte(`{"model":"deepseek-v4-1-flash-1017","messages":` + messages + `}`)
			out, _, err := prepareMistralRequest(body, "/v1/chat/completions", "")
			if err != nil {
				t.Fatal(err)
			}
			var got []map[string]json.RawMessage
			if err := json.Unmarshal(mistralMessagesOf(t, out), &got); err != nil {
				t.Fatal(err)
			}
			if string(got[2]["role"]) != `"system"` || string(got[2]["content"]) != `"Be brief."` {
				t.Fatalf("instruction not joined: %s %s", got[2]["role"], got[2]["content"])
			}
			if string(got[0]["content"]) != `"a"` || string(got[3]["content"]) != `"c"` {
				t.Fatal("other turns changed")
			}
		})
	}
}
