package factory

import (
	"encoding/json"
	"net/http"
	"strings"
)

// ContextManagementBeta is the beta Factory's Anthropic route needs beside a
// body's context_management field: without it the body is refused with 400
// "context_management: Extra inputs are not permitted" (measured 2026-12-02).
const ContextManagementBeta = "context-management-2025-06-27"

// droppedAnthropicBetas are never forwarded. claude-code and oauth are
// another client's identity flags that droid does not send; the others are
// answered by Factory's Anthropic workspace with 400 "Unexpected value(s)"
// (measured 2026-12-02), which would fail the whole request.
var droppedAnthropicBetas = map[string]bool{
	"claude-code-20250219":            true,
	"oauth-2025-04-20":                true,
	"prompt-caching-evict-2026-05-12": true,
	"timing-2026-09-09":               true,
	"thinking-resumption-2026-07-17":  true,
}

// FilterAnthropicBetas joins the caller's Anthropic-Beta values (repeated
// headers or comma lists) without dropped, learned-rejected or duplicate
// flags, keeping the caller's order and spelling.
func FilterAnthropicBetas(values []string, rejected func(string) bool) string {
	seen := map[string]bool{}
	var kept []string
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			token := strings.TrimSpace(part)
			lower := strings.ToLower(token)
			if token == "" || seen[lower] || droppedAnthropicBetas[lower] || rejected != nil && rejected(lower) {
				continue
			}
			seen[lower] = true
			kept = append(kept, token)
		}
	}
	return strings.Join(kept, ",")
}

// AnthropicBetaHas reports whether a comma list carries flag.
func AnthropicBetaHas(list, flag string) bool {
	for _, part := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(part), flag) {
			return true
		}
	}
	return false
}

// AnthropicBetaAppend adds flag to a comma list unless it is already there.
func AnthropicBetaAppend(list, flag string) string {
	list = strings.TrimSpace(list)
	if AnthropicBetaHas(list, flag) {
		return list
	}
	if list == "" {
		return flag
	}
	return list + "," + flag
}

// AnthropicBetaWithout removes the flags in drop (lower case) from a list.
func AnthropicBetaWithout(list string, drop map[string]bool) string {
	var kept []string
	for _, part := range strings.Split(list, ",") {
		token := strings.TrimSpace(part)
		if token != "" && !drop[strings.ToLower(token)] {
			kept = append(kept, token)
		}
	}
	return strings.Join(kept, ",")
}

// RejectedAnthropicBetas reads the flags named by Anthropic's
// `Unexpected value(s) `a`, `b` for the `anthropic-beta` header` 400.
func RejectedAnthropicBetas(status int, body []byte) []string {
	if status != http.StatusBadRequest || len(body) == 0 {
		return nil
	}
	msg := string(body)
	var doc struct {
		Message string `json:"message"`
		Error   *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &doc) == nil {
		if doc.Error != nil && strings.TrimSpace(doc.Error.Message) != "" {
			msg = doc.Error.Message
		} else if strings.TrimSpace(doc.Message) != "" {
			msg = doc.Message
		}
	}
	const prefix, suffix = "Unexpected value(s)", "for the `anthropic-beta` header"
	start := strings.Index(msg, prefix)
	if start < 0 {
		return nil
	}
	rest := msg[start+len(prefix):]
	end := strings.Index(rest, suffix)
	if end < 0 {
		return nil
	}
	segment := rest[:end]
	var out []string
	for {
		open := strings.IndexByte(segment, '`')
		if open < 0 {
			break
		}
		segment = segment[open+1:]
		closing := strings.IndexByte(segment, '`')
		if closing < 0 {
			break
		}
		if token := strings.ToLower(strings.TrimSpace(segment[:closing])); token != "" {
			out = append(out, token)
		}
		segment = segment[closing+1:]
	}
	return out
}
