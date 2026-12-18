package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const claudeCodeRequest = `{
 "model":"deepseek-v4-1-flash-1017","max_tokens":32000,"stream":%s,
 "system":[{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral"}},{"type":"text","text":"Be terse."}],
 "metadata":{"user_id":"user_abc_account__session_11111111-2222-3333-4444-555555555555"},
 "thinking":{"type":"enabled","budget_tokens":31999},
 "tools":[{"name":"Read","description":"read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]},"cache_control":{"type":"ephemeral"}}],
 "messages":[
  {"role":"user","content":[{"type":"text","text":"open a.png","cache_control":{"type":"ephemeral"}}]},
  {"role":"assistant","content":[{"type":"thinking","thinking":"need to read","signature":"sig"},{"type":"text","text":"Reading."},{"type":"tool_use","id":"toolu_01ABCdef","name":"Read","input":{"path":"a.png","n":9007199254740993}}]},
  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01ABCdef","content":[{"type":"text","text":"binary"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]},{"type":"text","text":"what is it?"}]}
 ]}`

func TestMistralMessagesRequestConversion(t *testing.T) {
	chat, meta, err := mistralMessagesToChat([]byte(fmt.Sprintf(claudeCodeRequest, "false")))
	if err != nil {
		t.Fatal(err)
	}
	if meta == nil {
		t.Fatal("metadata lost for identity")
	}
	var got struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Thinking  map[string]any
		Metadata  any `json:"metadata"`
		Tools     []struct {
			Type     string
			Function struct {
				Name       string
				Parameters map[string]any
			}
		}
		Messages []map[string]any
	}
	if err := json.Unmarshal(chat, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "deepseek-v4-1-flash-1017" || got.MaxTokens != 32000 || got.Thinking["type"] != "enabled" || len(got.Thinking) != 1 || got.Metadata != nil {
		t.Fatalf("root fields: %s", chat)
	}
	if strings.Contains(string(chat), "cache_control") || strings.Contains(string(chat), "budget_tokens") || strings.Contains(string(chat), "signature") {
		t.Fatalf("Anthropic-only fields leaked: %s", chat)
	}
	if len(got.Tools) != 1 || got.Tools[0].Type != "function" || got.Tools[0].Function.Name != "Read" || got.Tools[0].Function.Parameters["type"] != "object" {
		t.Fatalf("tools: %s", chat)
	}
	roles := []string{}
	for _, m := range got.Messages {
		roles = append(roles, m["role"].(string))
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,user" {
		t.Fatalf("roles %v", roles)
	}
	if got.Messages[0]["content"] != "You are Claude Code.\n\nBe terse." {
		t.Fatalf("system %v", got.Messages[0]["content"])
	}
	asst := got.Messages[2]
	calls := asst["tool_calls"].([]any)
	call := calls[0].(map[string]any)
	id := call["id"].(string)
	fn := call["function"].(map[string]any)
	if asst["content"] != "Reading." || asst["reasoning_content"] != "need to read" || len(id) != 9 || fn["arguments"] != `{"path":"a.png","n":9007199254740993}` {
		t.Fatalf("assistant %v", asst)
	}
	if got.Messages[3]["tool_call_id"] != id || got.Messages[3]["content"] != "binary" {
		t.Fatalf("tool result not paired with its call: %v", got.Messages[3])
	}
	last := got.Messages[4]["content"].([]any)
	if len(last) != 2 || last[0].(map[string]any)["type"] != "image_url" || last[1].(map[string]any)["text"] != "what is it?" {
		t.Fatalf("user text + tool image: %v", last)
	}
	if !strings.Contains(string(chat), `"url":"data:image/png;base64,iVBORw0KGgo="`) {
		t.Fatal("image data URL")
	}
	if mistralToolCallID("toolu_01ABCdef") != id || mistralToolCallID("Ab3dE6gH9") != "Ab3dE6gH9" {
		t.Fatal("tool id mapping is not stable")
	}

	// Prefill continues the last assistant turn.
	chat, _, err = mistralMessagesToChat([]byte(`{"model":"mistral-small-latest","max_tokens":5,"thinking":{"type":"enabled","budget_tokens":1024},"output_config":{"effort":"high"},"tool_choice":{"type":"any","disable_parallel_tool_use":true},"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"Sure:"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := string(chat)
	if !strings.Contains(s, `"prefix":true`) || strings.Contains(s, "thinking") || strings.Contains(s, "reasoning_effort") || !strings.Contains(s, `"tool_choice":"any"`) || !strings.Contains(s, `"parallel_tool_calls":false`) || !strings.Contains(s, `"stop":["END"]`) {
		t.Fatalf("prefill/non-reasoning model/tool choice: %s", s)
	}

	for name, body := range map[string]string{
		"server tool":   `{"model":"m","max_tokens":5,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`,
		"top_k":         `{"model":"m","max_tokens":5,"top_k":5,"messages":[{"role":"user","content":"hi"}]}`,
		"no max_tokens": `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		"document":      `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","data":"x"}}]}]}`,
		"unknown field": `{"model":"m","max_tokens":5,"mcp_servers":[{}],"messages":[{"role":"user","content":"hi"}]}`,
		"system role":   `{"model":"m","max_tokens":5,"messages":[{"role":"system","content":"hi"}]}`,
	} {
		if _, _, err := mistralMessagesToChat([]byte(body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func readAnthropicEvents(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(body))
	event := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var m map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
				t.Fatalf("bad data line %q", line)
			}
			if m["type"] != event {
				t.Fatalf("event %q carries type %v", event, m["type"])
			}
			out = append(out, m)
		}
	}
	return out
}

func eventTypes(events []map[string]any) string {
	var s []string
	for _, e := range events {
		s = append(s, e["type"].(string))
	}
	return strings.Join(s, ",")
}

func requestRows(t *testing.T, e *mistralEnv) []requestLog {
	t.Helper()
	var rows []requestLog
	for i := 0; i < 200; i++ {
		logs, _ := e.s.logs.Query("requests", map[string]string{"provider": "mistral"}, time.Time{}, time.Time{}, 10, 0)
		if len(logs.Items) > 0 {
			for _, it := range logs.Items {
				var r requestLog
				_ = json.Unmarshal(it, &r)
				rows = append(rows, r)
			}
			return rows
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no request log")
	return nil
}

func TestMistralMessagesNonStream(t *testing.T) {
	e := newMistralEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"cmpl1","model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"plan"}]},{"type":"text","text":"Let me look."}],"tool_calls":[{"id":"Ab3dE6gH9","type":"function","function":{"name":"Read","arguments":"{\"path\":\"b.go\"}"}}]}}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":60}}}`)
	})
	st, body := e.post(t, "/v1/messages", fmt.Sprintf(claudeCodeRequest, "false"), map[string]string{"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "interleaved-thinking-2025-05-14"})
	if st != 200 {
		t.Fatalf("%d %s", st, body)
	}
	c := e.call(0)
	if c.path != "/v1/chat/completions" || c.header.Get("Anthropic-Version") != "" || c.header.Get("Anthropic-Beta") != "" {
		t.Fatalf("upstream call %s %v", c.path, c.header)
	}
	if !strings.Contains(c.body, `"messages":[`) || strings.Contains(c.body, `"system":`) || !strings.Contains(c.body, `"prompt_cache_key"`) || !strings.Contains(c.body, `"reasoning_effort":"high"`) {
		t.Fatalf("upstream body %s", c.body)
	}
	if strings.Contains(c.body, "user_abc_account") {
		t.Fatal("Anthropic metadata sent upstream")
	}
	var msg struct {
		ID, Type, Role, Model, StopReason string `json:"-"`
		Content                           []map[string]any
		Usage                             map[string]float64
	}
	var raw map[string]any
	_ = json.Unmarshal([]byte(body), &raw)
	_ = json.Unmarshal([]byte(body), &msg)
	if raw["type"] != "message" || raw["role"] != "assistant" || raw["stop_reason"] != "tool_use" || !strings.HasPrefix(raw["id"].(string), "msg_") {
		t.Fatalf("message envelope %s", body)
	}
	if len(msg.Content) != 3 || msg.Content[0]["type"] != "thinking" || msg.Content[0]["thinking"] != "plan" || msg.Content[1]["text"] != "Let me look." || msg.Content[2]["type"] != "tool_use" || msg.Content[2]["id"] != "Ab3dE6gH9" || msg.Content[2]["input"].(map[string]any)["path"] != "b.go" {
		t.Fatalf("content %s", body)
	}
	if msg.Usage["input_tokens"] != 40 || msg.Usage["cache_read_input_tokens"] != 60 || msg.Usage["output_tokens"] != 20 {
		t.Fatalf("usage %v", msg.Usage)
	}
	rows := requestRows(t, e)
	r := rows[0]
	if r.Path != "/v1/messages" || r.InboundProtocol != "anthropic" || r.Model != "deepseek-v4-1-flash-1017" || r.SessionSource == "none" || r.InputTokens == nil || *r.InputTokens != 100 || r.CacheRate == nil || *r.CacheRate != 0.6 {
		t.Fatalf("request log %+v", r)
	}
}

func TestMistralMessagesStream(t *testing.T) {
	e := newMistralEnv(t)
	frames := []string{
		`{"id":"cmpl2","model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"thin"}]}]}}]}`,
		`{"id":"cmpl2","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"king"}]}]}}]}`,
		`{"id":"cmpl2","choices":[{"index":0,"delta":{"content":"Hel"}}]}`,
		`{"id":"cmpl2","choices":[{"index":0,"delta":{"content":"lo"}}]}`,
		`{"id":"cmpl2","choices":[{"index":0,"delta":{"tool_calls":[{"id":"Ab3dE6gH9","index":0,"function":{"name":"Read","arguments":"{\"path\":"}}]}}]}`,
		`{"id":"cmpl2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"c.go\"}"}}]}}]}`,
		`{"id":"cmpl2","choices":[{"index":0,"delta":{"tool_calls":[{"id":"Zz9yY8xX7","index":1,"function":{"name":"Read","arguments":"{\"path\":\"d.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":50,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":10}}}`,
	}
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			fmt.Fprintf(w, "data: %s\n\n", f)
			w.(http.Flusher).Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	st, body := e.post(t, "/v1/messages", fmt.Sprintf(claudeCodeRequest, "true"), nil)
	if st != 200 {
		t.Fatalf("%d %s", st, body)
	}
	events := readAnthropicEvents(t, body)
	want := "message_start,content_block_start,content_block_delta,content_block_delta,content_block_stop,content_block_start,content_block_delta,content_block_delta,content_block_stop,content_block_start,content_block_delta,content_block_delta,content_block_stop,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop"
	if got := eventTypes(events); got != want {
		t.Fatalf("events\n got %s\nwant %s\n%s", got, want, body)
	}
	// Reassemble the blocks the way an Anthropic client does.
	type block struct {
		typ, text, json, id string
	}
	blocks := map[int]*block{}
	for _, ev := range events {
		switch ev["type"] {
		case "content_block_start":
			cb := ev["content_block"].(map[string]any)
			id, _ := cb["id"].(string)
			blocks[int(ev["index"].(float64))] = &block{typ: cb["type"].(string), id: id}
		case "content_block_delta":
			b := blocks[int(ev["index"].(float64))]
			d := ev["delta"].(map[string]any)
			switch d["type"] {
			case "thinking_delta":
				b.text += d["thinking"].(string)
			case "text_delta":
				b.text += d["text"].(string)
			case "input_json_delta":
				b.json += d["partial_json"].(string)
			}
		}
	}
	if len(blocks) != 4 || blocks[0].typ != "thinking" || blocks[0].text != "thinking" || blocks[1].text != "Hello" || blocks[2].id != "Ab3dE6gH9" || blocks[2].json != `{"path":"c.go"}` || blocks[3].id != "Zz9yY8xX7" || blocks[3].json != `{"path":"d.go"}` {
		t.Fatalf("blocks %+v %+v %+v %+v", blocks[0], blocks[1], blocks[2], blocks[3])
	}
	md := events[len(events)-2]
	usage := md["usage"].(map[string]any)
	if md["delta"].(map[string]any)["stop_reason"] != "tool_use" || usage["input_tokens"] != 40.0 || usage["cache_read_input_tokens"] != 10.0 || usage["output_tokens"] != 9.0 {
		t.Fatalf("message_delta %v", md)
	}
	if !strings.HasPrefix(events[0]["message"].(map[string]any)["id"].(string), "msg_") {
		t.Fatal("message id")
	}
	r := requestRows(t, e)[0]
	if r.Result != "success" || r.OutputTokens == nil || *r.OutputTokens != 9 || r.TTFTMs == nil {
		t.Fatalf("request log %+v", r)
	}
}

func TestMistralMessagesStreamEnds(t *testing.T) {
	for _, tc := range []struct {
		name, wire, want string
	}{
		{"finish without DONE", "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n", "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop"},
		{"truncated", "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n", "message_start,content_block_start,content_block_delta,error"},
		{"committed upstream error", "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"boom\",\"code\":\"x\"}}\n\n", "message_start,content_block_start,content_block_delta,error"},
		{"length", "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n", "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newMistralEnv(t)
			e.setHandler(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.wire)
			})
			st, body := e.post(t, "/v1/messages", `{"model":"m","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			events := readAnthropicEvents(t, body)
			if st != 200 || eventTypes(events) != tc.want {
				t.Fatalf("%d %s\n%s", st, eventTypes(events), body)
			}
			if tc.name == "length" && events[4]["delta"].(map[string]any)["stop_reason"] != "max_tokens" {
				t.Fatal("length stop reason")
			}
		})
	}
}

func TestMistralMessagesErrors(t *testing.T) {
	e := newMistralEnv(t)
	st, body := e.post(t, "/v1/messages", `{"model":"m","max_tokens":5,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`, nil)
	var env struct {
		Type  string
		Error struct{ Type, Message string }
	}
	if st != 400 || json.Unmarshal([]byte(body), &env) != nil || env.Type != "error" || env.Error.Type != "invalid_request_error" || !strings.Contains(env.Error.Message, "web_search_20250305") || e.count() != 0 {
		t.Fatalf("local rejection %d %s", st, body)
	}
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"object":"error","message":"bad thing","type":"invalid_request_message_order","code":"3230"}`)
	})
	st, body = e.post(t, "/v1/messages", `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, nil)
	env.Type, env.Error.Type = "", ""
	if st != 400 || json.Unmarshal([]byte(body), &env) != nil || env.Type != "error" || env.Error.Type != "invalid_request_error" || env.Error.Message == "" {
		t.Fatalf("upstream error %d %s", st, body)
	}
	if st, body := e.post(t, "/v1/messages/count_tokens", `{"model":"m","messages":[]}`, nil); st != 404 || !strings.Contains(body, `"type":"error"`) {
		t.Fatalf("count_tokens %d %s", st, body)
	}
}

func TestMistralMessagesStreamOverJSONUpstream(t *testing.T) {
	e := newMistralEnv(t) // default handler answers JSON
	st, body := e.post(t, "/v1/messages", `{"model":"m","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if got := eventTypes(readAnthropicEvents(t, body)); st != 200 || got != "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop" {
		t.Fatalf("%d %s %s", st, got, body)
	}
}
