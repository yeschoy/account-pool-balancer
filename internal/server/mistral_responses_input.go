package server

import (
	"bytes"
	"encoding/json"
	"strings"
)

type mistralResponsesInputEntry struct {
	start, end int
	replaced   []byte
}

// mistralResponsesInputSplice adapts observed OpenAI Responses history items
// that Mistral's stateless /v1/responses endpoint rejects with 400:
//   - reasoning items carrying non-null string encrypted_content: strip
//     encrypted_content when plaintext content or summary is present, or omit
//     encrypted-only reasoning items that carry neither.
//   - custom_tool_call / custom_tool_call_output items (e.g. Codex apply_patch
//     history from another model): adapt into native function_call /
//     function_call_output while preserving call_id, name, output, and payload.
//
// Native Responses items (including reasoning with absent or null
// encrypted_content, function_call, function_call_output, and messages) stay
// byte-for-byte untouched.
func mistralResponsesInputSplice(raw []byte) (*mistralMessagesSplice, bool, error) {
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false, nil
	}
	if !bytes.Contains(raw, []byte("encrypted_content")) &&
		!bytes.Contains(raw, []byte("custom_tool_call")) &&
		!bytes.Contains(raw, []byte(`\u`)) {
		return nil, false, nil
	}

	var kept []mistralResponsesInputEntry
	changed := false
	for i := skipSpace(raw, 1); raw[i] != ']'; {
		end := skipValue(raw, i)
		entry := mistralResponsesInputEntry{start: i, end: end}
		if item := scanMistralObject(raw[i:end]); item != nil {
			drop, itemChanged, err := adaptMistralResponsesInputItem(item)
			if err != nil {
				return nil, false, err
			}
			if itemChanged {
				changed = true
				if drop {
					goto next
				}
				entry.replaced = item.render()
			}
		}
		kept = append(kept, entry)
	next:
		i = skipSpace(raw, end)
		if raw[i] == ',' {
			i = skipSpace(raw, i+1)
		}
	}
	if !changed {
		return nil, false, nil
	}

	size := 2 // '[' + ']'
	for idx, entry := range kept {
		if idx > 0 {
			size++ // ','
		}
		if entry.replaced != nil {
			size += len(entry.replaced)
		} else {
			size += entry.end - entry.start
		}
	}
	return &mistralMessagesSplice{
		size: size,
		write: func(out *bytes.Buffer) {
			out.WriteByte('[')
			for idx, entry := range kept {
				if idx > 0 {
					out.WriteByte(',')
				}
				if entry.replaced != nil {
					out.Write(entry.replaced)
				} else {
					out.Write(raw[entry.start:entry.end])
				}
			}
			out.WriteByte(']')
		},
	}, true, nil
}

func adaptMistralResponsesInputItem(item *mistralWireObject) (drop, changed bool, err error) {
	hasEncrypted := false
	var targetType string
	for _, f := range item.fields {
		switch f.key {
		case "encrypted_content":
			hasEncrypted = true
		case "type":
			switch mistralString(f.value) {
			case "reasoning":
				if targetType == "" {
					targetType = "reasoning"
				}
			case "custom_tool_call":
				targetType = "custom_tool_call"
			case "custom_tool_call_output":
				targetType = "custom_tool_call_output"
			}
		}
	}
	switch targetType {
	case "reasoning":
		if !hasEncrypted {
			return false, false, nil
		}
		if err := item.unique("type", "encrypted_content", "content", "summary"); err != nil {
			return false, false, err
		}
		enc := item.get("encrypted_content")
		if len(enc) == 0 || bytes.Equal(enc, []byte("null")) || enc[0] != '"' {
			return false, false, nil
		}
		if mistralJSONNonEmptyArray(item.get("content")) || mistralJSONNonEmptyArray(item.get("summary")) {
			item.set("encrypted_content", nil)
			return false, true, nil
		}
		return true, true, nil

	case "custom_tool_call":
		if err := item.unique("type", "call_id", "name", "input", "arguments"); err != nil {
			return false, false, err
		}
		if mistralString(item.get("call_id")) == "" || mistralString(item.get("name")) == "" || item.get("arguments") != nil {
			return false, false, nil
		}
		inputRaw := item.get("input")
		inputStr, ok := mistralUnquoteString(inputRaw)
		if !ok {
			return false, false, nil
		}
		argsRaw := mistralCustomToolCallArguments(inputRaw, inputStr)
		item.set("type", []byte(`"function_call"`))
		item.set("input", nil)
		item.set("arguments", argsRaw)
		return false, true, nil

	case "custom_tool_call_output":
		if err := item.unique("type", "call_id", "output"); err != nil {
			return false, false, err
		}
		if mistralString(item.get("call_id")) == "" || item.get("output") == nil {
			return false, false, nil
		}
		item.set("type", []byte(`"function_call_output"`))
		return false, true, nil
	}
	return false, false, nil
}

func mistralJSONNonEmptyArray(raw []byte) bool {
	if len(raw) < 2 || raw[0] != '[' {
		return false
	}
	i := skipSpace(raw, 1)
	return i < len(raw) && raw[i] != ']'
}

func mistralCustomToolCallArguments(inputRaw []byte, inputStr string) []byte {
	trimmed := strings.TrimSpace(inputStr)
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' && json.Valid([]byte(trimmed)) {
		return inputRaw
	}
	inner := mistralMarshalNoEscapeHTML(struct {
		Input string `json:"input"`
	}{Input: inputStr})
	return mistralMarshalNoEscapeHTML(string(inner))
}

func mistralMarshalNoEscapeHTML(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b
}
