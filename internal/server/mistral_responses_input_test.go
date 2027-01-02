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

func TestMistralResponsesReasoningEncryptedContent(t *testing.T) {
	t.Run("strips encrypted_content when plaintext content or summary is present", func(t *testing.T) {
		body := []byte(`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"prompt_cache_key":"ck-1","input":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAAAAB_secret_1"},{"type":"reasoning","id":"rs_2","summary":[],"content":[{"type":"reasoning_text","text":"raw thought"}],"encrypted_content":"gAAAAAB_secret_2"},{"role":"user","content":"continue"}]}`)
		out, _, err := prepareMistralRequest(body, "/v1/responses", "")
		if err != nil {
			t.Fatalf("prepareMistralRequest failed: %v", err)
		}
		if bytes.Contains(out, []byte("encrypted_content")) {
			t.Fatalf("encrypted_content was not stripped: %s", out)
		}
		var req struct {
			PromptCacheKey string           `json:"prompt_cache_key"`
			Input          []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(out, &req); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out)
		}
		if req.PromptCacheKey != "ck-1" || len(req.Input) != 3 {
			t.Fatalf("unexpected rewritten request: %s", out)
		}
		if req.Input[0]["id"] != "rs_1" || req.Input[1]["id"] != "rs_2" {
			t.Fatalf("lost reasoning metadata: %s", out)
		}
	})

	t.Run("omits encrypted-only reasoning items cleanly at any position", func(t *testing.T) {
		cases := []struct {
			name    string
			input   string
			wantLen int
		}{
			{
				name:    "first item",
				input:   `[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA1"},{"role":"user","content":"hi"}]`,
				wantLen: 1,
			},
			{
				name:    "middle item",
				input:   `[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_1","summary":[],"content":null,"encrypted_content":"gAAAA1"},{"role":"user","content":"b"}]`,
				wantLen: 2,
			},
			{
				name:    "last item",
				input:   `[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA1"}]`,
				wantLen: 1,
			},
			{
				name:    "consecutive and escaped key",
				input:   `[{"type":"reasoning","id":"rs_1","summary":[],"\u0065ncrypted_content":"gAAAA1"},{"type":"reasoning","id":"rs_2","summary":[],"encrypted_content":""},{"role":"user","content":"ok"}]`,
				wantLen: 1,
			},
			{
				name:    "only item",
				input:   `[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA1"}]`,
				wantLen: 0,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := []byte(`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":` + tc.input + `}`)
				out, _, err := prepareMistralRequest(body, "/v1/responses", "")
				if err != nil {
					t.Fatalf("prepareMistralRequest failed: %v", err)
				}
				if bytes.Contains(out, []byte("encrypted_content")) {
					t.Fatalf("encrypted_content survived: %s", out)
				}
				var req struct {
					Input []json.RawMessage `json:"input"`
				}
				if err := json.Unmarshal(out, &req); err != nil {
					t.Fatalf("invalid JSON: %v\n%s", err, out)
				}
				if len(req.Input) != tc.wantLen {
					t.Fatalf("got %d input items want %d: %s", len(req.Input), tc.wantLen, out)
				}
			})
		}
	})

	t.Run("preserves native reasoning with absent or null encrypted_content byte-for-byte", func(t *testing.T) {
		for _, body := range []string{
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"native"}],"encrypted_content":null},{"role":"user","content":"hi"}]}`,
			`{"model":"mistral-large-4-0","input":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"native"}]},{"role":"user","content":"encrypted_content custom_tool_call"}]}`,
		} {
			out, _, err := prepareMistralRequest([]byte(body), "/v1/responses", "")
			if err != nil || string(out) != body {
				t.Fatalf("native Responses body changed: err=%v\ngot:  %s\nwant: %s", err, out, body)
			}
		}
	})
}

func TestMistralResponsesCustomToolCalls(t *testing.T) {
	patchText := "*** Begin Patch\n*** Update File: main.go\n@@\n-if a < b && c > d\n+if a <= b && c >= d\n*** End Patch\n"
	patchRaw, _ := json.Marshal(patchText)
	jsonObjText := `{"path":"main.go","n":9007199254740993}`
	jsonObjRaw, _ := json.Marshal(jsonObjText)

	body := []byte(fmt.Sprintf(
		`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"prompt_cache_key":"ck-2","input":[{"role":"user","content":"patch it"},{"type":"custom_tool_call","id":"ctc_1","call_id":"call_1","name":"apply_patch","input":%s},{"type":"custom_tool_call_output","id":"ctco_1","call_id":"call_1","output":"Success. Updated main.go"},{"type":"\u0063ustom_tool_call","call_id":"call_2","name":"custom_json","input":%s},{"type":"custom_tool_call_output","call_id":"call_2","output":[{"type":"input_text","text":"ok"}]}]}`,
		patchRaw, jsonObjRaw,
	))

	out, _, err := prepareMistralRequest(body, "/v1/responses", "")
	if err != nil {
		t.Fatalf("prepareMistralRequest failed: %v", err)
	}
	if bytes.Contains(out, []byte("custom_tool_call")) {
		t.Fatalf("custom_tool_call survived: %s", out)
	}

	var req struct {
		PromptCacheKey string           `json:"prompt_cache_key"`
		Input          []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if req.PromptCacheKey != "ck-2" || len(req.Input) != 5 {
		t.Fatalf("unexpected item count or cache key: %s", out)
	}

	// Freeform patch wrapped into valid JSON object {"input": "..."} without HTML escaping.
	call1 := req.Input[1]
	if call1["type"] != "function_call" || call1["id"] != "ctc_1" || call1["call_id"] != "call_1" || call1["name"] != "apply_patch" {
		t.Fatalf("call1 fields lost: %#v", call1)
	}
	if _, hasInput := call1["input"]; hasInput {
		t.Fatalf("call1 retained input field: %#v", call1)
	}
	args1, ok := call1["arguments"].(string)
	if !ok {
		t.Fatalf("call1 arguments not string: %#v", call1)
	}
	if strings.Contains(args1, `\u003c`) || strings.Contains(args1, `\u0026`) {
		t.Fatalf("call1 arguments HTML-escaped operators: %s", args1)
	}
	var decoded1 struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal([]byte(args1), &decoded1); err != nil || decoded1.Input != patchText {
		t.Fatalf("call1 arguments did not round-trip freeform patch: err=%v got=%q want=%q", err, decoded1.Input, patchText)
	}

	// Paired output item keeps exact call_id and output.
	out1 := req.Input[2]
	if out1["type"] != "function_call_output" || out1["id"] != "ctco_1" || out1["call_id"] != "call_1" || out1["output"] != "Success. Updated main.go" {
		t.Fatalf("out1 changed unexpectedly: %#v", out1)
	}

	// Already-JSON-object custom_tool_call.input stays unwrapped and preserves large integer.
	call2 := req.Input[3]
	if call2["type"] != "function_call" || call2["call_id"] != "call_2" || call2["name"] != "custom_json" || call2["arguments"] != jsonObjText {
		t.Fatalf("call2 did not preserve JSON object input: %#v", call2)
	}

	// Array output on custom_tool_call_output stays intact.
	out2 := req.Input[4]
	if out2["type"] != "function_call_output" || out2["call_id"] != "call_2" {
		t.Fatalf("out2 changed unexpectedly: %#v", out2)
	}
	if _, ok := out2["output"].([]any); !ok {
		t.Fatalf("out2 array output lost: %#v", out2)
	}
}

func TestMistralResponsesInputScopeAndValidation(t *testing.T) {
	t.Run("does not touch non-Responses paths or malformed incomplete items", func(t *testing.T) {
		for _, tc := range []struct {
			path string
			body string
		}{
			{"/v1/chat/completions", `{"model":"deepseek-v4-1-flash-1017","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}],"input":[{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"x"}]}`},
			{"/v1/responses/input_tokens", `{"model":"deepseek-v4-1-flash-1017","input":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA"}]}`},
			{"/v1/responses", `{"model":"mistral-large-4-0","input":[{"type":"custom_tool_call","name":"apply_patch","input":"missing-call-id"}]}`},
			{"/v1/responses", `{"model":"mistral-large-4-0","input":[{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":123}]}`},
			{"/v1/responses", `{"model":"mistral-large-4-0","input":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":123}]}`},
			{"/v1/responses", `{"model":"mistral-large-4-0","input":"plain string with encrypted_content and custom_tool_call"}`},
		} {
			out, _, err := prepareMistralRequest([]byte(tc.body), tc.path, "")
			if err != nil || string(out) != tc.body {
				t.Fatalf("path=%s changed unexpectedly: err=%v\ngot:  %s\nwant: %s", tc.path, err, out, tc.body)
			}
		}
	})

	t.Run("rejects duplicate keys locally with 400 and zero upstream attempts", func(t *testing.T) {
		for _, body := range []string{
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"a","encrypted_content":"b"}]}`,
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"type":"reasoning","type":"message","summary":[],"encrypted_content":"a"}]}`,
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"type":"custom_tool_call","type":"message","call_id":"c1","name":"apply_patch","input":"x"}]}`,
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"a","input":"b"}]}`,
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"type":"custom_tool_call_output","call_id":"c1","output":"a","output":"b"}]}`,
			`{"model":"deepseek-v4-1-flash-1017","reasoning":{"effort":"high"},"input":[{"role":"user","content":"ok"}],"input":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"a"}]}`,
		} {
			e := newMistralEnv(t)
			status, reply := e.post(t, "/v1/responses", body, nil)
			if status != http.StatusBadRequest || e.count() != 0 {
				t.Fatalf("duplicate key was not rejected locally: status=%d calls=%d reply=%s body=%s", status, e.count(), reply, body)
			}
		}
	})

	t.Run("non-Mistral pool Responses keeps foreign items untouched", func(t *testing.T) {
		e := newEnv(t, []config.Account{{ID: "native-other"}}, nil)
		var captured map[string]any
		e.up.handle = func(w http.ResponseWriter, r *http.Request, key string, body map[string]any) {
			captured = body
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"resp_1","object":"response","status":"completed","output":[]}`)
		}
		reqBody := map[string]any{
			"model": "gpt-5",
			"input": []any{
				map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{}, "encrypted_content": "gAAAA"},
				map[string]any{"type": "custom_tool_call", "call_id": "c1", "name": "apply_patch", "input": "patch"},
				map[string]any{"type": "custom_tool_call_output", "call_id": "c1", "output": "ok"},
			},
		}
		resp := e.post("/v1/responses", reqBody, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("non-Mistral request failed: %d %s", resp.StatusCode, readAll(resp))
		}
		items, _ := captured["input"].([]any)
		if len(items) != 3 {
			t.Fatalf("non-Mistral pool modified Responses input: %#v", captured["input"])
		}
		first, _ := items[0].(map[string]any)
		second, _ := items[1].(map[string]any)
		if first["encrypted_content"] != "gAAAA" || second["type"] != "custom_tool_call" {
			t.Fatalf("Mistral Responses compatibility escaped to another pool: %#v", captured["input"])
		}
	})
}

func TestMistralResponsesInputHTTPRegression(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			e := newMistralEnv(t)
			e.setHandler(func(w http.ResponseWriter, _ *http.Request) {
				var req struct {
					Input []map[string]any `json:"input"`
				}
				if err := json.Unmarshal([]byte(e.call(0).body), &req); err != nil {
					w.WriteHeader(400)
					fmt.Fprintf(w, `{"message":"invalid json: %v"}`, err)
					return
				}
				for _, item := range req.Input {
					if item["type"] == "reasoning" && item["encrypted_content"] != nil {
						w.WriteHeader(400)
						fmt.Fprint(w, `{"message":"input: Value error, Reasoning items with encrypted_content are not supported; replay reasoning as plaintext content."}`)
						return
					}
					if item["type"] == "custom_tool_call" || item["type"] == "custom_tool_call_output" {
						w.WriteHeader(400)
						fmt.Fprintf(w, `{"message":"input: Value error, Input items of type '%s' are not supported."}`, item["type"])
						return
					}
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\",\"annotations\":[]}]}]}}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"resp_ok","object":"response","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}]}`)
			})

			body := fmt.Sprintf(`{"model":"deepseek-v4-1-flash-1017","stream":%v,"reasoning":{"effort":"high"},"input":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA_opaque"},{"type":"reasoning","id":"rs_2","summary":[{"type":"summary_text","text":"keep summary"}],"encrypted_content":"gAAAA_with_summary"},{"type":"custom_tool_call","call_id":"call_1","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"},{"type":"custom_tool_call_output","call_id":"call_1","output":"ok"},{"role":"user","content":"next"}]}`, stream)
			status, reply := e.post(t, "/v1/responses", body, map[string]string{"Session-Id": "codex-thread-1"})
			if status != 200 || e.count() != 1 || !strings.Contains(reply, `"resp_ok"`) {
				t.Fatalf("HTTP regression failed: status=%d calls=%d reply=%s", status, e.count(), reply)
			}
			sent := e.call(0).body
			if strings.Contains(sent, "encrypted_content") || strings.Contains(sent, "custom_tool_call") {
				t.Fatalf("upstream still saw unsupported Responses input: %s", sent)
			}
			if !strings.Contains(sent, "keep summary") || !strings.Contains(sent, `"type":"function_call"`) || !strings.Contains(sent, `"type":"function_call_output"`) {
				t.Fatalf("upstream missing adapted history: %s", sent)
			}
		})
	}
}
