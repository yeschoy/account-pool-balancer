package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/quota"
)

func seedGoGemini(t *testing.T, e *ocEnv, compat bool) {
	t.Helper()
	_, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.OpenCode.Compatibility = compat
		c.OpenCode.GoProtocolBases = map[string]string{"generate": e.up.URL + "/inference/go/google/v1beta"}
		c.OpenCode.GoProtocols = map[string]string{"gemini-4-argon": string(opencode.Gemini)}
		r := c.Routing
		r.FallbackHash = false
		c.OpenCode.GoRouting = &r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := e.s.cfg.Get().Account("go1")
	if err := e.s.quota.RefreshNow(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	snap := e.s.quota.Get("go1")
	snap.Catalog["gemini-4-argon"] = true
	snap.OpenCode.Models["gemini-4-argon"] = opencode.Model{Protocol: opencode.Gemini}
	e.s.quota.Load(map[string]*quota.Snapshot{"go1": snap})
}

func TestOpenCodeGoGeminiNativeAndListModels(t *testing.T) {
	e := newOCEnv(t, false)
	seedGoGemini(t, e, false)

	// GET /v1beta/models lists only synced Gemini models for this Go group.
	req := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	req.Header.Set("X-Goog-Api-Key", "downstream-"+config.ProviderOpenCodeGo)
	rec := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/v1beta/models status %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Models) != 1 || list.Models[0].Name != "models/gemini-4-argon" {
		t.Fatalf("unexpected /v1beta/models: %+v", list.Models)
	}

	// Native non-streaming Gemini generateContent without any client session header.
	var gotPath, gotQuery, gotAuth, gotGoogKey, gotSession string
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		gotAuth, gotGoogKey = r.Header.Get("Authorization"), r.Header.Get("X-Goog-Api-Key")
		gotSession = r.Header.Get("X-Opencode-Session")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2}}`)
	}
	body := `{"contents":[{"role":"user","parts":[{"text":"ping"}]}],"generationConfig":{"maxOutputTokens":8}}`
	postReq := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-4-argon:generateContent", strings.NewReader(body))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("X-Goog-Api-Key", "downstream-"+config.ProviderOpenCodeGo)
	postRec := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(postRec, postReq)
	if postRec.Code != 200 {
		t.Fatalf("native Gemini status %d: %s", postRec.Code, postRec.Body.String())
	}
	if gotPath != "/inference/go/google/v1beta/models/gemini-4-argon:generateContent" || gotQuery != "" {
		t.Fatalf("wrong upstream URL: %s?%s", gotPath, gotQuery)
	}
	if gotAuth != "" || gotGoogKey != "opaque-go-secret-key" {
		t.Fatalf("wrong Gemini auth headers: auth=%q goog=%q", gotAuth, gotGoogKey)
	}
	if !strings.HasPrefix(gotSession, "apb-") {
		t.Fatalf("expected guaranteed x-opencode-session, got %q", gotSession)
	}

	// Native streaming Gemini streamGenerateContent?alt=sse.
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":4,\"candidatesTokenCount\":1}}\n\n")
	}
	streamReq := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-4-argon:streamGenerateContent?alt=sse", strings.NewReader(body))
	streamReq.Header.Set("Content-Type", "application/json")
	streamReq.Header.Set("X-Goog-Api-Key", "downstream-"+config.ProviderOpenCodeGo)
	streamRec := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(streamRec, streamReq)
	if streamRec.Code != 200 || !strings.Contains(streamRec.Body.String(), `"text":"ok"`) {
		t.Fatalf("native Gemini stream failed: %d %s", streamRec.Code, streamRec.Body.String())
	}
	if gotPath != "/inference/go/google/v1beta/models/gemini-4-argon:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Fatalf("wrong Gemini stream target: %s?%s", gotPath, gotQuery)
	}
}

func TestOpenCodeGoChatToGeminiCompatibilityAndGuaranteedSession(t *testing.T) {
	e := newOCEnv(t, false)
	seedGoGemini(t, e, true)

	// 1. Non-streaming Chat -> Gemini strips top-level "model" and converts reply without panic.
	var upBody []byte
	var upPath, upQuery, upSession string
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		upPath, upQuery = r.URL.Path, r.URL.RawQuery
		upSession = r.Header.Get("X-Opencode-Session")
		upBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello from gemini"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3}}`)
	}
	chatBody := `{"model":"gemini-4-argon","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`
	st, out, hdr := e.post(t, config.ProviderOpenCodeGo, "/v1/chat/completions", chatBody, nil)
	if st != 200 || hdr.Get("X-Compatibility-Mode") != "buffered" || !strings.Contains(string(out), "hello from gemini") {
		t.Fatalf("chat->gemini non-stream failed: %d %s", st, string(out))
	}
	if upPath != "/inference/go/google/v1beta/models/gemini-4-argon:generateContent" || upQuery != "" {
		t.Fatalf("wrong chat->gemini upstream URL: %s?%s", upPath, upQuery)
	}
	if !strings.HasPrefix(upSession, "apb-") {
		t.Fatalf("missing guaranteed x-opencode-session: %q", upSession)
	}
	var sent map[string]any
	if err := json.Unmarshal(upBody, &sent); err != nil {
		t.Fatal(err)
	}
	if _, hasModel := sent["model"]; hasModel {
		t.Fatalf("google REST body must not include top-level model: %s", string(upBody))
	}

	// 2. Streaming Chat -> Gemini sets alt=sse and streams OpenAI SSE frames.
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		upPath, upQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"streamed\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":2}}\n\n")
	}
	streamChat := `{"model":"gemini-4-argon","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":16}`
	st, out, hdr = e.post(t, config.ProviderOpenCodeGo, "/v1/chat/completions", streamChat, nil)
	if st != 200 || !strings.Contains(hdr.Get("Content-Type"), "text/event-stream") || !strings.Contains(string(out), "streamed") {
		t.Fatalf("chat->gemini stream failed: %d %s", st, string(out))
	}
	if upPath != "/inference/go/google/v1beta/models/gemini-4-argon:streamGenerateContent" || upQuery != "alt=sse" {
		t.Fatalf("wrong chat->gemini stream URL: %s?%s", upPath, upQuery)
	}

	// 3. Account connectivity inference test sends x-opencode-session for Go (both Chat and Gemini).
	var testSession, testGoogKey, testPath string
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		testPath = r.URL.Path
		testSession = r.Header.Get("X-Opencode-Session")
		testGoogKey = r.Header.Get("X-Goog-Api-Key")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"pong"}]},"finishReason":"STOP"}]}`)
	}
	cfg := e.s.cfg.Get()
	a, _ := cfg.Account("go1")
	res := e.s.testOpenCode(context.Background(), cfg, a, true, "gemini-4-argon")
	inf, _ := res["inference"].(map[string]any)
	if ok, _ := inf["ok"].(bool); !ok {
		t.Fatalf("testOpenCode Gemini failed: %+v", res)
	}
	if testPath != "/inference/go/google/v1beta/models/gemini-4-argon:generateContent" || testGoogKey != "opaque-go-secret-key" || !strings.HasPrefix(testSession, "apb-test-") {
		t.Fatalf("testOpenCode Gemini headers/path wrong: path=%q goog=%q session=%q", testPath, testGoogKey, testSession)
	}
}
