package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"strconv"
)

// Incremental capture owns only digests, enums and lengths. Event text is read
// directly from the relay's current event and is never kept across events.
// SSE frames are transport fragments; adjacent continuation fragments form a
// logical block, not thousands of pretend native blocks for individual tokens.
type mistralLayoutBuilder struct {
	answer, thought hash.Hash
	blocks          []mistralLayoutBlock
	nodes           int
	total           int64
	native          bool
	blocked         bool
	committed       bool
}

type mistralLayoutCapture struct {
	store   *mistralLayouts
	scope   string
	log     *mistralLayoutLog
	choices [4]*mistralLayoutBuilder
}

func (s *mistralLayouts) capture(scope string, log *mistralLayoutLog) *mistralLayoutCapture {
	if s == nil || scope == "" {
		return nil
	}
	return &mistralLayoutCapture{store: s, scope: scope, log: log}
}

func (c *mistralLayoutCapture) observe(body []byte, stream bool) {
	if c == nil {
		return
	}
	trimmed := bytes.TrimSpace(body)
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		for _, b := range c.choices {
			if b != nil {
				c.commit(b)
			}
		}
		return
	}
	root := scanMistralObject(trimmed)
	if root == nil {
		return
	}
	choicesRaw := root.get("choices")
	if len(choicesRaw) == 0 || choicesRaw[0] != '[' {
		return
	}
	field := "message"
	if stream {
		field = "delta"
	}
	for i := skipSpace(choicesRaw, 1); i < len(choicesRaw) && choicesRaw[i] != ']'; {
		end := skipValue(choicesRaw, i)
		if end < 0 {
			return
		}
		choice := scanMistralObject(choicesRaw[i:end])
		if choice != nil {
			idx := 0
			if rawIdx := bytes.TrimSpace(choice.get("index")); len(rawIdx) > 0 {
				v, err := strconv.Atoi(string(rawIdx))
				if err != nil {
					idx = -1
				} else {
					idx = v
				}
			}
			if idx >= 0 && idx < len(c.choices) {
				b := c.choices[idx]
				if b == nil {
					b = &mistralLayoutBuilder{answer: c.store.getHMAC(), thought: c.store.getHMAC()}
					c.choices[idx] = b
				}
				if m := scanMistralObject(choice.get(field)); m != nil {
					// This is exactly the existing adapter's prefix for a mixed native
					// array plus an existing legacy reasoning_content value.
					if text := mistralString(m.get("reasoning_content")); text != "" {
						b.addOne(mistralLayoutBlock{Kind: "thinking", Parts: []int{len(text)}}, text, stream)
					}
					content := bytes.TrimSpace(m.get("content"))
					if len(content) > 0 && content[0] == '[' {
						b.native = true
						ci := 0
						for j := skipSpace(content, 1); j < len(content) && content[j] != ']'; ci++ {
							cend := skipValue(content, j)
							if cend < 0 {
								b.blocked = true
								break
							}
							chunk := scanMistralObject(content[j:cend])
							if chunk == nil {
								b.blocked = true
							} else {
								switch mistralString(chunk.get("type")) {
								case "text":
									text, err := mistralTextChunkView(chunk)
									if err != nil {
										b.blocked = true
									}
									b.addOne(mistralLayoutBlock{Kind: "text", Bytes: len(text)}, text, stream && ci == 0)
								case "thinking":
									parts, err := mistralThinkingPartsView(chunk)
									block := mistralLayoutBlock{Kind: "thinking", Closed: mistralLayoutEnum(chunk.get("closed"), "false", "true", "null"), Signature: mistralLayoutEnum(chunk.get("signature"), "null", `""`)}
									if err != nil || block.Closed < 0 || block.Signature < 0 {
										b.blocked = true
									}
									if len(parts) > 0 {
										block.Parts = make([]int, len(parts))
										for pi, text := range parts {
											block.Parts[pi] = len(text)
										}
									}
									b.add(block, parts, stream && ci == 0)
								default:
									b.blocked = true // response adapter owns actual error/forwarding
								}
							}
							j = skipSpace(content, cend)
							if j < len(content) && content[j] == ',' {
								j = skipSpace(content, j+1)
							}
						}
					} else if len(content) > 0 && content[0] == '"' {
						if text := mistralString(content); text != "" {
							b.addOne(mistralLayoutBlock{Kind: "text", Bytes: len(text)}, text, stream)
						}
					}
				}
				// Commit before a client can read a finish/DONE and send its next
				// request. No full-stream buffering or delayed first-event flush.
				if !stream || mistralString(choice.get("finish_reason")) != "" {
					c.commit(b)
				}
			}
		}
		i = skipSpace(choicesRaw, end)
		if i < len(choicesRaw) && choicesRaw[i] == ',' {
			i = skipSpace(choicesRaw, i+1)
		}
	}
}

func mistralLayoutEnum(raw []byte, values ...string) int {
	if len(raw) == 0 {
		return 0
	}
	trimmed := bytes.TrimSpace(raw)
	for i, value := range values {
		if len(trimmed) == len(value) && string(trimmed) == value {
			return i + 1
		}
	}
	return -1
}

func (b *mistralLayoutBuilder) addOne(block mistralLayoutBlock, text string, continuation bool) {
	if b.committed {
		return
	}
	if block.Kind == "text" {
		_, _ = io.WriteString(b.answer, text)
	} else {
		_, _ = io.WriteString(b.thought, text)
	}
	b.total += int64(len(text))
	b.appendBlock(block, continuation)
}

func (b *mistralLayoutBuilder) add(block mistralLayoutBlock, texts []string, continuation bool) {
	if b.committed {
		return
	}
	for _, text := range texts {
		if block.Kind == "text" {
			_, _ = io.WriteString(b.answer, text)
		} else {
			_, _ = io.WriteString(b.thought, text)
		}
		b.total += int64(len(text))
	}
	b.appendBlock(block, continuation)
}

func (b *mistralLayoutBuilder) appendBlock(block mistralLayoutBlock, continuation bool) {
	if b.total > 512<<20 {
		b.blocked = true
	}
	if b.blocked {
		b.blocks = nil
		return
	}
	if continuation && len(b.blocks) > 0 {
		last := &b.blocks[len(b.blocks)-1]
		if last.Kind == block.Kind {
			if block.Kind == "text" {
				last.Bytes += block.Bytes
			} else {
				for i, n := range block.Parts {
					if i == 0 && len(last.Parts) > 0 {
						last.Parts[len(last.Parts)-1] += n
					} else {
						last.Parts = append(last.Parts, n)
						b.nodes++
					}
				}
				if block.Closed != 0 {
					last.Closed = block.Closed
				}
				if block.Signature != 0 {
					last.Signature = block.Signature
				}
			}
			if b.nodes > mistralLayoutParts {
				b.blocked, b.blocks = true, nil
			}
			return
		}
	}
	b.blocks = append(b.blocks, block)
	b.nodes += 1 + len(block.Parts)
	if b.nodes > mistralLayoutParts {
		b.blocked, b.blocks = true, nil
	}
}

func (c *mistralLayoutCapture) commit(b *mistralLayoutBuilder) {
	if b.committed {
		return
	}
	b.committed = true
	var sumA, sumR [sha256.Size]byte
	b.answer.Sum(sumA[:0])
	b.thought.Sum(sumR[:0])
	c.store.putHMAC(b.answer)
	c.store.putHMAC(b.thought)
	b.answer, b.thought = nil, nil
	var hexA, hexR [sha256.Size * 2]byte
	hex.Encode(hexA[:], sumA[:])
	hex.Encode(hexR[:], sumR[:])
	key := c.store.tag("reply", c.scope, string(hexA[:]), string(hexR[:]))
	r := mistralLayoutRecord{Key: key, Blocks: b.blocks}
	switch {
	case b.blocked:
		r.State, r.Blocks = "unavailable", nil
		c.log.CaptureUnavailable++
	case !b.native:
		// Scalar-only upstream did not provide an original layout. Record
		// unknown so it cannot be mistaken for a different native response.
		r.State, r.Blocks = "unknown", nil
	default:
		c.log.Captured++
	}
	c.store.put(r)
}
