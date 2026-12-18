package server

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Mistral's Chat schema types `system` content and the text parts of `user`
// content as plain strings, so an OpenAI history that sends text chunks there
// is rejected. Measured 2026-12-01 on deepseek-v4-1-flash-1017 through the
// OVH pool: 604 upstream 422 at
// `body.messages[0].system.content` / `string_type` alongside
// `content[1].text` and `content[2].text` / `extra_forbidden` — the upstream
// refuses that array twice over (wrong JSON type AND text chunks it never
// accepts there) — 326 at `body.messages[1].user.content` / `string_type`,
// and 96 more on a user turn whose only non-text part is an image. The
// failures are request-shape errors: the retry rule stops without switching
// accounts, so no key, budget or selection change can fix them.
//
// Only `system[/developer]` content is reshaped, and only for exact DeepSeek
// Chat. That array is refused for two independent reasons — the position is
// typed `string` AND the chunk objects themselves are `extra_forbidden` — so no
// chunk form can survive there and joining the text is the only representation
// left. Any other part (an image, an unknown type) leaves the message
// byte-identical and lets the upstream name the offending field.
//
// `user` content keeps its chunk array. Measured 2026-12-01, the 326
// `messages[1].user.content / string_type` rejections were the tail of the same
// class, but the array is also the only place an image can live, and the
// existing adapters already own the parts of it this pool must change (the image
// object, the cache hints, the assistant thought). Flattening it here would
// rewrite histories this contract deliberately leaves native, for a shape not
// yet isolated on a user turn that the image boundary cannot already fix.
//
// The text is concatenated, never trimmed, reordered or dropped, and no other
// role or field is touched. A duplicate `content`, a `text` that is not a
// string, or an empty array is refused or left alone rather than guessed at.
func mistralDeepSeekContentShape(message *mistralWireObject, role string) error {
	// The caller passes the role as sent upstream: a `developer` instruction
	// has already been renamed to `system`, so it is flattened the same way.
	if role == "system" {
		return mistralFlattenSystemContent(message)
	}
	return nil
}

func mistralFlattenSystemContent(message *mistralWireObject) error {
	// A second content key is ambiguous, and the last-wins reader would let a
	// later string silently win over the chunk array this adapter is about to
	// rewrite. Refuse it explicitly instead of choosing one for the caller.
	if n := countMistralField(message, "content"); n > 1 {
		return errors.New("Mistral message duplicate content is ambiguous; provide it once")
	} else if n == 0 {
		return nil
	}
	content := message.get("content")
	if len(content) == 0 || content[0] != '[' {
		return nil // a string or null is already the shape the upstream wants
	}
	var text bytes.Buffer
	for i, count := skipSpace(content, 1), 0; i < len(content) && content[i] != ']'; count++ {
		if count >= 100000 {
			return nil // malformed or absurd array: let the upstream validate it
		}
		end := skipValue(content, i)
		if end < 0 {
			return nil
		}
		chunk := scanMistralObject(content[i:end])
		if chunk == nil || mistralString(chunk.get("type")) != "text" {
			// An image (or any other part) cannot be flattened. Keep the whole
			// message byte-identical: a user turn still legitimately keeps its
			// chunk array, and a system turn is the upstream's to reject.
			return nil
		}
		raw := chunk.get("text")
		var value string
		if raw != nil && json.Unmarshal(raw, &value) != nil {
			return errors.New("Mistral message text chunk text must be a string")
		}
		text.WriteString(value)
		i = skipSpace(content, end)
		if i >= len(content) {
			return nil
		}
		if content[i] == ',' {
			i = skipSpace(content, i+1)
		} else if content[i] != ']' {
			return nil
		}
	}
	if text.Len() == 0 {
		// An empty system array carries no instruction and no shape the
		// upstream accepts; leave it for the upstream rather than inventing
		// an empty instruction the caller never wrote.
		return nil
	}
	flattened, err := json.Marshal(text.String())
	if err != nil {
		return err
	}
	message.set("content", flattened)
	return nil
}
