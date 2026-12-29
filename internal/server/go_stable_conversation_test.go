package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/opencode"
)

func longPrefixBody(t *testing.T, sysLen, userLen int, tail string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"model": "chat",
		"messages": []any{
			map[string]any{"role": "system", "content": strings.Repeat("s", sysLen)},
			map[string]any{"role": "user", "content": strings.Repeat("u", userLen) + tail},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The Go gateway parses with lazy history; decode through the same path.
	obj, err := parseRoutingBodyWithHistory(raw, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return routingHistory(obj)
}

func TestGoStableConversationLongPrefixCollision(t *testing.T) {
	s := &Server{secret: []byte("test-routing-secret")}
	cfg := config.Default() // FallbackHash defaults to true

	shortA := longPrefixBody(t, 10, 10, "alpha")
	shortB := longPrefixBody(t, 10, 10, "beta")
	if goStableConversation(shortA) != stableConversation(shortA) {
		t.Fatal("short conversations must keep the shared message_hmac representation")
	}
	if goStableConversation(shortA) == goStableConversation(shortB) {
		t.Fatal("distinct short conversations collided")
	}

	// Production failure mode: coding agents prepend the same multi-KB
	// environment block, so two brand-new conversations share the first
	// 4096 bytes of both the system and the user text.
	longA := longPrefixBody(t, 5000, 5000, "conversation-A-tail")
	longB := longPrefixBody(t, 5000, 5000, "conversation-B-tail")
	if stableConversation(longA) != stableConversation(longB) {
		t.Fatal("shared 4096-byte clip characterization changed; update the Go fallback instead")
	}
	if goStableConversation(longA) == goStableConversation(longB) {
		t.Fatal("distinct long conversations still collide on the Go message_hmac")
	}
	ida, _, _ := s.goIdentity(cfg, "go\x00client", nil, longA)
	idb, _, _ := s.goIdentity(cfg, "go\x00client", nil, longB)
	if ida.KeyType != "message_hmac" || ida.Confidence != "fallback" {
		t.Fatalf("fixture did not select the message_hmac fallback: %+v", ida)
	}
	if ida.Fingerprint == idb.Fingerprint {
		t.Fatal("long conversations share one Go session fingerprint")
	}

	// Exactly at the clip the representation stays legacy; one byte past it
	// the full-text digest separates the conversations.
	atClip := longPrefixBody(t, 100, 4096, "")
	pastClip := longPrefixBody(t, 100, 4096, "x")
	if goStableConversation(atClip) != stableConversation(atClip) {
		t.Fatal("text at the 4096-byte boundary must keep the legacy representation")
	}
	if goStableConversation(atClip) == goStableConversation(pastClip) {
		t.Fatal("clip-boundary conversations collided")
	}
}

func TestGoGatewayLongConversationsGetDistinctUpstreamSessions(t *testing.T) {
	e := newGoGatewayEnv(t)
	var mu sync.Mutex
	var sessions []string
	e.handler = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sessions = append(sessions, r.Header.Get("X-Opencode-Session"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, ocReply(opencode.Chat))
	}

	mkBody := func(tail string) string {
		raw, err := json.Marshal(map[string]any{
			"model": "chat",
			"messages": []any{
				map[string]any{"role": "system", "content": strings.Repeat("s", 5000)},
				map[string]any{"role": "user", "content": strings.Repeat("u", 5000) + tail},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	convA, convB := mkBody("conversation-A-tail"), mkBody("conversation-B-tail")
	for _, body := range []string{convA, convB, convA} {
		if st, b, _ := e.post(t, config.ProviderOpenCodeGo, "/v1/chat/completions", body, nil); st != 200 {
			t.Fatalf("%d %s", st, b)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sessions) != 3 {
		t.Fatalf("unexpected upstream call count: %d", len(sessions))
	}
	for i, s := range sessions {
		if !strings.HasPrefix(s, "apb-") {
			t.Fatalf("session %d not synthesized by the gateway: %q", i, s)
		}
	}
	if sessions[0] == sessions[1] {
		t.Fatal("distinct long conversations merged into one upstream x-opencode-session")
	}
	if sessions[0] != sessions[2] {
		t.Fatal("same conversation changed upstream session across turns")
	}
}
