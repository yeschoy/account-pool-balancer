package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/draw"
	"image/gif"
	"image/png"
	"strings"
)

// Mistral answers HTTP 400 "Image is an animated GIF" for any inline image with
// more than one frame, even when the data URL claims image/png, yet accepts a
// single-frame GIF or a PNG (measured 2026-12-03 on deepseek-v4-1-flash-1017).
// A GIF anywhere in the history therefore fails every later turn, so the first
// frame is sent instead. Static GIFs, remote URLs and anything that does not
// decode cleanly keep their original bytes for the upstream to judge.

// mistralGIFMaxPixels bounds the canvas decoded per image; larger GIFs are left
// unchanged rather than allocating hundreds of megabytes on the request path.
const mistralGIFMaxPixels = 4096 * 4096

// "GIF8" in base64: every GIF data URL payload starts with it, whatever MIME
// type the URL names, so a request without it skips all parsing.
var mistralGIFBase64Magic = []byte("R0lGOD")

// mistralStillImages rewrites animated inline GIFs in Chat messages or a
// Responses input array. It never changes message count, order or any other
// field, and reports whether anything changed.
func mistralStillImages(raw []byte) ([]byte, bool) {
	if !bytes.Contains(raw, mistralGIFBase64Magic) {
		return raw, false
	}
	return mistralSpliceArray(raw, func(item []byte) ([]byte, bool) {
		if !bytes.Contains(item, mistralGIFBase64Magic) {
			return nil, false
		}
		message := scanMistralObject(item)
		if message == nil || countMistralField(message, "content") != 1 {
			return nil, false
		}
		content, changed := mistralSpliceArray(message.get("content"), mistralStillImageChunk)
		if !changed {
			return nil, false
		}
		message.set("content", content)
		return message.render(), true
	})
}

// mistralStillImageChunk handles both the Chat image_url chunk (string or
// {"url":...}) and the Responses input_image item.
func mistralStillImageChunk(item []byte) ([]byte, bool) {
	if !bytes.Contains(item, mistralGIFBase64Magic) {
		return nil, false
	}
	chunk := scanMistralObject(item)
	if chunk == nil || countMistralField(chunk, "image_url") != 1 {
		return nil, false
	}
	if typ := mistralString(chunk.get("type")); typ != "image_url" && typ != "input_image" {
		return nil, false
	}
	value := chunk.get("image_url")
	switch {
	case len(value) > 0 && value[0] == '"':
		still, ok := mistralStillGIFValue(value)
		if !ok {
			return nil, false
		}
		chunk.set("image_url", still)
	case len(value) > 0 && value[0] == '{':
		image := scanMistralObject(value)
		if image == nil || countMistralField(image, "url") != 1 {
			return nil, false
		}
		still, ok := mistralStillGIFValue(image.get("url"))
		if !ok {
			return nil, false
		}
		image.set("url", still)
		chunk.set("image_url", image.render())
	default:
		return nil, false
	}
	return chunk.render(), true
}

// mistralStillGIFValue takes a raw JSON string and returns the raw JSON string
// of the replacement data URL.
func mistralStillGIFValue(raw []byte) ([]byte, bool) {
	if len(raw) == 0 || raw[0] != '"' || !bytes.Contains(raw, mistralGIFBase64Magic) {
		return nil, false
	}
	var url string
	if json.Unmarshal(raw, &url) != nil {
		return nil, false
	}
	still, ok := mistralStillGIFDataURL(url)
	if !ok {
		return nil, false
	}
	out, _ := json.Marshal(still)
	return out, true
}

func mistralStillGIFDataURL(url string) (string, bool) {
	if len(url) < 5 || !strings.EqualFold(url[:5], "data:") {
		return "", false
	}
	comma := strings.IndexByte(url, ',')
	if comma < 0 || !strings.HasSuffix(strings.ToLower(url[:comma]), ";base64") {
		return "", false
	}
	payload := url[comma+1:]
	if !strings.HasPrefix(payload, string(mistralGIFBase64Magic)) {
		return "", false
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(payload); err != nil {
			return "", false
		}
	}
	if mistralGIFFrames(data) < 2 {
		return "", false
	}
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > mistralGIFMaxPixels {
		return "", false
	}
	first, err := gif.Decode(bytes.NewReader(data)) // decodes only the first frame
	if err != nil {
		return "", false
	}
	var still image.Image = first
	if canvas := image.Rect(0, 0, cfg.Width, cfg.Height); first.Bounds() != canvas {
		// A first frame smaller than the logical screen sits on a transparent canvas.
		full := image.NewNRGBA(canvas)
		draw.Draw(full, first.Bounds(), first, first.Bounds().Min, draw.Src)
		still = full
	}
	var out bytes.Buffer
	if png.Encode(&out, still) != nil {
		return "", false
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(out.Bytes()), true
}

// mistralGIFFrames counts image descriptors by walking the GIF block structure
// without decoding pixels. It stops at the second frame; anything that is not
// a GIF reports 0.
func mistralGIFFrames(b []byte) int {
	if len(b) < 13 || (string(b[:6]) != "GIF87a" && string(b[:6]) != "GIF89a") {
		return 0
	}
	i := 13
	if b[10]&0x80 != 0 {
		i += 3 << (int(b[10]&7) + 1)
	}
	subBlocks := func() bool {
		for i < len(b) {
			n := int(b[i])
			i++
			if n == 0 {
				return true
			}
			i += n
		}
		return false
	}
	frames := 0
	for i < len(b) {
		switch b[i] {
		case 0x21: // extension: introducer, label, data sub-blocks
			i += 2
			if !subBlocks() {
				return frames
			}
		case 0x2C: // image descriptor, optional local color table, LZW data
			if i+10 > len(b) {
				return frames
			}
			flags := b[i+9]
			i += 10
			if flags&0x80 != 0 {
				i += 3 << (int(flags&7) + 1)
			}
			i++ // LZW minimum code size
			if frames++; frames > 1 {
				return frames
			}
			if !subBlocks() {
				return frames
			}
		default: // trailer or corrupt data
			return frames
		}
	}
	return frames
}

// mistralSpliceArray replaces the elements fn rewrites and copies the rest of
// the array byte for byte.
func mistralSpliceArray(raw []byte, fn func([]byte) ([]byte, bool)) ([]byte, bool) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return raw, false
	}
	var out bytes.Buffer
	last, changed := 0, false
	for i = skipSpace(raw, i+1); i < len(raw) && raw[i] != ']'; {
		end := skipValue(raw, i)
		if end < 0 {
			return raw, false
		}
		if value, ok := fn(raw[i:end]); ok {
			if !changed {
				out.Grow(len(raw))
			}
			out.Write(raw[last:i])
			out.Write(value)
			last, changed = end, true
		}
		i = skipSpace(raw, end)
		if i < len(raw) && raw[i] == ',' {
			i = skipSpace(raw, i+1)
		}
	}
	if !changed {
		return raw, false
	}
	out.Write(raw[last:])
	return out.Bytes(), true
}
