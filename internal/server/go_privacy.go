package server

import (
	"encoding/json"
	"net/http"
	"strings"
)

var (
	goBodyOmitted    = []byte("[Go body omitted: identity redaction unavailable]")
	goBodyMarshalErr = []byte("[Go body omitted]")
	goRedactedJSON   = json.RawMessage(`"[REDACTED]"`)
	goTopPrivateKeys = [...]string{"prompt_cache_key", "promptCacheKey", "session_id", "conversation_id", "thread_id", "previous_response_id"}
	goMetaPrivateKeys = [...]string{"user_id", "session_id", "sessionId", "conversation_id", "thread_id", "parent_session_id", "project_id"}
)

func isGoPrivateHeaderLower(lower string) bool {
	return strings.Contains(lower, "session") || strings.Contains(lower, "conversation") || strings.Contains(lower, "thread") || strings.Contains(lower, "prompt-cache") || strings.Contains(lower, "prompt_cache") || strings.Contains(lower, "opencode-project")
}

func goPrivateHeaders(h http.Header) http.Header {
	out := h.Clone()
	for k := range out {
		if isGoPrivateHeaderLower(strings.ToLower(k)) {
			out[k] = []string{"[REDACTED]"}
		}
	}
	return out
}

func firstNonSpaceByte(b []byte) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return c
		}
	}
	return 0
}

// Only optional detail capture uses this projection; native request bytes are
// never changed. A malformed body is omitted rather than leaking identifiers.
func goPrivateBody(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	// Fast reject non-object payloads (e.g., SSE streams, plain text, null)
	// before invoking the JSON decoder.
	if firstNonSpaceByte(b) != '{' {
		return goBodyOmitted
	}
	// Decode only top-level fields into RawMessage so large messages/tools/choices
	// arrays are validated without allocating nested Go maps and slices.
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || m == nil {
		return goBodyOmitted
	}
	changed := false
	for _, k := range goTopPrivateKeys {
		if _, ok := m[k]; ok {
			m[k] = goRedactedJSON
			changed = true
		}
	}
	if rawMeta, ok := m["metadata"]; ok && firstNonSpaceByte(rawMeta) == '{' {
		var meta map[string]json.RawMessage
		if json.Unmarshal(rawMeta, &meta) == nil && meta != nil {
			metaChanged := false
			for _, k := range goMetaPrivateKeys {
				if _, ok := meta[k]; ok {
					meta[k] = goRedactedJSON
					metaChanged = true
				}
			}
			if metaChanged {
				outMeta, err := json.Marshal(meta)
				if err != nil {
					return goBodyMarshalErr
				}
				m["metadata"] = outMeta
				changed = true
			}
		}
	}
	if !changed {
		return b
	}
	out, err := json.Marshal(m)
	if err != nil {
		return goBodyMarshalErr
	}
	return out
}
