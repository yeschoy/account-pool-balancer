package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
)

// Mistral has no Anthropic Messages endpoint. A /v1/messages call is rewritten
// into a Mistral Chat Completions request before the normal Mistral pipeline
// (identity, layout, plan key, cache key, accounts, rules) runs, and the Chat
// answer is rewritten back into the Messages shape on the way out. Anything
// that cannot be carried without changing meaning is refused with a 400
// instead of being dropped.

const mistralMessagesChatPath = "/v1/chat/completions"

type mistralMessagesRequestError struct{ msg string }

func (e *mistralMessagesRequestError) Error() string { return e.msg }

func mistralMessagesReject(format string, args ...any) error {
	return &mistralMessagesRequestError{msg: fmt.Sprintf(format, args...)}
}

type mistralChatMessage struct {
	Role             string            `json:"role"`
	Content          any               `json:"content,omitempty"`
	ReasoningContent *string           `json:"reasoning_content,omitempty"`
	ToolCalls        []mistralChatCall `json:"tool_calls,omitempty"`
	ToolCallID       string            `json:"tool_call_id,omitempty"`
	Prefix           bool              `json:"prefix,omitempty"`
}

type mistralChatCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type mistralChatPart map[string]any

type mistralChatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type mistralChatRequest struct {
	Model             json.RawMessage      `json:"model"`
	Messages          []mistralChatMessage `json:"messages"`
	Tools             []mistralChatTool    `json:"tools,omitempty"`
	ToolChoice        any                  `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool                `json:"parallel_tool_calls,omitempty"`
	MaxTokens         json.RawMessage      `json:"max_tokens,omitempty"`
	Temperature       json.RawMessage      `json:"temperature,omitempty"`
	TopP              json.RawMessage      `json:"top_p,omitempty"`
	Stop              json.RawMessage      `json:"stop,omitempty"`
	Stream            json.RawMessage      `json:"stream,omitempty"`
	Thinking          json.RawMessage      `json:"thinking,omitempty"`
	ReasoningEffort   json.RawMessage      `json:"reasoning_effort,omitempty"`
}

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Thinking  *string         `json:"thinking"`
	Source    json.RawMessage `json:"source"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

func rawNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// mistralMessagesToChat converts one Anthropic Messages body. It returns the
// Chat body and the caller's metadata object, which never goes upstream but
// still names the Claude session for identity and redaction.
func mistralMessagesToChat(body []byte) ([]byte, any, error) {
	var root map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil || root == nil {
		return nil, nil, mistralMessagesReject("request body must be a JSON object")
	}
	out := mistralChatRequest{}
	var metadata any
	for key, raw := range root {
		switch key {
		case "model", "messages", "system", "max_tokens", "stream", "temperature", "top_p", "stop_sequences", "tools", "tool_choice", "thinking", "output_config":
		case "metadata":
			if !rawNull(raw) {
				d := json.NewDecoder(bytes.NewReader(raw))
				d.UseNumber()
				if d.Decode(&metadata) != nil {
					return nil, nil, mistralMessagesReject("metadata must be an object")
				}
			}
		case "service_tier", "context_management", "cache_control":
			// Scheduling, server-side context editing and prompt-cache hints have
			// no Mistral equivalent; Mistral caches prefixes on its own.
		case "top_k":
			if !rawNull(raw) {
				return nil, nil, mistralMessagesReject("top_k is not supported by the Mistral pool; omit it (sampling was not changed)")
			}
		default:
			if !rawNull(raw) {
				return nil, nil, mistralMessagesReject("%s is not supported by the Mistral pool's Messages adapter", key)
			}
		}
	}
	var model string
	if json.Unmarshal(root["model"], &model) != nil || strings.TrimSpace(model) == "" {
		return nil, nil, mistralMessagesReject("model must be a nonempty string")
	}
	out.Model = root["model"]
	if rawNull(root["max_tokens"]) {
		return nil, nil, mistralMessagesReject("max_tokens is required")
	}
	out.MaxTokens = root["max_tokens"]
	for _, k := range []string{"temperature", "top_p"} {
		if raw := root[k]; !rawNull(raw) {
			if k == "temperature" {
				out.Temperature = raw
			} else {
				out.TopP = raw
			}
		}
	}
	if raw := root["stream"]; !rawNull(raw) {
		if !bytes.Equal(raw, []byte("true")) && !bytes.Equal(raw, []byte("false")) {
			return nil, nil, mistralMessagesReject("stream must be a boolean")
		}
		out.Stream = raw
	}
	if raw := root["stop_sequences"]; !rawNull(raw) {
		var stops []string
		if json.Unmarshal(raw, &stops) != nil {
			return nil, nil, mistralMessagesReject("stop_sequences must be an array of strings")
		}
		if len(stops) > 0 {
			out.Stop = raw
		}
	}
	if err := mistralMessagesReasoning(&out, model, root["thinking"], root["output_config"]); err != nil {
		return nil, nil, err
	}
	if raw := root["system"]; !rawNull(raw) {
		text, err := anthropicSystemText(raw)
		if err != nil {
			return nil, nil, err
		}
		if text != "" {
			out.Messages = append(out.Messages, mistralChatMessage{Role: "system", Content: text})
		}
	}
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(root["messages"], &messages) != nil || len(messages) == 0 {
		return nil, nil, mistralMessagesReject("messages must be a nonempty array")
	}
	for i, m := range messages {
		var converted []mistralChatMessage
		var err error
		switch m.Role {
		case "user":
			converted, err = anthropicUserMessage(m.Content)
		case "assistant":
			converted, err = anthropicAssistantMessage(m.Content)
		default:
			err = mistralMessagesReject("messages[%d].role must be user or assistant", i)
		}
		if err != nil {
			return nil, nil, err
		}
		out.Messages = append(out.Messages, converted...)
	}
	// Anthropic treats a trailing assistant turn as a prefill to continue;
	// Mistral expresses the same continuation with prefix=true.
	if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == "assistant" {
		last := &out.Messages[n-1]
		if len(last.ToolCalls) > 0 {
			return nil, nil, mistralMessagesReject("the last message cannot be an assistant tool_use without its tool_result")
		}
		last.Prefix = true
	}
	if raw := root["tools"]; !rawNull(raw) {
		tools, err := anthropicTools(raw)
		if err != nil {
			return nil, nil, err
		}
		out.Tools = tools
	}
	if raw := root["tool_choice"]; !rawNull(raw) {
		if err := anthropicToolChoice(&out, raw); err != nil {
			return nil, nil, err
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, nil, mistralMessagesReject("request could not be converted: %v", err)
	}
	return b, metadata, nil
}

// Only the models the Chat preparation already gives reasoning controls take
// thinking/effort; other Mistral models have no switch to carry it.
func mistralMessagesReasoning(out *mistralChatRequest, model string, thinking, outputConfig json.RawMessage) error {
	reasoning := mistralReasoningModel(model)
	if !rawNull(thinking) {
		var t struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(thinking, &t) != nil {
			return mistralMessagesReject("thinking must be an object")
		}
		kind := ""
		switch t.Type {
		case "enabled", "adaptive":
			kind = "enabled"
		case "disabled":
			kind = "disabled"
		default:
			return mistralMessagesReject("thinking.type must be enabled, adaptive or disabled")
		}
		if reasoning {
			out.Thinking = json.RawMessage(`{"type":"` + kind + `"}`)
		}
	}
	if !rawNull(outputConfig) {
		var oc map[string]json.RawMessage
		if json.Unmarshal(outputConfig, &oc) != nil {
			return mistralMessagesReject("output_config must be an object")
		}
		for k, v := range oc {
			if rawNull(v) {
				continue
			}
			if k != "effort" {
				return mistralMessagesReject("output_config.%s is not supported by the Mistral pool's Messages adapter", k)
			}
			var effort string
			if json.Unmarshal(v, &effort) != nil {
				return mistralMessagesReject("output_config.effort must be a string")
			}
			if reasoning {
				out.ReasoningEffort = v
			}
		}
	}
	return nil
}

func anthropicSystemText(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", mistralMessagesReject("system must be a string or an array of text blocks")
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type != "text" || b.Text == nil {
			return "", mistralMessagesReject("system blocks must be text")
		}
		parts = append(parts, *b.Text)
	}
	return strings.Join(parts, "\n\n"), nil
}

func anthropicBlocks(raw json.RawMessage) ([]anthropicBlock, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []anthropicBlock{{Type: "text", Text: &s}}, nil
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil, mistralMessagesReject("message content must be a string or an array of content blocks")
	}
	return blocks, nil
}

func anthropicImagePart(source json.RawMessage) (mistralChatPart, error) {
	var src struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	}
	if json.Unmarshal(source, &src) != nil {
		return nil, mistralMessagesReject("image source must be an object")
	}
	url := ""
	switch src.Type {
	case "base64":
		if src.MediaType == "" || src.Data == "" {
			return nil, mistralMessagesReject("base64 image requires media_type and data")
		}
		url = "data:" + src.MediaType + ";base64," + src.Data
	case "url":
		url = src.URL
	default:
		return nil, mistralMessagesReject("image source type %q is not supported", src.Type)
	}
	if url == "" {
		return nil, mistralMessagesReject("image source is empty")
	}
	return mistralChatPart{"type": "image_url", "image_url": map[string]any{"url": url}}, nil
}

// Mistral's own models require tool call ids of nine ASCII letters/digits.
// Ids issued by Mistral already match and stay as they are; a foreign id
// (for example toolu_… from a conversation started elsewhere) maps to a stable
// nine-character hash, identically for the call and its result.
func mistralToolCallID(id string) string {
	if len(id) == 9 {
		ok := true
		for _, c := range id {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
				ok = false
				break
			}
		}
		if ok {
			return id
		}
	}
	sum := sha256.Sum256([]byte(id))
	s := new(big.Int).SetBytes(sum[:]).Text(62)
	for len(s) < 9 {
		s = "0" + s
	}
	return s[:9]
}

func anthropicToolResultContent(raw json.RawMessage) (string, []mistralChatPart, error) {
	if rawNull(raw) {
		return "", nil, nil
	}
	blocks, err := anthropicBlocks(raw)
	if err != nil {
		return "", nil, mistralMessagesReject("tool_result content must be a string or an array of text/image blocks")
	}
	var texts []string
	var images []mistralChatPart
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text == nil {
				return "", nil, mistralMessagesReject("tool_result text block requires text")
			}
			texts = append(texts, *b.Text)
		case "image":
			img, err := anthropicImagePart(b.Source)
			if err != nil {
				return "", nil, err
			}
			images = append(images, img)
		default:
			return "", nil, mistralMessagesReject("tool_result block type %q is not supported", b.Type)
		}
	}
	return strings.Join(texts, "\n"), images, nil
}

func anthropicUserMessage(raw json.RawMessage) ([]mistralChatMessage, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []mistralChatMessage{{Role: "user", Content: s}}, nil
	}
	blocks, err := anthropicBlocks(raw)
	if err != nil {
		return nil, err
	}
	var out []mistralChatMessage
	var parts []mistralChatPart
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text == nil {
				return nil, mistralMessagesReject("text block requires text")
			}
			parts = append(parts, mistralChatPart{"type": "text", "text": *b.Text})
		case "image":
			img, err := anthropicImagePart(b.Source)
			if err != nil {
				return nil, err
			}
			parts = append(parts, img)
		case "tool_result":
			if b.ToolUseID == "" {
				return nil, mistralMessagesReject("tool_result requires tool_use_id")
			}
			text, images, err := anthropicToolResultContent(b.Content)
			if err != nil {
				return nil, err
			}
			out = append(out, mistralChatMessage{Role: "tool", ToolCallID: mistralToolCallID(b.ToolUseID), Content: text})
			// Chat tool messages carry text; a tool's image output follows as
			// user content so the model still sees it.
			parts = append(parts, images...)
		default:
			return nil, mistralMessagesReject("user content block type %q is not supported by the Mistral pool", b.Type)
		}
	}
	if len(parts) > 0 {
		out = append(out, mistralChatMessage{Role: "user", Content: parts})
	}
	if len(out) == 0 {
		return nil, mistralMessagesReject("user message has no content")
	}
	return out, nil
}

func anthropicAssistantMessage(raw json.RawMessage) ([]mistralChatMessage, error) {
	blocks, err := anthropicBlocks(raw)
	if err != nil {
		return nil, err
	}
	msg := mistralChatMessage{Role: "assistant"}
	var text, thought strings.Builder
	hasThought := false
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text == nil {
				return nil, mistralMessagesReject("text block requires text")
			}
			text.WriteString(*b.Text)
		case "thinking":
			if b.Thinking != nil {
				thought.WriteString(*b.Thinking)
				hasThought = true
			}
		case "redacted_thinking":
			// Opaque encrypted reasoning from another provider; nothing Mistral
			// can read.
		case "tool_use":
			if b.ID == "" || b.Name == "" {
				return nil, mistralMessagesReject("tool_use requires id and name")
			}
			args := []byte("{}")
			if !rawNull(b.Input) {
				var compact bytes.Buffer
				if json.Compact(&compact, b.Input) != nil || compact.Len() == 0 || compact.Bytes()[0] != '{' {
					return nil, mistralMessagesReject("tool_use input must be an object")
				}
				args = compact.Bytes()
			}
			call := mistralChatCall{ID: mistralToolCallID(b.ID), Type: "function"}
			call.Function.Name, call.Function.Arguments = b.Name, string(args)
			msg.ToolCalls = append(msg.ToolCalls, call)
		default:
			return nil, mistralMessagesReject("assistant content block type %q is not supported by the Mistral pool", b.Type)
		}
	}
	if text.Len() == 0 && !hasThought && len(msg.ToolCalls) == 0 {
		return nil, nil
	}
	msg.Content = text.String()
	if hasThought && thought.Len() > 0 {
		t := thought.String()
		msg.ReasoningContent = &t
	}
	return []mistralChatMessage{msg}, nil
}

func anthropicTools(raw json.RawMessage) ([]mistralChatTool, error) {
	var tools []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return nil, mistralMessagesReject("tools must be an array")
	}
	out := make([]mistralChatTool, 0, len(tools))
	for _, t := range tools {
		if t.Type != "" && t.Type != "custom" {
			return nil, mistralMessagesReject("Anthropic server tool %q is not available on the Mistral pool; only custom function tools are supported", t.Type)
		}
		if t.Name == "" || rawNull(t.InputSchema) {
			return nil, mistralMessagesReject("each tool requires name and input_schema")
		}
		var ct mistralChatTool
		ct.Type = "function"
		ct.Function.Name, ct.Function.Description, ct.Function.Parameters = t.Name, t.Description, t.InputSchema
		out = append(out, ct)
	}
	return out, nil
}

func anthropicToolChoice(out *mistralChatRequest, raw json.RawMessage) error {
	var c struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse *bool  `json:"disable_parallel_tool_use"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return mistralMessagesReject("tool_choice must be an object")
	}
	switch c.Type {
	case "auto":
		out.ToolChoice = "auto"
	case "any":
		out.ToolChoice = "any"
	case "none":
		out.ToolChoice = "none"
	case "tool":
		if c.Name == "" {
			return mistralMessagesReject("tool_choice type tool requires name")
		}
		out.ToolChoice = map[string]any{"type": "function", "function": map[string]string{"name": c.Name}}
	default:
		return mistralMessagesReject("tool_choice.type must be auto, any, tool or none")
	}
	if c.DisableParallelToolUse != nil && *c.DisableParallelToolUse {
		f := false
		out.ParallelToolCalls = &f
	}
	return nil
}

// ---- response side ----

type mistralChatUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *mistralChatUsage) anthropic() map[string]any {
	var prompt, out, cached int64
	if u != nil {
		if u.PromptTokens != nil {
			prompt = *u.PromptTokens
		}
		if u.CompletionTokens != nil {
			out = *u.CompletionTokens
		}
		if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
			cached = *u.PromptTokensDetails.CachedTokens
		}
	}
	return map[string]any{"input_tokens": max(0, prompt-cached), "cache_creation_input_tokens": 0, "cache_read_input_tokens": cached, "output_tokens": out}
}

type mistralChatToolDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type mistralChatChoice struct {
	Message *struct {
		Content          *string                `json:"content"`
		ReasoningContent *string                `json:"reasoning_content"`
		ToolCalls        []mistralChatToolDelta `json:"tool_calls"`
	} `json:"message"`
	Delta *struct {
		Content          *string                `json:"content"`
		ReasoningContent *string                `json:"reasoning_content"`
		ToolCalls        []mistralChatToolDelta `json:"tool_calls"`
	} `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type mistralChatReply struct {
	ID      string              `json:"id"`
	Model   string              `json:"model"`
	Choices []mistralChatChoice `json:"choices"`
	Usage   *mistralChatUsage   `json:"usage"`
}

func anthropicStopReason(finish string) string {
	switch finish {
	case "length", "model_length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	}
	return "end_turn"
}

func anthropicMessageID(id string) string {
	if id == "" || strings.HasPrefix(id, "msg_") {
		return "msg_" + strings.TrimPrefix(id, "msg_")
	}
	return "msg_" + id
}

func anthropicToolInput(args string) (json.RawMessage, error) {
	if strings.TrimSpace(args) == "" {
		return json.RawMessage("{}"), nil
	}
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(args)) != nil || compact.Bytes()[0] != '{' {
		return nil, errors.New("upstream tool call arguments are not a JSON object")
	}
	return compact.Bytes(), nil
}

// mistralChatToMessage converts a complete, already normalized Chat answer.
func mistralChatToMessage(body []byte, fallbackModel string) (map[string]any, error) {
	var reply mistralChatReply
	if json.Unmarshal(body, &reply) != nil || len(reply.Choices) != 1 || reply.Choices[0].Message == nil {
		return nil, errors.New("upstream Chat answer has no single message choice")
	}
	c := reply.Choices[0]
	content := []any{}
	if t := c.Message.ReasoningContent; t != nil && *t != "" {
		content = append(content, map[string]any{"type": "thinking", "thinking": *t, "signature": ""})
	}
	if t := c.Message.Content; t != nil && *t != "" {
		content = append(content, map[string]any{"type": "text", "text": *t})
	}
	for _, tc := range c.Message.ToolCalls {
		input, err := anthropicToolInput(tc.Function.Arguments)
		if err != nil {
			return nil, err
		}
		content = append(content, map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input})
	}
	finish := ""
	if c.FinishReason != nil {
		finish = *c.FinishReason
	}
	model := reply.Model
	if model == "" {
		model = fallbackModel
	}
	return map[string]any{"id": anthropicMessageID(reply.ID), "type": "message", "role": "assistant", "model": model, "content": content,
		"stop_reason": anthropicStopReason(finish), "stop_sequence": nil, "usage": reply.Usage.anthropic()}, nil
}

func anthropicErrorType(status int) string {
	switch {
	case status == 400 || status == 422:
		return "invalid_request_error"
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 413:
		return "request_too_large"
	case status == 429:
		return "rate_limit_error"
	case status == 529:
		return "overloaded_error"
	}
	return "api_error"
}

// anthropicErrorBody turns an OpenAI-style error into Anthropic's envelope.
// A body that already is one passes through.
func anthropicErrorBody(status int, body []byte) []byte {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		if t, _ := m["type"].(string); t == "error" {
			if e, ok := m["error"].(map[string]any); ok {
				if _, ok := e["message"].(string); ok {
					return body
				}
			}
		}
	}
	typ, msg := anthropicErrorType(status), ""
	if m != nil {
		switch e := m["error"].(type) {
		case map[string]any:
			msg, _ = e["message"].(string)
			if t, _ := e["type"].(string); t != "" && strings.HasSuffix(t, "_error") {
				typ = t
			}
		case string:
			msg = e
		}
		if msg == "" {
			msg, _ = m["message"].(string)
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	out, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}})
	return out
}

// mistralMessagesWriter rewrites what the Chat pipeline writes into the
// Messages protocol. SSE is translated event by event as it arrives, so the
// caller still sees the first token as soon as Mistral sends it.
type mistralMessagesWriter struct {
	http.ResponseWriter
	model        string
	clientStream bool

	status     int
	sse        bool
	headerDone bool
	pending    []byte
	ended      bool

	started, stopped, failed bool
	blockOpen                bool
	blockType                string
	index                    int
	toolIndex                int
	finish                   string
	usage                    *mistralChatUsage
}

func newMistralMessagesWriter(w http.ResponseWriter, model string, stream bool) *mistralMessagesWriter {
	return &mistralMessagesWriter{ResponseWriter: w, model: model, clientStream: stream, toolIndex: -1}
}

func (m *mistralMessagesWriter) Unwrap() http.ResponseWriter { return m.ResponseWriter }

func (m *mistralMessagesWriter) WriteHeader(code int) {
	if m.status != 0 {
		return
	}
	m.status = code
	m.Header().Del("Content-Length")
	m.sse = strings.HasPrefix(strings.ToLower(m.Header().Get("Content-Type")), "text/event-stream")
	if m.sse {
		m.headerDone = true
		m.ResponseWriter.WriteHeader(code)
	}
}

func (m *mistralMessagesWriter) Write(b []byte) (int, error) {
	if m.status == 0 {
		m.WriteHeader(http.StatusOK)
	}
	m.pending = append(m.pending, b...)
	if m.sse {
		if err := m.drainEvents(); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	if json.Valid(m.pending) {
		if err := m.flushJSON(); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (m *mistralMessagesWriter) emit(event string, v any) error {
	data, _ := json.Marshal(v)
	buf := make([]byte, 0, len(event)+len(data)+16)
	buf = append(buf, "event: "...)
	buf = append(buf, event...)
	buf = append(buf, "\ndata: "...)
	buf = append(buf, data...)
	buf = append(buf, '\n', '\n')
	_, err := m.ResponseWriter.Write(buf)
	return err
}

func (m *mistralMessagesWriter) flushJSON() error {
	body := m.pending
	m.pending = nil
	status := m.status
	h := m.Header()
	var out []byte
	if status >= 200 && status < 300 {
		msg, err := mistralChatToMessage(body, m.model)
		if err != nil {
			status = http.StatusBadGateway
			out, _ = json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "upstream answer could not be represented as an Anthropic message: " + err.Error()}})
		} else if m.clientStream {
			h.Set("Content-Type", "text/event-stream")
			h.Set("Cache-Control", "no-cache")
			m.headerDone = true
			m.ResponseWriter.WriteHeader(status)
			return m.streamWhole(msg)
		} else {
			out, _ = json.Marshal(msg)
		}
	} else {
		out = anthropicErrorBody(status, body)
	}
	h.Set("Content-Type", "application/json")
	m.headerDone = true
	m.ResponseWriter.WriteHeader(status)
	_, err := m.ResponseWriter.Write(out)
	return err
}

// streamWhole serves a stream request whose upstream answered with one JSON.
func (m *mistralMessagesWriter) streamWhole(msg map[string]any) error {
	usage := msg["usage"]
	start := map[string]any{}
	for k, v := range msg {
		start[k] = v
	}
	start["content"], start["stop_reason"] = []any{}, nil
	start["usage"] = map[string]any{"input_tokens": 0, "output_tokens": 0}
	if err := m.emit("message_start", map[string]any{"type": "message_start", "message": start}); err != nil {
		return err
	}
	for i, raw := range msg["content"].([]any) {
		b := raw.(map[string]any)
		var initial, delta map[string]any
		switch b["type"] {
		case "thinking":
			initial = map[string]any{"type": "thinking", "thinking": "", "signature": ""}
			delta = map[string]any{"type": "thinking_delta", "thinking": b["thinking"]}
		case "text":
			initial = map[string]any{"type": "text", "text": ""}
			delta = map[string]any{"type": "text_delta", "text": b["text"]}
		default:
			initial = map[string]any{"type": "tool_use", "id": b["id"], "name": b["name"], "input": map[string]any{}}
			delta = map[string]any{"type": "input_json_delta", "partial_json": string(b["input"].(json.RawMessage))}
		}
		if err := m.emit("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": initial}); err != nil {
			return err
		}
		if err := m.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": delta}); err != nil {
			return err
		}
		if err := m.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": i}); err != nil {
			return err
		}
	}
	if err := m.emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": msg["stop_reason"], "stop_sequence": nil}, "usage": usage}); err != nil {
		return err
	}
	m.started, m.stopped = true, true
	return m.emit("message_stop", map[string]any{"type": "message_stop"})
}

func (m *mistralMessagesWriter) drainEvents() error {
	for {
		i := bytes.Index(m.pending, []byte("\n\n"))
		sep := 2
		if j := bytes.Index(m.pending, []byte("\r\n\r\n")); j >= 0 && (i < 0 || j < i) {
			i, sep = j, 4
		}
		if i < 0 {
			return nil
		}
		ev := m.pending[:i]
		m.pending = m.pending[i+sep:]
		if err := m.handleEvent(ev); err != nil {
			return err
		}
		if len(m.pending) == 0 {
			m.pending = nil
		}
	}
}

func (m *mistralMessagesWriter) handleEvent(ev []byte) error {
	if len(bytes.TrimSpace(ev)) == 0 {
		return nil
	}
	event, data, real := sseFields(append(append([]byte(nil), ev...), '\n', '\n'))
	if !real {
		// Keep-alive comments stay comments; Anthropic clients ignore them.
		_, err := m.ResponseWriter.Write(append(append([]byte(nil), ev...), '\n', '\n'))
		return err
	}
	if m.stopped || m.failed {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return m.finishStream()
	}
	if isErr, st, payload := sseError(event, data); isErr {
		m.failed = true
		if st == 0 || st == http.StatusOK {
			st = http.StatusBadGateway
		}
		var body map[string]any
		_ = json.Unmarshal(anthropicErrorBody(st, payload), &body)
		return m.emit("error", body)
	}
	var chunk mistralChatReply
	if json.Unmarshal(data, &chunk) != nil {
		return nil
	}
	if err := m.ensureStarted(chunk.ID, chunk.Model); err != nil {
		return err
	}
	if chunk.Usage != nil {
		m.usage = chunk.Usage
	}
	for _, c := range chunk.Choices {
		if d := c.Delta; d != nil {
			if d.ReasoningContent != nil && *d.ReasoningContent != "" {
				if err := m.openBlock("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""}); err != nil {
					return err
				}
				if err := m.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": m.index, "delta": map[string]any{"type": "thinking_delta", "thinking": *d.ReasoningContent}}); err != nil {
					return err
				}
			}
			if d.Content != nil && *d.Content != "" {
				if err := m.openBlock("text", map[string]any{"type": "text", "text": ""}); err != nil {
					return err
				}
				if err := m.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": m.index, "delta": map[string]any{"type": "text_delta", "text": *d.Content}}); err != nil {
					return err
				}
			}
			for k, tc := range d.ToolCalls {
				idx := k
				if tc.Index != nil {
					idx = *tc.Index
				}
				if tc.ID != "" || m.blockType != "tool_use" || idx != m.toolIndex {
					if err := m.closeBlock(); err != nil {
						return err
					}
					m.toolIndex = idx
					if err := m.openBlock("tool_use", map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": map[string]any{}}); err != nil {
						return err
					}
				}
				if tc.Function.Arguments != "" {
					if err := m.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": m.index, "delta": map[string]any{"type": "input_json_delta", "partial_json": tc.Function.Arguments}}); err != nil {
						return err
					}
				}
			}
		}
		if c.FinishReason != nil && *c.FinishReason != "" {
			m.finish = *c.FinishReason
		}
	}
	return nil
}

func (m *mistralMessagesWriter) ensureStarted(id, model string) error {
	if m.started {
		return nil
	}
	m.started = true
	if model == "" {
		model = m.model
	}
	return m.emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": anthropicMessageID(id), "type": "message", "role": "assistant", "model": model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0}}})
}

// openBlock starts a block of kind unless one is already open. A tool_use
// always starts its own block; the caller closes the previous one first.
func (m *mistralMessagesWriter) openBlock(kind string, initial map[string]any) error {
	if m.blockOpen && m.blockType == kind && kind != "tool_use" {
		return nil
	}
	if err := m.closeBlock(); err != nil {
		return err
	}
	if m.blockType != "" || m.index > 0 {
		m.index++
	}
	m.blockOpen, m.blockType = true, kind
	return m.emit("content_block_start", map[string]any{"type": "content_block_start", "index": m.index, "content_block": initial})
}

func (m *mistralMessagesWriter) closeBlock() error {
	if !m.blockOpen {
		return nil
	}
	m.blockOpen = false
	return m.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": m.index})
}

func (m *mistralMessagesWriter) finishStream() error {
	if m.stopped || m.failed {
		return nil
	}
	if err := m.ensureStarted("", ""); err != nil {
		return err
	}
	if err := m.closeBlock(); err != nil {
		return err
	}
	m.stopped = true
	if err := m.emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": anthropicStopReason(m.finish), "stop_sequence": nil}, "usage": m.usage.anthropic()}); err != nil {
		return err
	}
	return m.emit("message_stop", map[string]any{"type": "message_stop"})
}

// end completes whatever the pipeline left open. A stream that reported its
// finish reason but no [DONE] is complete; one that ended before any finish
// reason gets an error event rather than an invented stop.
func (m *mistralMessagesWriter) end() {
	if m.ended {
		return
	}
	m.ended = true
	if m.sse {
		if len(bytes.TrimSpace(m.pending)) > 0 {
			_ = m.handleEvent(m.pending)
		}
		m.pending = nil
		if !m.started || m.stopped || m.failed {
			return
		}
		if m.finish != "" {
			_ = m.finishStream()
			return
		}
		m.failed = true
		_ = m.emit("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "upstream stream ended before the answer finished"}})
		return
	}
	if m.status != 0 && !m.headerDone {
		if len(m.pending) > 0 && json.Valid(m.pending) {
			_ = m.flushJSON()
			return
		}
		m.headerDone = true
		m.ResponseWriter.WriteHeader(m.status)
		if len(m.pending) > 0 {
			_, _ = m.ResponseWriter.Write(m.pending)
		}
		m.pending = nil
	}
}
