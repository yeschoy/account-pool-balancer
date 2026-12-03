package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"image/png"
	"strings"
	"testing"
)

var (
	gifRed  = color.RGBA{255, 0, 0, 255}
	gifBlue = color.RGBA{0, 0, 255, 255}
)

func gifFrame(r image.Rectangle, c color.Color) *image.Paletted {
	p := image.NewPaletted(r, palette.Plan9)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			p.Set(x, y, c)
		}
	}
	return p
}

func gifBytes(t *testing.T, g *gif.GIF) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, g); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func gifDataURL(mime string, b []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

func animatedGIF(t *testing.T) []byte {
	r := image.Rect(0, 0, 8, 6)
	return gifBytes(t, &gif.GIF{Image: []*image.Paletted{gifFrame(r, gifRed), gifFrame(r, gifBlue)}, Delay: []int{10, 10}})
}

// decodePNGURL returns the PNG a data URL carries, failing on anything else.
func decodePNGURL(t *testing.T, url string) image.Image {
	t.Helper()
	payload, ok := strings.CutPrefix(url, "data:image/png;base64,")
	if !ok {
		t.Fatalf("not a PNG data URL: %.40s", url)
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func sameColor(a, b color.Color) bool {
	r1, g1, b1, a1 := a.RGBA()
	r2, g2, b2, a2 := b.RGBA()
	return r1 == r2 && g1 == g2 && b1 == b2 && a1 == a2
}

func TestMistralAnimatedGIFSentAsFirstFrame(t *testing.T) {
	anim := animatedGIF(t)
	still := gifBytes(t, &gif.GIF{Image: []*image.Paletted{gifFrame(image.Rect(0, 0, 4, 4), gifRed)}, Delay: []int{0}})
	animURL, stillURL := gifDataURL("image/gif", anim), gifDataURL("image/gif", still)
	mislabeled := gifDataURL("image/png", anim)
	pngURL := "data:image/png;base64,iVBORw0KGgo="
	for _, model := range []string{"deepseek-v4-1-flash-1017", "mistral-small-latest"} {
		t.Run(model, func(t *testing.T) {
			e := newMistralEnv(t)
			messages := `[` +
				`{"role":"user","content":[{"type":"text","text":"history"},{"type":"image_url","image_url":"` + animURL + `"}]},` +
				`{"role":"assistant","content":"seen"},` +
				`{"role":"user","content":[{"type":"text","text":"keep ` + animURL + ` as text"},{"type":"image_url","image_url":{"url":"` + mislabeled + `","detail":"high"}},{"type":"image_url","image_url":"` + stillURL + `"},{"type":"image_url","image_url":"` + pngURL + `"},{"type":"image_url","image_url":"https://example.invalid/remote.gif"}]}` +
				`]`
			body := `{"model":"` + model + `","messages":` + messages + `,"n":9007199254740993,"prompt_cache_key":"keep"}`
			st, reply := e.post(t, "/v1/chat/completions", body, nil)
			if st != 200 || e.count() != 1 {
				t.Fatalf("request not forwarded once: %d %s", st, reply)
			}
			sent := e.call(0).body
			if strings.Contains(sent, `"image_url":"`+animURL) || strings.Contains(sent, mislabeled) {
				t.Fatal("animated GIF reached the upstream")
			}
			if !strings.Contains(sent, `"n":9007199254740993`) || !strings.Contains(sent, `"prompt_cache_key":"keep"`) {
				t.Fatal("unrelated fields changed")
			}
			var wire struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal([]byte(sent), &wire); err != nil || len(wire.Messages) != 3 {
				t.Fatalf("message history changed shape: %v", err)
			}
			var first, last []struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				ImageURL json.RawMessage `json:"image_url"`
			}
			_ = json.Unmarshal(wire.Messages[0].Content, &first)
			_ = json.Unmarshal(wire.Messages[2].Content, &last)
			if len(first) != 2 || len(last) != 5 || first[0].Text != "history" || last[0].Text != "keep "+animURL+" as text" {
				t.Fatal("chunks or text content changed")
			}
			var historyURL string
			_ = json.Unmarshal(first[1].ImageURL, &historyURL)
			img := decodePNGURL(t, historyURL)
			if img.Bounds() != image.Rect(0, 0, 8, 6) || !sameColor(img.At(3, 3), gifRed) {
				t.Fatal("history GIF is not its first frame")
			}
			var withDetail struct{ URL, Detail string }
			if json.Unmarshal(last[1].ImageURL, &withDetail) != nil || withDetail.Detail != "high" || !sameColor(decodePNGURL(t, withDetail.URL).At(0, 0), gifRed) {
				t.Fatal("mislabeled animated GIF not converted or detail lost")
			}
			for i, want := range []string{stillURL, pngURL, "https://example.invalid/remote.gif"} {
				if string(last[i+2].ImageURL) != `"`+want+`"` {
					t.Fatalf("image %d that upstream accepts was rewritten", i+2)
				}
			}
		})
	}
}

func TestMistralResponsesAnimatedGIFInput(t *testing.T) {
	animURL := gifDataURL("image/gif", animatedGIF(t))
	body := []byte(`{"model":"mistral-small-latest","input":[{"role":"user","content":[{"type":"input_text","text":"what"},{"type":"input_image","image_url":"` + animURL + `"}]}]}`)
	out, _, err := prepareMistralRequest(body, "/v1/responses", "")
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Input []struct {
			Content []map[string]string `json:"content"`
		} `json:"input"`
	}
	if json.Unmarshal(out, &parsed) != nil || len(parsed.Input) != 1 || len(parsed.Input[0].Content) != 2 || parsed.Input[0].Content[0]["text"] != "what" {
		t.Fatalf("responses input changed shape: %s", out)
	}
	if !sameColor(decodePNGURL(t, parsed.Input[0].Content[1]["image_url"]).At(1, 1), gifRed) {
		t.Fatal("responses input_image GIF not converted")
	}
	// String input and FIM never carry images: bytes pass through untouched.
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"m","input":"` + animURL + `"}`},
		{"/v1/fim/completions", `{"model":"m","prompt":"x","messages":[{"role":"user","content":[{"type":"image_url","image_url":"` + animURL + `"}]}]}`},
	} {
		if out, _, err := prepareMistralRequest([]byte(tc.body), tc.path, ""); err != nil || string(out) != tc.body {
			t.Fatalf("%s rewritten outside image chunks", tc.path)
		}
	}
}

func TestMistralGIFFirstFrameOnLogicalCanvas(t *testing.T) {
	canvas := image.Rect(0, 0, 10, 10)
	g := &gif.GIF{
		Image:  []*image.Paletted{gifFrame(image.Rect(2, 3, 6, 7), gifRed), gifFrame(canvas, gifBlue)},
		Delay:  []int{5, 5},
		Config: image.Config{Width: 10, Height: 10, ColorModel: color.Palette(palette.Plan9)},
	}
	url, ok := mistralStillGIFDataURL(gifDataURL("image/gif", gifBytes(t, g)))
	if !ok {
		t.Fatal("offset first frame not converted")
	}
	img := decodePNGURL(t, url)
	if img.Bounds() != canvas || !sameColor(img.At(3, 4), gifRed) {
		t.Fatal("first frame not placed on the logical screen")
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
		t.Fatal("area outside the first frame is not transparent")
	}
}

func TestMistralGIFLeftForUpstreamWhenUnsafe(t *testing.T) {
	anim := animatedGIF(t)
	huge := append([]byte(nil), anim...)
	huge[6], huge[7], huge[8], huge[9] = 0x88, 0x13, 0x88, 0x13 // 5000x5000 logical screen
	for name, url := range map[string]string{
		"truncated":       gifDataURL("image/gif", anim[:len(anim)/2]),
		"corrupt base64":  "data:image/gif;base64,R0lGOD!!!!",
		"not base64":      "data:image/gif,R0lGODlh",
		"oversize canvas": gifDataURL("image/gif", huge),
		"remote":          "https://example.invalid/R0lGODlh.gif",
	} {
		if out, ok := mistralStillGIFDataURL(url); ok {
			t.Fatalf("%s: converted to %.40s", name, out)
		}
	}
	if n := mistralGIFFrames(anim); n != 2 {
		t.Fatalf("frames = %d", n)
	}
	if n := mistralGIFFrames(gifBytes(t, &gif.GIF{Image: []*image.Paletted{gifFrame(image.Rect(0, 0, 2, 2), gifRed)}, Delay: []int{0}})); n != 1 {
		t.Fatalf("static frames = %d", n)
	}
}

func BenchmarkMistralStillImagesNoGIF(b *testing.B) {
	raw := []byte(`[` + strings.Repeat(`{"role":"user","content":[{"type":"text","text":"`+strings.Repeat("x", 4000)+`"},{"type":"image_url","image_url":"data:image/png;base64,iVBORw0KGgo="}]},`, 500) + `{"role":"user","content":"end"}]`)
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		if _, changed := mistralStillImages(raw); changed {
			b.Fatal("changed")
		}
	}
}

func BenchmarkMistralStillGIFDataURL(b *testing.B) {
	r := image.Rect(0, 0, 800, 600)
	g := &gif.GIF{}
	for i := 0; i < 30; i++ {
		g.Image, g.Delay = append(g.Image, gifFrame(r, color.RGBA{uint8(i * 8), 0, 255, 255})), append(g.Delay, 5)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		b.Fatal(err)
	}
	url := gifDataURL("image/gif", buf.Bytes())
	b.SetBytes(int64(len(url)))
	for b.Loop() {
		if _, ok := mistralStillGIFDataURL(url); !ok {
			b.Fatal("not converted")
		}
	}
}
