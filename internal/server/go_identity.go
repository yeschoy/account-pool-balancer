package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"account-pool-balancer/internal/config"
)

// goIdentity keeps conversation identity separate from model-scoped cache
// preference. The returned hashes are internal; only source enums are logged.
func (s *Server) goIdentity(cfg *config.Config, scope string, h http.Header, body map[string]any) (Identity, string, string) {
	clean := make(map[string]any, len(body))
	for k, v := range body {
		if k != "prompt_cache_key" {
			clean[k] = v
		}
	}
	hint, source := "", "none"
	if v, ok := validValue(lookup(body, "prompt_cache_key")); ok {
		hint, source = v, "body.prompt_cache_key"
	}
	if hint == "" {
		for _, name := range []string{"X-Prompt-Cache-Key", "Prompt-Cache-Key"} {
			if v, ok := validValue(headerValue(h, name)); ok {
				hint, source = v, "header.prompt_cache_key"
				break
			}
		}
	}
	cache := ""
	if hint != "" {
		cache = s.fingerprint(scope, "go-cache:"+lookup(body, "model"), hint)
	}
	ident := s.goSessionIdentity(cfg, scope, h, clean)
	return ident, cache, source
}

// goSessionIdentity lets explicit X-Opencode-Session take precedence over
// generic session headers/body fields, while preserving previous_response_id
// and administrator-configured custom sessionHeaders.
func (s *Server) goSessionIdentity(cfg *config.Config, scope string, h http.Header, body map[string]any) Identity {
	if v, ok := validValue(lookup(body, "previous_response_id")); ok {
		return Identity{Source: "body", KeyType: "previous_response_id", Confidence: "explicit", Fingerprint: s.responseFingerprint(scope, v)}
	}
	for _, name := range cfg.Routing.SessionHeaders {
		if v, ok := validValue(headerValue(h, name)); ok {
			return Identity{Source: "header", KeyType: "custom_header", Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
		}
	}
	if v, ok := validValue(headerValue(h, "X-Opencode-Session")); ok {
		return Identity{Source: "header", KeyType: "opencode_session", Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
	}
	return s.identityWithStable(cfg, scope, h, body, nil, claudeUserSession, goStableConversation)
}

// goStableConversation matches stableConversation byte for byte while both
// texts fit the 4096-byte clip, and appends a digest of the full text once
// either side is longer. Coding agents prepend large environment blocks to
// the first user message, so distinct conversations used to collapse onto
// one message_hmac fingerprint and one synthesized x-opencode-session.
func goStableConversation(body map[string]any) string {
	sys, user := conversationTexts(body)
	if sys == "" && user == "" {
		return ""
	}
	if len(sys) <= 4096 && len(user) <= 4096 {
		out, _ := json.Marshal([2]string{clip(sys, 4096), clip(user, 4096)})
		return string(out)
	}
	digest := sha256.New()
	digest.Write([]byte(sys))
	digest.Write([]byte{0})
	digest.Write([]byte(user))
	out, _ := json.Marshal([3]string{clip(sys, 4096), clip(user, 4096), hex.EncodeToString(digest.Sum(nil))})
	return string(out)
}

// passthroughGoSession preserves a caller-supplied x-opencode-session header
// verbatim when it has enough length to avoid cross-tenant collisions on a
// shared upstream account (rejecting degenerate values like "1" or "test").
func passthroughGoSession(h http.Header) string {
	if v, ok := validValue(headerValue(h, "X-Opencode-Session")); ok && len(v) >= 8 {
		return v
	}
	return ""
}

func goClientFamily(h http.Header, body map[string]any) string {
	ua := strings.ToLower(h.Get("User-Agent"))
	switch {
	case strings.Contains(ua, "codex"):
		return "codex"
	case strings.Contains(ua, "claude"):
		return "claude-code"
	case strings.Contains(ua, "opencode"):
		return "opencode"
	case strings.Contains(ua, "pi/") || strings.Contains(ua, "pi-agent"):
		return "pi"
	}
	if strings.Contains(strings.ToLower(h.Get("Originator")), "codex") ||
		headerValue(h, "X-Codex-Session-Id") != "" ||
		headerValue(h, "X-Codex-Thread-Id") != "" ||
		headerValue(h, "X-Codex-Conversation-Id") != "" ||
		headerValue(h, "X-Codex-Parent-Thread-Id") != "" ||
		headerValue(h, "X-Codex-Parent-Session-Id") != "" {
		return "codex"
	}
	if headerValue(h, "X-Claude-Code-Session-Id") != "" ||
		headerValue(h, "X-Claude-Session-Id") != "" ||
		headerValue(h, "X-Claude-Code-Parent-Session-Id") != "" ||
		headerValue(h, "X-Claude-Code-Parent-Agent-Id") != "" ||
		claudeUserSession(lookup(body, "metadata.user_id")) != "" ||
		claudeUserSession(lookup(body, "user")) != "" ||
		hasClaudeJSONSession(lookup(body, "metadata.user_id")) ||
		hasClaudeJSONSession(lookup(body, "user")) {
		return "claude-code"
	}
	return "other"
}

func hasClaudeJSONSession(uid string) bool {
	uid = strings.TrimSpace(uid)
	if !strings.HasPrefix(uid, "{") {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(uid), &fields) != nil {
		return false
	}
	var value string
	if json.Unmarshal(fields["claude_session_id"], &value) == nil {
		if _, ok := validValue(value); ok {
			return true
		}
	}
	return false
}

func goUserAgent(ua string) string {
	return gatewayUserAgent(ua, "account-pool-balancer/go-gateway")
}

// Preserve supplied client identities; generic libraries get this gateway's
// own honest product name, never an invented browser or official-client UA.
func gatewayUserAgent(ua, fallback string) string {
	lower := strings.ToLower(strings.TrimSpace(ua))
	for _, product := range []string{"codex", "claude", "opencode", "pi-agent"} {
		if strings.Contains(lower, product) {
			return ua
		}
	}
	for _, generic := range []string{"go-http-client", "curl/", "python-requests", "python-httpx", "openai/", "anthropic/", "node-fetch", "undici"} {
		if strings.HasPrefix(lower, generic) {
			return fallback
		}
	}
	if lower == "" {
		return fallback
	}
	return ua
}

// A response chain reuses its original opaque session across continuation and
// checkpoint restoration. Native client/cache fields in the body remain intact.
func (s *Server) goUpstreamSession(cfg *config.Config, scope string, h http.Header, body map[string]any, ident Identity) string {
	if ident.KeyType == "previous_response_id" {
		if session := s.pool.UpstreamSession(ident.Fingerprint); session != "" {
			return session
		}
		clean := make(map[string]any, len(body))
		for k, v := range body {
			if k != "previous_response_id" && k != "prompt_cache_key" {
				clean[k] = v
			}
		}
		ident = s.goSessionIdentity(cfg, scope, h, clean)
	}
	if raw := passthroughGoSession(h); raw != "" {
		return raw
	}
	if ident.Fingerprint == "" {
		return ""
	}
	return "apb-" + ident.Fingerprint
}
