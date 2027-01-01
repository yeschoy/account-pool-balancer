package server

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"account-pool-balancer/internal/config"
)

func mistralLongPrefixBody(t *testing.T, sys, user any, extra ...map[string]any) []byte {
	t.Helper()
	msgs := []any{
		map[string]any{"role": "system", "content": sys},
		map[string]any{"role": "user", "content": user},
	}
	for _, m := range extra {
		msgs = append(msgs, m)
	}
	raw, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4-1-flash-1017",
		"messages": msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestMistralStableConversationLongPrefixCollision(t *testing.T) {
	s := &Server{secret: bytes.Repeat([]byte{7}, 32)}
	cfg := config.Default() // FallbackHash defaults to true

	parse := func(raw []byte) map[string]any {
		t.Helper()
		obj, err := parseRoutingBodyWithHistory(raw, true, false)
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}

	shortA := parse(mistralLongPrefixBody(t, strings.Repeat("s", 10), strings.Repeat("u", 10)+"alpha"))
	shortB := parse(mistralLongPrefixBody(t, strings.Repeat("s", 10), strings.Repeat("u", 10)+"beta"))
	if stableConversationFull(routingHistory(shortA)) != stableConversation(routingHistory(shortA)) {
		t.Fatal("short conversations must keep the legacy message_hmac representation")
	}
	if s.mistralIdentity(cfg, "mistral\x00client", nil, shortA).Fingerprint == s.mistralIdentity(cfg, "mistral\x00client", nil, shortB).Fingerprint {
		t.Fatal("distinct short conversations collided")
	}

	// Production failure mode: coding agents share a multi-KB system prompt
	// and prepend an identical multi-KB environment block to the first user
	// message, so distinct conversations share the first 4096 bytes of both.
	sharedSys := strings.Repeat("s", 6000)
	sharedUser := strings.Repeat("u", 6000)
	longUserA := parse(mistralLongPrefixBody(t, sharedSys, sharedUser+"conversation-A-tail"))
	longUserB := parse(mistralLongPrefixBody(t, sharedSys, sharedUser+"conversation-B-tail"))
	if stableConversation(routingHistory(longUserA)) != stableConversation(routingHistory(longUserB)) {
		t.Fatal("shared 4096-byte clip characterization changed")
	}
	ida := s.mistralIdentity(cfg, "mistral\x00client", nil, longUserA)
	idb := s.mistralIdentity(cfg, "mistral\x00client", nil, longUserB)
	if ida.KeyType != "message_hmac" || ida.Confidence != "fallback" {
		t.Fatalf("fixture did not select message_hmac fallback: %+v", ida)
	}
	if ida.Fingerprint == idb.Fingerprint {
		t.Fatal("distinct long-user conversations collided on Mistral message_hmac")
	}

	// Multi-block array content where block 0 is a huge shared prompt and
	// block 1 carries the unique task must also separate cleanly.
	blocksA := parse(mistralLongPrefixBody(t, sharedSys, []any{
		map[string]any{"type": "text", "text": sharedUser},
		map[string]any{"type": "text", "text": "task-A"},
	}))
	blocksB := parse(mistralLongPrefixBody(t, sharedSys, []any{
		map[string]any{"type": "text", "text": sharedUser},
		map[string]any{"type": "text", "text": "task-B"},
	}))
	if s.mistralIdentity(cfg, "mistral\x00client", nil, blocksA).Fingerprint == s.mistralIdentity(cfg, "mistral\x00client", nil, blocksB).Fingerprint {
		t.Fatal("distinct multi-block long conversations collided on Mistral message_hmac")
	}

	// Differences past 4096 bytes in the system prompt alone must also separate.
	longSysA := parse(mistralLongPrefixBody(t, sharedSys+"repo-A", "start"))
	longSysB := parse(mistralLongPrefixBody(t, sharedSys+"repo-B", "start"))
	if s.mistralIdentity(cfg, "mistral\x00client", nil, longSysA).Fingerprint == s.mistralIdentity(cfg, "mistral\x00client", nil, longSysB).Fingerprint {
		t.Fatal("distinct long-system conversations collided on Mistral message_hmac")
	}

	// Exactly at 4096 bytes stays legacy; one byte past it appends the digest.
	atClip := parse(mistralLongPrefixBody(t, strings.Repeat("s", 100), strings.Repeat("u", 4096)))
	pastClip := parse(mistralLongPrefixBody(t, strings.Repeat("s", 100), strings.Repeat("u", 4096)+"x"))
	if stableConversationFull(routingHistory(atClip)) != stableConversation(routingHistory(atClip)) {
		t.Fatal("text at the 4096-byte boundary must keep the legacy representation")
	}
	if stableConversationFull(routingHistory(atClip)) == stableConversationFull(routingHistory(pastClip)) {
		t.Fatal("clip-boundary conversations collided")
	}
}

func TestMistralGatewayLongConversationsGetDistinctCacheKeysAndAffinity(t *testing.T) {
	e := newMistralEnv(t)
	sharedSys := strings.Repeat("s", 5000)
	sharedUser := strings.Repeat("u", 5000)

	convATurn1 := mistralLongPrefixBody(t, sharedSys, sharedUser+"session-A-prompt")
	convBTurn1 := mistralLongPrefixBody(t, sharedSys, sharedUser+"session-B-prompt")
	convATurn2 := mistralLongPrefixBody(
		t,
		sharedSys,
		sharedUser+"session-A-prompt",
		map[string]any{"role": "assistant", "content": "working on A"},
		map[string]any{"role": "user", "content": "follow-up question for A"},
	)

	for i, body := range [][]byte{convATurn1, convBTurn1, convATurn2} {
		status, reply := e.post(t, "/v1/chat/completions", string(body), nil)
		if status != 200 {
			t.Fatalf("call %d failed: %d %s", i, status, reply)
		}
	}
	if e.count() != 3 {
		t.Fatalf("unexpected upstream call count: %d", e.count())
	}

	extract := func(idx int) (affinity, cacheKey string) {
		t.Helper()
		call := e.call(idx)
		affinity = call.header.Get("X-Affinity")
		var sent map[string]any
		if err := json.Unmarshal([]byte(call.body), &sent); err != nil {
			t.Fatal(err)
		}
		cacheKey, _ = sent["prompt_cache_key"].(string)
		if !strings.HasPrefix(affinity, "apb-mistral-") || cacheKey != affinity {
			t.Fatalf("call %d did not synthesize matching X-Affinity (%q) and prompt_cache_key (%q)", idx, affinity, cacheKey)
		}
		return affinity, cacheKey
	}

	affA1, keyA1 := extract(0)
	affB1, keyB1 := extract(1)
	affA2, keyA2 := extract(2)

	if affA1 == affB1 || keyA1 == keyB1 {
		t.Fatal("distinct long conversations merged onto one X-Affinity and prompt_cache_key")
	}
	if affA1 != affA2 || keyA1 != keyA2 {
		t.Fatal("same long conversation changed X-Affinity or prompt_cache_key on turn 2")
	}
}

func TestMistralCacheRangeInferredLongPrefixSeparation(t *testing.T) {
	s := &Server{secret: bytes.Repeat([]byte{9}, 32)}
	cfg := config.Default()
	cfg.MistralVIP.CacheRange = &config.MistralCacheRange{Enabled: true}

	parse := func(raw []byte) map[string]any {
		t.Helper()
		obj, err := parseRoutingBodyWithHistory(raw, true, false)
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}

	sharedSys := strings.Repeat("s", 5000)
	sharedUser := strings.Repeat("u", 5000)
	bodyA1 := parse(mistralLongPrefixBody(t, sharedSys, sharedUser+"vip-A"))
	bodyB1 := parse(mistralLongPrefixBody(t, sharedSys, sharedUser+"vip-B"))
	bodyA2 := parse(mistralLongPrefixBody(
		t,
		sharedSys,
		sharedUser+"vip-A",
		map[string]any{"role": "assistant", "content": "ok"},
		map[string]any{"role": "user", "content": "turn 2"},
	))

	reqA1 := s.newCacheRangeRequest(cfg, config.ProviderMistralVIP, "m", "scope", Identity{}, bodyA1)
	reqB1 := s.newCacheRangeRequest(cfg, config.ProviderMistralVIP, "m", "scope", Identity{}, bodyB1)
	reqA2 := s.newCacheRangeRequest(cfg, config.ProviderMistralVIP, "m", "scope", Identity{}, bodyA2)
	if reqA1 == nil || reqB1 == nil || reqA2 == nil || !reqA1.inferred {
		t.Fatal("expected inferred cacheRange requests")
	}
	if reqA1.key == reqB1.key {
		t.Fatal("distinct long conversations collided on inferred VIP cache-range key")
	}
	if reqA1.key != reqA2.key {
		t.Fatal("same long conversation changed inferred VIP cache-range key across turns")
	}
}
