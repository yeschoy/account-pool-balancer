package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

var errMistralContent = errors.New("Upstream chat content cannot be represented as text and reasoning_content without loss")

// mistralChatResponse adapts only native Chat content lists. RawMessage preserves
// tool arguments, token counts and unknown fields; ordinary string chunks retain
// their original wire bytes. Responses/FIM and other providers never call it.
func mistralChatResponse(body []byte, stream bool) ([]byte, error) {
	if !mistralMayHaveContentList(body) {
		return body, nil
	}
	if !json.Valid(body) {
		return body, nil // errors and non-JSON events retain their native handling
	}
	root := scanMistralObject(body)
	if root == nil {
		return body, nil
	}
	choicesRaw := root.get("choices")
	if len(choicesRaw) == 0 || choicesRaw[0] != '[' {
		return body, nil
	}
	field := "message"
	if stream {
		field = "delta"
	}
	var choicesOut bytes.Buffer
	changed, last := false, 0
	for i := skipSpace(choicesRaw, 1); i < len(choicesRaw) && choicesRaw[i] != ']'; {
		end := skipValue(choicesRaw, i)
		if end < 0 {
			return body, nil
		}
		choice := scanMistralObject(choicesRaw[i:end])
		if choice != nil {
			if message := scanMistralObject(choice.get(field)); message != nil {
				content := bytes.TrimSpace(message.get("content"))
				if len(content) > 0 && content[0] == '[' {
					var answer, reasoning strings.Builder
					hasThinking := false
					for j := skipSpace(content, 1); j < len(content) && content[j] != ']'; {
						cend := skipValue(content, j)
						if cend < 0 {
							return nil, errMistralContent
						}
						chunk := scanMistralObject(content[j:cend])
						if chunk == nil {
							return nil, errMistralContent
						}
						switch mistralString(chunk.get("type")) {
						case "text":
							text, err := mistralTextChunkView(chunk)
							if err != nil {
								return nil, err
							}
							answer.WriteString(text)
						case "thinking":
							parts, err := mistralThinkingPartsView(chunk)
							if err != nil {
								return nil, err
							}
							for _, text := range parts {
								reasoning.WriteString(text)
							}
							hasThinking = true
						default:
							return nil, errMistralContent
						}
						j = skipSpace(content, cend)
						if j < len(content) && content[j] == ',' {
							j = skipSpace(content, j+1)
						}
					}
					if hasThinking {
						var existing string
						if raw := message.get("reasoning_content"); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
							var ok bool
							if existing, ok = mistralUnquoteString(raw); !ok {
								return nil, errMistralContent
							}
						}
						var rbuf bytes.Buffer
						rbuf.Grow(len(existing) + reasoning.Len() + 16)
						appendJSONString(&rbuf, existing+reasoning.String())
						message.set("reasoning_content", rbuf.Bytes())
					}
					var abuf bytes.Buffer
					abuf.Grow(answer.Len() + 16)
					appendJSONString(&abuf, answer.String())
					if cf, ok := message.field("content"); ok && !bytes.Equal(message.body[cf.start:cf.vs], []byte(`"content":`)) {
						message.set("content", nil)
						message.additions = append(message.additions, append([]byte(`"content":`), abuf.Bytes()...))
					} else {
						message.set("content", abuf.Bytes())
					}
					choice.set(field, message.render())
					if !changed {
						choicesOut.Grow(len(choicesRaw) + 64)
					}
					choicesOut.Write(choicesRaw[last:i])
					choice.writeSplice(&choicesOut)
					last, changed = end, true
				}
			}
		}
		i = skipSpace(choicesRaw, end)
		if i < len(choicesRaw) && choicesRaw[i] == ',' {
			i = skipSpace(choicesRaw, i+1)
		}
	}
	if !changed {
		return body, nil
	}
	choicesOut.Write(choicesRaw[last:])
	root.set("choices", choicesOut.Bytes())
	return root.render(), nil
}

// Native string deltas dominate streaming traffic. Avoid decoding maps just to
// discover that nothing needs adapting. Escaped keys conservatively use the
// full decoder; false positives are harmless, false negatives are not.
func mistralMayHaveContentList(body []byte) bool {
	if bytes.Contains(body, []byte(`\u`)) {
		return true
	}
	key := []byte(`"content"`)
	for rest := body; ; {
		i := bytes.Index(rest, key)
		if i < 0 {
			return false
		}
		rest = rest[i+len(key):]
		v := bytes.TrimLeft(rest, " \t\r\n")
		if len(v) == 0 || v[0] != ':' {
			continue
		}
		v = bytes.TrimLeft(v[1:], " \t\r\n")
		if len(v) > 0 && v[0] == '[' {
			return true
		}
	}
}

func mistralTextChunk(chunk map[string]json.RawMessage) (string, error) {
	var typ, text string
	if json.Unmarshal(chunk["type"], &typ) != nil || typ != "text" || json.Unmarshal(chunk["text"], &text) != nil || bytes.Equal(bytes.TrimSpace(chunk["text"]), []byte("null")) {
		return "", errMistralContent
	}
	for key := range chunk {
		if key != "type" && key != "text" {
			return "", errMistralContent
		}
	}
	return text, nil
}

// Share the exact plain-thinking boundary between response adaptation and
// redundant request-alias detection. Signed/reference/unknown metadata cannot
// be represented by an ordinary reasoning string.
func mistralThinkingTextParts(chunk map[string]json.RawMessage) ([]string, error) {
	for key, value := range chunk {
		switch key {
		case "type", "thinking", "closed":
		case "signature":
			if !bytes.Equal(bytes.TrimSpace(value), []byte("null")) && !bytes.Equal(bytes.TrimSpace(value), []byte(`""`)) {
				return nil, errMistralContent
			}
		default:
			return nil, errMistralContent
		}
	}
	var thoughts []map[string]json.RawMessage
	if json.Unmarshal(chunk["thinking"], &thoughts) != nil || thoughts == nil {
		return nil, errMistralContent
	}
	parts := make([]string, 0, len(thoughts))
	for _, thought := range thoughts {
		text, err := mistralTextChunk(thought)
		if err != nil {
			return nil, err
		}
		parts = append(parts, text)
	}
	return parts, nil
}

// Normalize a single complete event, never the full stream. Keep SSE metadata,
// comments, delimiters and terminal events; replace only the data lines.
func mistralChatEvent(event []byte) ([]byte, error) {
	if bytes.Count(event, []byte("data:")) <= 1 && !mistralMayHaveContentList(event) {
		return event, nil
	}
	_, data, _ := sseFields(event)
	normalized, err := mistralChatResponse(data, true)
	if err != nil || bytes.Equal(data, normalized) {
		return event, err
	}
	var out bytes.Buffer
	out.Grow(len(normalized) + 32)
	written := false
	for rest := event; len(rest) > 0; {
		var line []byte
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line, rest = rest[:nl+1], rest[nl+1:]
		} else {
			line, rest = rest, nil
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			out.Write(line)
			continue
		}
		if written {
			continue
		}
		out.WriteString("data: ")
		out.Write(normalized)
		switch {
		case bytes.HasSuffix(line, []byte("\r\n")):
			out.WriteString("\r\n")
		case bytes.HasSuffix(line, []byte("\n")):
			out.WriteByte('\n')
		}
		written = true
	}
	return out.Bytes(), nil
}

func mistralResponseFailure(res *attemptResult) *attemptResult {
	res.kind, res.status, res.terminal, res.category = outFailed, http.StatusBadGateway, "compatibility", "compatibility"
	res.contentType = "application/json"
	res.body, _ = json.Marshal(map[string]any{"error": map[string]string{"type": "api_error", "code": "upstream_content_unsupported", "message": errMistralContent.Error()}})
	return res
}
