package factory

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestFilterAnthropicBetas(t *testing.T) {
	rejected := func(flag string) bool { return flag == "learned-2026-01-01" }
	got := FilterAnthropicBetas([]string{
		"claude-code-20250219, Interleaved-Thinking-2025-05-14",
		"oauth-2025-04-20,prompt-caching-evict-2026-05-12,timing-2026-09-09",
		"thinking-resumption-2026-07-17, ,interleaved-thinking-2025-05-14,learned-2026-01-01,context-management-2025-06-27",
	}, rejected)
	if want := "Interleaved-Thinking-2025-05-14,context-management-2025-06-27"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if FilterAnthropicBetas(nil, nil) != "" {
		t.Fatal("empty input produced flags")
	}
	if got := AnthropicBetaAppend("a", "b"); got != "a,b" || AnthropicBetaAppend("a, B", "b") != "a, B" || AnthropicBetaAppend("", "b") != "b" {
		t.Fatal(got)
	}
	if got := AnthropicBetaWithout("a, b,c", map[string]bool{"b": true}); got != "a,c" {
		t.Fatal(got)
	}
}

func TestRejectedAnthropicBetas(t *testing.T) {
	// The body Factory returned on 2026-12-02 for a flag it does not offer.
	body := []byte("{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"Unexpected value(s) `timing-2026-09-09`, `Bogus-Beta` for the `anthropic-beta` header. Please consult our documentation at docs.claude.com or try again without the header.\"}}")
	if got := RejectedAnthropicBetas(400, body); !reflect.DeepEqual(got, []string{"timing-2026-09-09", "bogus-beta"}) {
		t.Fatal(got)
	}
	for _, v := range []struct {
		status int
		body   string
	}{
		{500, string(body)},
		{400, `{"error":{"message":"context_management: Extra inputs are not permitted"}}`},
		{400, "Unexpected value(s) `x` for the `model` field"},
		{400, ""},
	} {
		if got := RejectedAnthropicBetas(v.status, []byte(v.body)); got != nil {
			t.Fatalf("%d %s: %v", v.status, v.body, got)
		}
	}
}

// The thinking matrix measured against Factory's Anthropic route on
// 2026-12-02 (see claudeThinkingFor).
func TestNormalizeClaudeThinkingMatrix(t *testing.T) {
	adaptive := []string{"claude-sonnet-5", "claude-opus-5", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-4-8", "claude-opus-4-7", "claude-fable-5", "claude-fable-5.1", "claude-fable-5.2", "claude-opus-5-5-fast", "claude-opus-4-8-fast", "claude-opus-5-fast"}
	for _, model := range adaptive {
		out, changed := NormalizeClaudeThinking(model, []byte(`{"model":"m","thinking":{"type":"enabled","budget_tokens":30000,"display":"summarized"},"output_config":{"format":{"type":"text"}},"messages":[]}`))
		var doc struct {
			Thinking map[string]any `json:"thinking"`
			Output   map[string]any `json:"output_config"`
		}
		if !changed || json.Unmarshal(out, &doc) != nil || doc.Thinking["type"] != "adaptive" || doc.Thinking["budget_tokens"] != nil || doc.Thinking["display"] != "summarized" || doc.Output["effort"] != "max" || doc.Output["format"] == nil {
			t.Fatalf("%s: %s", model, out)
		}
	}
	for _, model := range []string{"claude-sonnet-4-6", "claude-haiku-4-5-20251001", "claude-sonnet-4-5", "gpt-5.4", "minimax-m2.7"} {
		in := []byte(`{"thinking":{"type":"enabled","budget_tokens":2048}}`)
		if out, changed := NormalizeClaudeThinking(model, in); changed || string(out) != string(in) {
			t.Fatalf("%s rewritten: %s", model, out)
		}
	}
	disabled := map[string]string{
		"claude-opus-5-5": `{"output_config":{"effort":"low"},"thinking":{"type":"adaptive"}}`, "claude-opus-5-5-fast": `{"output_config":{"effort":"low"},"thinking":{"type":"adaptive"}}`,
		"claude-fable-5.2":  `{"output_config":{"effort":"low"},"thinking":{"type":"adaptive"}}`,
		"claude-sonnet-5-5": `{"thinking":{"type":"between_tools"}}`,
		"claude-sonnet-5":   `{"thinking":{"type":"disabled"}}`, "claude-opus-5": `{"thinking":{"type":"disabled"}}`, "claude-haiku-5-5": `{"thinking":{"type":"disabled"}}`, "claude-opus-4-8": `{"thinking":{"type":"disabled"}}`,
	}
	for model, want := range disabled {
		out, _ := NormalizeClaudeThinking(model, []byte(`{"thinking":{"type":"disabled"}}`))
		if string(out) != want {
			t.Fatalf("%s disabled: got %s want %s", model, out, want)
		}
	}
	// An explicit effort wins over the mapped budget; adaptive is untouched.
	out, _ := NormalizeClaudeThinking("claude-opus-5", []byte(`{"thinking":{"type":"enabled","budget_tokens":1024},"output_config":{"effort":"xhigh"}}`))
	if string(out) != `{"output_config":{"effort":"xhigh"},"thinking":{"type":"adaptive"}}` {
		t.Fatal(string(out))
	}
	if _, changed := NormalizeClaudeThinking("claude-opus-5", []byte(`{"thinking":{"type":"adaptive"}}`)); changed {
		t.Fatal("adaptive rewritten")
	}
	for budget, want := range map[int64]string{1: "low", 4096: "low", 4097: "medium", 12288: "medium", 24576: "high", 24577: "max"} {
		if got := ClaudeEffortForBudget(budget); got != want {
			t.Fatalf("%d: %s", budget, got)
		}
	}
}
