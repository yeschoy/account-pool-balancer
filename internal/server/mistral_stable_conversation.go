package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"strings"
)

const mistralMaxLeadingItems = 12

var mistralGenericStarters = map[string]bool{
	"hello":           true,
	"continue":        true,
	"start":           true,
	"begin":           true,
	"proceed":         true,
	"resume":          true,
	"go ahead":        true,
	"keep going":      true,
	"please continue": true,
	"你好呀":             true,
	"你好啊":             true,
	"请继续":             true,
	"继续吧":             true,
	"开始吧":             true,
	"帮我看看":            true,
}

// mistralIsGenericShortStarter flags low-entropy openers ("hi", "你好", "继续",
// "hello", "continue", …) that cannot distinguish parallel headerless agent
// conversations on their own. Real tasks return false so turn 1 and turn 2+
// stay on the exact same fingerprint without scanning assistant turns.
func mistralIsGenericShortStarter(s string) bool {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.Trim(trimmed, "!?.。！？，,~…")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return true
	}
	if len([]rune(trimmed)) <= 4 {
		return true
	}
	return mistralGenericStarters[strings.ToLower(trimmed)]
}

type mistralConvAcc struct {
	sysBuf            [4]string
	userBuf           [6]string
	sysParts          []string
	userParts         []string
	anyMedia          bool
	lastUserHasMedia  bool
	firstAssistant    string
	postAssistantUser string
}

// mistralStableConversation builds the Mistral message_hmac fallback input.
//
// Performance & anti-collision design:
//   - Scans json.RawMessage directly with scanMistralObject (zero map[string]any
//     allocation per message, capped at mistralMaxLeadingItems).
//   - Collects ALL leading system/developer prompts and ALL user messages before
//     the first assistant turn, so Codex/agent layouts that put shared
//     <environment_context> / AGENTS.md in user[0] and the real task in user[1]
//     separate from turn 1 and remain 100% stable across turns 1..N.
//   - Stops immediately at the first assistant turn on real tasks (skipping
//     potentially huge assistant reasoning/tool_calls payloads entirely); only
//     when the last pre-assistant user message is a generic short opener
//     ("hi", "你好", "继续", …) does it read the first assistant + first
//     post-assistant user turn so turns 2..N diverge cleanly.
//   - Preserves byte-identical legacy [2]string JSON when there is at most one
//     short (<= 4096B) system and one short (<= 4096B) text-only user message
//     with no turn-2 specialization.
//   - For long/multi-preamble/multimodal/specialized conversations, streams
//     directly into SHA-256 with a zero-regex, zero-allocation volatile
//     timestamp normalizer (dates/clocks stripped from hash only, never from
//     the forwarded body).
func mistralStableConversation(body map[string]any) string {
	var acc mistralConvAcc
	acc.sysParts = acc.sysBuf[:0]
	acc.userParts = acc.userBuf[:0]

	if v, ok := body["system"]; ok {
		if t := contentText(v); t != "" {
			acc.sysParts = append(acc.sysParts, t)
		}
	}
	if v, ok := body["instructions"].(string); ok && v != "" {
		acc.sysParts = append(acc.sysParts, v)
	}
	if v, ok := body["systemInstruction"]; ok {
		if t := geminiPartsText(v); t != "" {
			acc.sysParts = append(acc.sysParts, t)
		}
	}

	switch msgs := body["messages"].(type) {
	case json.RawMessage:
		scanMistralRawItems(msgs, &acc)
	case []any:
		scanMistralDecodedItems(msgs, &acc)
	}

	switch in := body["input"].(type) {
	case json.RawMessage:
		raw := trimJSONSpace(in)
		if len(raw) > 0 && raw[0] == '"' {
			if len(acc.userParts) == 0 {
				if s := mistralFastString(raw); s != "" {
					acc.userParts = append(acc.userParts, s)
				}
			}
		} else if len(raw) > 0 && raw[0] == '[' {
			scanMistralRawItems(raw, &acc)
		}
	case string:
		if in != "" && len(acc.userParts) == 0 {
			acc.userParts = append(acc.userParts, in)
		}
	case []any:
		scanMistralDecodedItems(in, &acc)
	}

	if contents, ok := body["contents"].([]any); ok && len(acc.userParts) == 0 {
		scanMistralGeminiContents(contents, &acc)
	}

	if len(acc.sysParts) == 0 && len(acc.userParts) == 0 {
		return ""
	}

	// Preserve legacy [2]string representation for simple short conversations.
	if len(acc.sysParts) <= 1 && len(acc.userParts) <= 1 && !acc.anyMedia && acc.postAssistantUser == "" {
		var sys, user string
		if len(acc.sysParts) == 1 {
			sys = acc.sysParts[0]
		}
		if len(acc.userParts) == 1 {
			user = acc.userParts[0]
		}
		if len(sys) <= 4096 && len(user) <= 4096 {
			out, _ := json.Marshal([2]string{sys, user})
			return string(out)
		}
	}

	var hw mistralNormHashWriter
	hw.h = sha256.New()
	hw.writeRaw("sys")
	for _, p := range acc.sysParts {
		hw.writeSepPart()
		hw.writeNormalized(p)
	}
	hw.writeSepSection()
	hw.writeRaw("user")
	for _, p := range acc.userParts {
		hw.writeSepPart()
		hw.writeNormalized(p)
	}
	hw.writeSepSection()
	hw.writeRaw("follow")
	if acc.postAssistantUser != "" {
		hw.writeSepPart()
		hw.writeNormalized(acc.firstAssistant)
		hw.writeSepPart()
		hw.writeNormalized(acc.postAssistantUser)
	}
	hw.flush()
	var sum [sha256.Size]byte
	hw.h.Sum(sum[:0])
	return "v2:" + hex.EncodeToString(sum[:])
}

// mistralFastUnquote decodes a JSON string literal identically to json.Unmarshal
// while avoiding encoding/json reflection and scanner allocations when the
// string only uses common single-character escapes (\n, \r, \t, \", \\, \/, \b, \f).
// Any \uXXXX escape or control byte falls back to json.Unmarshal.
func mistralFastUnquote(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	firstSlash := bytes.IndexByte(inner, '\\')
	if firstSlash < 0 {
		for i := 0; i < len(inner); i++ {
			if inner[i] < 0x20 || inner[i] == '"' {
				var s string
				err := json.Unmarshal(raw, &s)
				return s, err == nil
			}
		}
		return string(inner), true
	}
	// Quick reject of \u escapes before allocating.
	if bytes.Contains(inner[firstSlash:], []byte(`\u`)) {
		var s string
		err := json.Unmarshal(raw, &s)
		return s, err == nil
	}
	buf := make([]byte, 0, len(inner))
	start := 0
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c < 0x20 || c == '"' {
			var s string
			err := json.Unmarshal(raw, &s)
			return s, err == nil
		}
		if c != '\\' {
			continue
		}
		if i > start {
			buf = append(buf, inner[start:i]...)
		}
		i++
		if i >= len(inner) {
			return "", false
		}
		switch inner[i] {
		case '"', '\\', '/':
			buf = append(buf, inner[i])
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		default:
			var s string
			err := json.Unmarshal(raw, &s)
			return s, err == nil
		}
		start = i + 1
	}
	if start < len(inner) {
		buf = append(buf, inner[start:]...)
	}
	return string(buf), true
}

func mistralFastString(raw []byte) string {
	s, ok := mistralFastUnquote(raw)
	if !ok {
		return ""
	}
	return s
}
func trimJSONSpace(b []byte) []byte {
	i := skipSpace(b, 0)
	j := len(b)
	for j > i && (b[j-1] == ' ' || b[j-1] == '\n' || b[j-1] == '\t' || b[j-1] == '\r') {
		j--
	}
	return b[i:j]
}

func (acc *mistralConvAcc) wantsFollowUp() bool {
	return len(acc.userParts) > 0 && !acc.lastUserHasMedia && mistralIsGenericShortStarter(acc.userParts[len(acc.userParts)-1])
}

func scanMistralRawItems(raw []byte, acc *mistralConvAcc) {
	v := trimJSONSpace(raw)
	if len(v) < 2 || v[0] != '[' {
		return
	}
	seenAssistant := false
	items := 0
	i := skipSpace(v, 1)
	for i < len(v) && v[i] != ']' && items < mistralMaxLeadingItems {
		e := skipValue(v, i)
		if e < 0 {
			break
		}
		items++
		obj := scanMistralObject(v[i:e])
		if obj != nil {
			role := mistralFastString(obj.get("role"))
			typ := mistralFastString(obj.get("type"))
			if !seenAssistant {
				switch role {
				case "system", "developer":
					if t := mistralRawContentText(obj.get("content")); t != "" {
						acc.sysParts = append(acc.sysParts, t)
					}
				case "user":
					if a, hasMedia := mistralRawContentAnchor(obj.get("content")); a != "" {
						acc.userParts = append(acc.userParts, a)
						acc.anyMedia = acc.anyMedia || hasMedia
						acc.lastUserHasMedia = hasMedia
					}
				case "assistant", "model":
					seenAssistant = true
					if !acc.wantsFollowUp() {
						return
					}
					acc.firstAssistant = mistralRawAssistantAnchor(obj)
				default:
					if typ == "function_call" || typ == "reasoning" {
						seenAssistant = true
						if !acc.wantsFollowUp() {
							return
						}
						acc.firstAssistant = mistralRawTypedAssistantAnchor(typ, obj)
					}
				}
			} else {
				if acc.firstAssistant == "" {
					if role == "assistant" || role == "model" {
						acc.firstAssistant = mistralRawAssistantAnchor(obj)
					} else if typ == "function_call" || typ == "reasoning" {
						acc.firstAssistant = mistralRawTypedAssistantAnchor(typ, obj)
					}
				}
				if role == "user" {
					if a, _ := mistralRawContentAnchor(obj.get("content")); a != "" {
						acc.postAssistantUser = a
						return
					}
				}
			}
		}
		i = skipSpace(v, e)
		if i < len(v) && v[i] == ',' {
			i = skipSpace(v, i+1)
		}
	}
}

func scanMistralDecodedItems(items []any, acc *mistralConvAcc) {
	seenAssistant := false
	limit := min(len(items), mistralMaxLeadingItems)
	for idx := 0; idx < limit; idx++ {
		m, ok := items[idx].(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		typ, _ := m["type"].(string)
		if !seenAssistant {
			switch role {
			case "system", "developer":
				if t := contentText(m["content"]); t != "" {
					acc.sysParts = append(acc.sysParts, t)
				}
			case "user":
				if a, hasMedia := mistralContentAnchor(m["content"]); a != "" {
					acc.userParts = append(acc.userParts, a)
					acc.anyMedia = acc.anyMedia || hasMedia
					acc.lastUserHasMedia = hasMedia
				}
			case "assistant", "model":
				seenAssistant = true
				if !acc.wantsFollowUp() {
					return
				}
				acc.firstAssistant = mistralDecodedAssistantAnchor(m)
			default:
				if typ == "function_call" || typ == "reasoning" {
					seenAssistant = true
					if !acc.wantsFollowUp() {
						return
					}
					acc.firstAssistant = mistralDecodedTypedAssistantAnchor(typ, m)
				}
			}
		} else {
			if acc.firstAssistant == "" {
				if role == "assistant" || role == "model" {
					acc.firstAssistant = mistralDecodedAssistantAnchor(m)
				} else if typ == "function_call" || typ == "reasoning" {
					acc.firstAssistant = mistralDecodedTypedAssistantAnchor(typ, m)
				}
			}
			if role == "user" {
				if a, _ := mistralContentAnchor(m["content"]); a != "" {
					acc.postAssistantUser = a
					return
				}
			}
		}
	}
}

func scanMistralGeminiContents(contents []any, acc *mistralConvAcc) {
	seenModel := false
	limit := min(len(contents), mistralMaxLeadingItems)
	for idx := 0; idx < limit; idx++ {
		m, ok := contents[idx].(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if !seenModel {
			if role == "user" {
				if t := geminiPartsText(m["parts"]); t != "" {
					acc.userParts = append(acc.userParts, t)
					acc.lastUserHasMedia = false
				}
			} else if role == "model" || role == "assistant" {
				seenModel = true
				if !acc.wantsFollowUp() {
					return
				}
				acc.firstAssistant = clip(geminiPartsText(m["parts"]), 4096)
			}
		} else if role == "user" {
			if t := geminiPartsText(m["parts"]); t != "" {
				acc.postAssistantUser = t
				return
			}
		}
	}
}

func mistralRawAssistantAnchor(obj *mistralWireObject) string {
	if a, _ := mistralRawContentAnchor(obj.get("content")); a != "" {
		return clip(a, 4096)
	}
	if tc := mistralRawToolCallsAnchor(obj.get("tool_calls")); tc != "" {
		return tc
	}
	if name := mistralFastString(obj.get("name")); name != "" {
		return "tool:" + name
	}
	return ""
}

func mistralRawTypedAssistantAnchor(typ string, obj *mistralWireObject) string {
	if name := mistralFastString(obj.get("name")); name != "" {
		args := mistralFastString(obj.get("arguments"))
		return typ + ":" + name + ":" + clip(args, 256)
	}
	return ""
}

func mistralDecodedAssistantAnchor(m map[string]any) string {
	if a, _ := mistralContentAnchor(m["content"]); a != "" {
		return clip(a, 4096)
	}
	if tc := mistralDecodedToolCallsAnchor(m["tool_calls"]); tc != "" {
		return tc
	}
	if name, _ := m["name"].(string); name != "" {
		return "tool:" + name
	}
	return ""
}

func mistralDecodedTypedAssistantAnchor(typ string, m map[string]any) string {
	if name, _ := m["name"].(string); name != "" {
		args, _ := m["arguments"].(string)
		return typ + ":" + name + ":" + clip(args, 256)
	}
	return ""
}

func mistralRawToolCallsAnchor(raw []byte) string {
	v := trimJSONSpace(raw)
	if len(v) < 2 || v[0] != '[' {
		return ""
	}
	var b strings.Builder
	count := 0
	i := skipSpace(v, 1)
	for i < len(v) && v[i] != ']' && count < 4 {
		e := skipValue(v, i)
		if e < 0 {
			break
		}
		count++
		if item := scanMistralObject(v[i:e]); item != nil {
			if fn := scanMistralObject(item.get("function")); fn != nil {
				if name := mistralFastString(fn.get("name")); name != "" {
					if b.Len() > 0 {
						b.WriteByte(';')
					}
					b.WriteString("tool:")
					b.WriteString(name)
					if args := mistralFastString(fn.get("arguments")); args != "" {
						b.WriteByte(':')
						b.WriteString(clip(args, 256))
					}
				}
			} else if name := mistralFastString(item.get("name")); name != "" {
				if b.Len() > 0 {
					b.WriteByte(';')
				}
				b.WriteString("tool:")
				b.WriteString(name)
			}
		}
		i = skipSpace(v, e)
		if i < len(v) && v[i] == ',' {
			i = skipSpace(v, i+1)
		}
	}
	return b.String()
}

func mistralDecodedToolCallsAnchor(raw any) string {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return ""
	}
	var b strings.Builder
	for i, it := range list {
		if i >= 4 {
			break
		}
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if fn, ok := m["function"].(map[string]any); ok {
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			if name != "" {
				if b.Len() > 0 {
					b.WriteByte(';')
				}
				b.WriteString("tool:")
				b.WriteString(name)
				if args != "" {
					b.WriteByte(':')
					b.WriteString(clip(args, 256))
				}
				continue
			}
		}
		if name, _ := m["name"].(string); name != "" {
			if b.Len() > 0 {
				b.WriteByte(';')
			}
			b.WriteString("tool:")
			b.WriteString(name)
		}
	}
	return b.String()
}

func mistralRawContentText(raw []byte) string {
	v := trimJSONSpace(raw)
	if len(v) == 0 {
		return ""
	}
	if v[0] == '"' {
		return mistralFastString(v)
	}
	if v[0] != '[' {
		return ""
	}
	var b strings.Builder
	i := skipSpace(v, 1)
	for i < len(v) && v[i] != ']' {
		e := skipValue(v, i)
		if e < 0 {
			break
		}
		if part := scanMistralObject(v[i:e]); part != nil {
			if t, ok := mistralFastUnquote(part.get("text")); ok {
				b.WriteString(t)
				b.WriteByte('\n')
			}
		}
		i = skipSpace(v, e)
		if i < len(v) && v[i] == ',' {
			i = skipSpace(v, i+1)
		}
	}
	return b.String()
}

func mistralRawContentAnchor(raw []byte) (string, bool) {
	v := trimJSONSpace(raw)
	if len(v) == 0 {
		return "", false
	}
	if v[0] == '"' {
		return mistralFastString(v), false
	}
	if v[0] != '[' {
		return "", false
	}
	var textBuf, mediaBuf strings.Builder
	i := skipSpace(v, 1)
	for i < len(v) && v[i] != ']' {
		e := skipValue(v, i)
		if e < 0 {
			break
		}
		if part := scanMistralObject(v[i:e]); part != nil {
			if t, ok := mistralFastUnquote(part.get("text")); ok {
				textBuf.WriteString(t)
				textBuf.WriteByte('\n')
			}
			switch typ := mistralFastString(part.get("type")); typ {
			case "image_url", "input_image":
				mediaBuf.WriteString(typ)
				mediaBuf.WriteByte(':')
				if iu := trimJSONSpace(part.get("image_url")); len(iu) > 0 && (iu[0] == '"' || iu[0] == '{') {
					if iu[0] == '"' {
						mediaBuf.WriteString(mistralRawMediaToken(iu))
					} else if iuo := scanMistralObject(iu); iuo != nil {
						if u := trimJSONSpace(iuo.get("url")); len(u) > 0 && u[0] == '"' {
							mediaBuf.WriteString(mistralRawMediaToken(u))
						}
					}
				} else if u := trimJSONSpace(part.get("url")); len(u) > 0 && u[0] == '"' {
					mediaBuf.WriteString(mistralRawMediaToken(u))
				} else if fid := mistralFastString(part.get("file_id")); fid != "" {
					mediaBuf.WriteString(fid)
				}
				mediaBuf.WriteByte('\n')
			case "image", "document":
				mediaBuf.WriteString(typ)
				mediaBuf.WriteByte(':')
				if src := scanMistralObject(part.get("source")); src != nil {
					if mt := mistralFastString(src.get("media_type")); mt != "" {
						mediaBuf.WriteString(mt)
						mediaBuf.WriteByte(':')
					}
					if data := trimJSONSpace(src.get("data")); len(data) > 0 && data[0] == '"' {
						mediaBuf.WriteString(mistralRawMediaToken(data))
					} else if u := trimJSONSpace(src.get("url")); len(u) > 0 && u[0] == '"' {
						mediaBuf.WriteString(mistralRawMediaToken(u))
					}
				}
				mediaBuf.WriteByte('\n')
			case "input_file", "file":
				mediaBuf.WriteString(typ)
				mediaBuf.WriteByte(':')
				if fid := mistralFastString(part.get("file_id")); fid != "" {
					mediaBuf.WriteString(fid)
				} else if fn := mistralFastString(part.get("filename")); fn != "" {
					mediaBuf.WriteString(fn)
				}
				mediaBuf.WriteByte('\n')
			}
		}
		i = skipSpace(v, e)
		if i < len(v) && v[i] == ',' {
			i = skipSpace(v, i+1)
		}
	}
	text, media := textBuf.String(), mediaBuf.String()
	switch {
	case text != "" && media != "":
		return text + "\n" + media, true
	case media != "":
		return media, true
	default:
		return text, false
	}
}

func mistralContentAnchor(content any) (string, bool) {
	text := contentText(content)
	parts, ok := content.([]any)
	if !ok {
		return text, false
	}
	var mediaBuf strings.Builder
	for _, raw := range parts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		switch typ {
		case "image_url", "input_image":
			mediaBuf.WriteString(typ)
			mediaBuf.WriteByte(':')
			if u, ok := m["image_url"].(string); ok {
				mediaBuf.WriteString(mistralMediaToken(u))
			} else if um, ok := m["image_url"].(map[string]any); ok {
				if u, ok := um["url"].(string); ok {
					mediaBuf.WriteString(mistralMediaToken(u))
				}
			} else if u, ok := m["url"].(string); ok {
				mediaBuf.WriteString(mistralMediaToken(u))
			} else if fid, ok := m["file_id"].(string); ok {
				mediaBuf.WriteString(fid)
			}
			mediaBuf.WriteByte('\n')
		case "image", "document":
			mediaBuf.WriteString(typ)
			mediaBuf.WriteByte(':')
			if src, ok := m["source"].(map[string]any); ok {
				if mt, ok := src["media_type"].(string); ok {
					mediaBuf.WriteString(mt)
					mediaBuf.WriteByte(':')
				}
				if data, ok := src["data"].(string); ok {
					mediaBuf.WriteString(mistralMediaToken(data))
				} else if u, ok := src["url"].(string); ok {
					mediaBuf.WriteString(mistralMediaToken(u))
				}
			}
			mediaBuf.WriteByte('\n')
		case "input_file", "file":
			mediaBuf.WriteString(typ)
			mediaBuf.WriteByte(':')
			if fid, ok := m["file_id"].(string); ok {
				mediaBuf.WriteString(fid)
			} else if fn, ok := m["filename"].(string); ok {
				mediaBuf.WriteString(fn)
			}
			mediaBuf.WriteByte('\n')
		}
	}
	media := mediaBuf.String()
	switch {
	case text != "" && media != "":
		return text + "\n" + media, true
	case media != "":
		return media, true
	default:
		return text, false
	}
}

// mistralRawMediaToken computes a bounded descriptor for a JSON string media
// payload (URL or base64 data URI) without allocating a copy when unescaped.
func mistralRawMediaToken(raw []byte) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			if len(inner) <= 256 {
				return string(inner)
			}
			return mistralHashMediaBytes(inner)
		}
	}
	return mistralMediaToken(mistralFastString(raw))
}

func mistralMediaToken(s string) string {
	if len(s) <= 256 {
		return s
	}
	const sampleCap = 65536
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
	h.Write(lenBuf[:])
	var chunk [4096]byte
	writeStr := func(sub string) {
		for len(sub) > 0 {
			n := copy(chunk[:], sub)
			h.Write(chunk[:n])
			sub = sub[n:]
		}
	}
	if len(s) <= sampleCap*2 {
		writeStr(s)
	} else {
		writeStr(s[:sampleCap])
		writeStr(s[len(s)-sampleCap:])
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return "sha256:" + hex.EncodeToString(sum[:16])
}

func mistralHashMediaBytes(b []byte) string {
	const sampleCap = 65536
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
	h.Write(lenBuf[:])
	if len(b) <= sampleCap*2 {
		h.Write(b)
	} else {
		h.Write(b[:sampleCap])
		h.Write(b[len(b)-sampleCap:])
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return "sha256:" + hex.EncodeToString(sum[:16])
}

// mistralNormHashWriter streams normalized strings into a hash.Hash using a
// stack buffer so long prompts incur zero heap copies and zero regex scans.
type mistralNormHashWriter struct {
	h   hash.Hash
	buf [1024]byte
	n   int
}

func (w *mistralNormHashWriter) flush() {
	if w.n > 0 {
		w.h.Write(w.buf[:w.n])
		w.n = 0
	}
}

func (w *mistralNormHashWriter) writeByte(b byte) {
	if w.n == len(w.buf) {
		w.flush()
	}
	w.buf[w.n] = b
	w.n++
}

func (w *mistralNormHashWriter) writeRaw(s string) {
	for len(s) > 0 {
		if w.n == len(w.buf) {
			w.flush()
		}
		k := copy(w.buf[w.n:], s)
		w.n += k
		s = s[k:]
	}
}

func (w *mistralNormHashWriter) writeEscapedRun(s string) {
	for len(s) > 0 {
		if z := strings.IndexByte(s, 0); z >= 0 {
			if z > 0 {
				w.writeRaw(s[:z])
			}
			w.writeByte(0)
			w.writeByte(0xff)
			s = s[z+1:]
		} else {
			w.writeRaw(s)
			return
		}
	}
}

func (w *mistralNormHashWriter) writeSepPart() {
	w.writeByte(0)
	w.writeByte(1)
}

func (w *mistralNormHashWriter) writeSepSection() {
	w.writeByte(0)
	w.writeByte(2)
}

// writeNormalized streams s into the hash while normalizing volatile ISO dates,
// Chinese dates, and HH:MM:SS clocks (matching normalizeVolatileTimestamps) in
// a single zero-allocation pass.
func (w *mistralNormHashWriter) writeNormalized(s string) {
	start := 0
	i := 0
	for i < len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			i++
			continue
		}
		if end, tok := matchVolatileTimestamp(s, i); end > i {
			if i > start {
				w.writeEscapedRun(s[start:i])
			}
			w.writeRaw(tok)
			i = end
			start = end
			continue
		}
		i++
	}
	if start < len(s) {
		w.writeEscapedRun(s[start:])
	}
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func isASCIIWord(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func matchVolatileTimestamp(s string, i int) (int, string) {
	leftWordBoundary := i == 0 || !isASCIIWord(s[i-1])

	// 1. ISO date/datetime or Chinese date/datetime starting with "20YY"
	if s[i] == '2' && i+4 <= len(s) && s[i+1] == '0' && isDigit(s[i+2]) && isDigit(s[i+3]) {
		// 1a. ISO: \b20\d{2}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:?\d{2})?)?\b
		if leftWordBoundary && i+10 <= len(s) &&
			s[i+4] == '-' && isDigit(s[i+5]) && isDigit(s[i+6]) &&
			s[i+7] == '-' && isDigit(s[i+8]) && isDigit(s[i+9]) {
			j := i + 10
			if j+6 <= len(s) && (s[j] == 'T' || s[j] == ' ') &&
				isDigit(s[j+1]) && isDigit(s[j+2]) && s[j+3] == ':' &&
				isDigit(s[j+4]) && isDigit(s[j+5]) {
				t := j + 6
				if t+3 <= len(s) && s[t] == ':' && isDigit(s[t+1]) && isDigit(s[t+2]) {
					t += 3
					if t+2 <= len(s) && s[t] == '.' && isDigit(s[t+1]) {
						t += 2
						for t < len(s) && isDigit(s[t]) {
							t++
						}
					}
				}
				if t < len(s) && s[t] == 'Z' {
					t++
				} else if t+5 <= len(s) && (s[t] == '+' || s[t] == '-') && isDigit(s[t+1]) && isDigit(s[t+2]) {
					if s[t+3] == ':' && t+6 <= len(s) && isDigit(s[t+4]) && isDigit(s[t+5]) {
						t += 6
					} else if isDigit(s[t+3]) && isDigit(s[t+4]) {
						t += 5
					}
				}
				if t == len(s) || !isASCIIWord(s[t]) {
					return t, "<DATE>"
				}
			}
			if j == len(s) || !isASCIIWord(s[j]) {
				return j, "<DATE>"
			}
		}

		// 1b. Chinese: 20\d{2}年\d{1,2}月\d{1,2}日(?:\s*\d{1,2}:\d{2}(?::\d{2})?)?
		if i+7 <= len(s) && s[i+4] == 0xe5 && s[i+5] == 0xb9 && s[i+6] == 0xb4 { // 年
			j := i + 7
			if j < len(s) && isDigit(s[j]) {
				j++
				if j < len(s) && isDigit(s[j]) {
					j++
				}
				if j+3 <= len(s) && s[j] == 0xe6 && s[j+1] == 0x9c && s[j+2] == 0x88 { // 月
					j += 3
					if j < len(s) && isDigit(s[j]) {
						j++
						if j < len(s) && isDigit(s[j]) {
							j++
						}
						if j+3 <= len(s) && s[j] == 0xe6 && s[j+1] == 0x97 && s[j+2] == 0xa5 { // 日
							j += 3
							t := j
							for t < len(s) && (s[t] == ' ' || s[t] == '\t' || s[t] == '\n' || s[t] == '\r') {
								t++
							}
							if t < len(s) && isDigit(s[t]) {
								h := t + 1
								if h < len(s) && isDigit(s[h]) {
									h++
								}
								if h+3 <= len(s) && s[h] == ':' && isDigit(s[h+1]) && isDigit(s[h+2]) {
									h += 3
									if h+3 <= len(s) && s[h] == ':' && isDigit(s[h+1]) && isDigit(s[h+2]) {
										h += 3
									}
									j = h
								}
							}
							return j, "<DATE>"
						}
					}
				}
			}
		}
	}

	// 2. Standalone clock: \b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b
	if leftWordBoundary && i+8 <= len(s) &&
		isDigit(s[i+1]) && s[i+2] == ':' &&
		isDigit(s[i+3]) && isDigit(s[i+4]) && s[i+5] == ':' &&
		isDigit(s[i+6]) && isDigit(s[i+7]) {
		j := i + 8
		if j+2 <= len(s) && s[j] == '.' && isDigit(s[j+1]) {
			j += 2
			for j < len(s) && isDigit(s[j]) {
				j++
			}
		}
		if j == len(s) || !isASCIIWord(s[j]) {
			return j, "<TIME>"
		}
	}

	return 0, ""
}
