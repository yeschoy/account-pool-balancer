package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"account-pool-balancer/internal/config"
)

func mistralLongPrefixBody(t testing.TB, sys, user any, extra ...map[string]any) []byte {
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
	if mistralStableConversation(shortA) != stableConversation(shortA) {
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
	if stableConversation(longUserA) != stableConversation(longUserB) {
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
	longSysA := parse(mistralLongPrefixBody(t, sharedSys+"repo-A", "start-task-longer"))
	longSysB := parse(mistralLongPrefixBody(t, sharedSys+"repo-B", "start-task-longer"))
	if s.mistralIdentity(cfg, "mistral\x00client", nil, longSysA).Fingerprint == s.mistralIdentity(cfg, "mistral\x00client", nil, longSysB).Fingerprint {
		t.Fatal("distinct long-system conversations collided on Mistral message_hmac")
	}

	// Exactly at 4096 bytes stays legacy; one byte past it switches to v2 digest.
	atClip := parse(mistralLongPrefixBody(t, strings.Repeat("s", 100), strings.Repeat("u", 4096)))
	pastClip := parse(mistralLongPrefixBody(t, strings.Repeat("s", 100), strings.Repeat("u", 4096)+"x"))
	if mistralStableConversation(atClip) != stableConversation(atClip) {
		t.Fatal("text at the 4096-byte boundary must keep the legacy representation")
	}
	if mistralStableConversation(atClip) == mistralStableConversation(pastClip) {
		t.Fatal("clip-boundary conversations collided")
	}
}

func TestMistralCodexMultiPreambleAndGenericOpenerAndMultimodal(t *testing.T) {
	s := &Server{secret: bytes.Repeat([]byte{11}, 32)}
	cfg := config.Default()

	parse := func(raw []byte) map[string]any {
		t.Helper()
		obj, err := parseRoutingBodyWithHistory(raw, true, false)
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}
	fp := func(raw []byte) string {
		t.Helper()
		id := s.mistralIdentity(cfg, "mistral\x00client", nil, parse(raw))
		if id.Source != "message_hmac" || id.Fingerprint == "" {
			t.Fatalf("expected message_hmac fallback, got %+v", id)
		}
		return id.Fingerprint
	}

	// 1. Codex multi-user boilerplate preamble on /v1/chat/completions:
	//    user[0] = shared AGENTS.md + <environment_context>, user[1] = real task.
	envMsg := map[string]any{"role": "user", "content": "# AGENTS.md\n" + strings.Repeat("rule\n", 1000) + "<environment_context>cwd=/repo/app</environment_context>"}
	codexA1 := mistralLongPrefixBody(t, "You are Codex.", envMsg["content"],
		map[string]any{"role": "user", "content": "Implement OAuth2 PKCE login"},
	)
	codexA2 := mistralLongPrefixBody(t, "You are Codex.", envMsg["content"],
		map[string]any{"role": "user", "content": "Implement OAuth2 PKCE login"},
		map[string]any{"role": "assistant", "content": "Checking auth.go"},
		map[string]any{"role": "user", "content": "Now add unit tests"},
	)
	codexB1 := mistralLongPrefixBody(t, "You are Codex.", envMsg["content"],
		map[string]any{"role": "user", "content": "Fix SQLite busy timeout"},
	)
	if fp(codexA1) != fp(codexA2) {
		t.Fatal("Codex multi-preamble conversation changed fingerprint between turn 1 and turn 2")
	}
	if fp(codexA1) == fp(codexB1) {
		t.Fatal("distinct Codex multi-preamble conversations collided on shared user[0]")
	}

	// 2. Codex Responses API (/v1/responses) with instructions + input array:
	respRaw := func(items []any) []byte {
		b, err := json.Marshal(map[string]any{
			"model":        "deepseek-v4-1-flash-1017",
			"instructions": "You are Codex.",
			"input":        items,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	rA1 := respRaw([]any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<environment_context>cwd=/repo</environment_context>"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Refactor cache layer"}}},
	})
	rA2 := respRaw([]any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<environment_context>cwd=/repo</environment_context>"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Refactor cache layer"}}},
		map[string]any{"type": "function_call", "name": "read_file", "arguments": `{"path":"a.go"}`},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Keep going with tests"}}},
	})
	rB1 := respRaw([]any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<environment_context>cwd=/repo</environment_context>"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Debug TLS handshake"}}},
	})
	if fp(rA1) != fp(rA2) {
		t.Fatal("Responses multi-preamble conversation changed fingerprint on turn 2")
	}
	if fp(rA1) == fp(rB1) {
		t.Fatal("distinct Responses multi-preamble conversations collided")
	}

	// 3. Generic low-entropy opener ("hi" / "你好"): diverges on turn 2 and holds on turn 3.
	hiAT2 := mistralLongPrefixBody(t, "Agent", envMsg["content"],
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "Hello! How can I help?"},
		map[string]any{"role": "user", "content": "Inspect memory leak in proxy.go"},
	)
	hiAT3 := mistralLongPrefixBody(t, "Agent", envMsg["content"],
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "Hello! How can I help?"},
		map[string]any{"role": "user", "content": "Inspect memory leak in proxy.go"},
		map[string]any{"role": "assistant", "content": "Reading proxy.go"},
		map[string]any{"role": "user", "content": "Check goroutines too"},
	)
	hiBT2 := mistralLongPrefixBody(t, "Agent", envMsg["content"],
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "Hello! How can I help?"},
		map[string]any{"role": "user", "content": "Update README deployment guide"},
	)
	if fp(hiAT2) != fp(hiAT3) {
		t.Fatal("generic opener conversation changed fingerprint from turn 2 to turn 3")
	}
	if fp(hiAT2) == fp(hiBT2) {
		t.Fatal("parallel generic-opener conversations collided on turn 2")
	}

	// 4. Multimodal screenshots with identical text and identical PNG header prefix.
	pngPrefix := "data:image/png;base64," + strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAB4AAAAQ4", 20)
	imgA := mistralLongPrefixBody(t, "Agent", []any{
		map[string]any{"type": "text", "text": "看这张报错截图"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": pngPrefix + "SCREENSHOT_A_BODY"}},
	})
	imgAT2 := mistralLongPrefixBody(t, "Agent", []any{
		map[string]any{"type": "text", "text": "看这张报错截图"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": pngPrefix + "SCREENSHOT_A_BODY"}},
	},
		map[string]any{"role": "assistant", "content": "看到报错了"},
		map[string]any{"role": "user", "content": "怎么修"},
	)
	imgB := mistralLongPrefixBody(t, "Agent", []any{
		map[string]any{"type": "text", "text": "看这张报错截图"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": pngPrefix + "SCREENSHOT_B_BODY"}},
	})
	if fp(imgA) != fp(imgAT2) {
		t.Fatal("multimodal conversation changed fingerprint on turn 2")
	}
	if fp(imgA) == fp(imgB) {
		t.Fatal("distinct screenshots with identical text and PNG header collided")
	}

	// 5. Volatile timestamps in long system/preamble do not bust the fingerprint across turns.
	sysPad := strings.Repeat("s", 5000)
	tsT1 := mistralLongPrefixBody(t,
		sysPad+"\nCurrent time: 2027-01-02T12:00:01Z / 2027年1月2日 12:00:01 / clock 12:00:01",
		"Investigate latency spike in router",
	)
	tsT2 := mistralLongPrefixBody(t,
		sysPad+"\nCurrent time: 2027-01-03T08:15:42+08:00 / 2027年1月3日 8:15:42 / clock 08:15:42",
		"Investigate latency spike in router",
		map[string]any{"role": "assistant", "content": "Checking metrics"},
		map[string]any{"role": "user", "content": "Also inspect p99"},
	)
	if fp(tsT1) != fp(tsT2) {
		t.Fatal("volatile timestamp change in long system prompt busted Mistral fallback fingerprint")
	}

	// 6. Volatile timestamps (ISO, slash, Chinese, clock) in SHORT conversations (<= 4096B)
	//    also stay sticky, while URL date paths remain distinct.
	shortTsT1 := mistralLongPrefixBody(t,
		"You are a helpful assistant. Current time: 2027/1/2 9:05:12 (2027-01-02T09:05:12Z)",
		"Explain Go mutex fairness at 09:05:12",
	)
	shortTsT2 := mistralLongPrefixBody(t,
		"You are a helpful assistant. Current time: 2027/01/03 18:42:59 (2027-01-03T18:42:59+08:00)",
		"Explain Go mutex fairness at 18:42:59",
		map[string]any{"role": "assistant", "content": "Go mutexes switch to starvation mode..."},
		map[string]any{"role": "user", "content": "What about RWMutex?"},
	)
	if fp(shortTsT1) != fp(shortTsT2) {
		t.Fatal("volatile timestamp change in short conversation busted Mistral fallback fingerprint")
	}
	urlDateA := mistralLongPrefixBody(t, "Reader", "Summarize https://example.com/2027/01/02/release-notes")
	urlDateB := mistralLongPrefixBody(t, "Reader", "Summarize https://example.com/2027/01/03/release-notes")
	if fp(urlDateA) == fp(urlDateB) {
		t.Fatal("distinct URL date paths should not collapse into one fingerprint")
	}
}

func TestMistralDynamicSecondarySystemAndAssistantlessMultiUserSticky(t *testing.T) {
	s := &Server{secret: bytes.Repeat([]byte{13}, 32)}
	cfg := config.Default()

	parse := func(raw []byte) map[string]any {
		t.Helper()
		obj, err := parseRoutingBodyWithHistory(raw, true, false)
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}
	fp := func(raw []byte) string {
		t.Helper()
		id := s.mistralIdentity(cfg, "mistral\x00client", nil, parse(raw))
		if id.Source != "message_hmac" || id.Fingerprint == "" {
			t.Fatalf("expected message_hmac fallback, got %+v", id)
		}
		return id.Fingerprint
	}
	mkRaw := func(msgs []any) []byte {
		t.Helper()
		b, err := json.Marshal(map[string]any{
			"model":    "deepseek-v4-1-flash-1017",
			"stream":   false,
			"messages": msgs,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// 1. Dynamic second system / developer message must not bust stickiness across turns.
	sysT1 := mkRaw([]any{
		map[string]any{"role": "system", "content": "Base system prompt for coding assistant."},
		map[string]any{"role": "system", "content": "Dynamic turn-1 state: memory_id=aaa token_budget=12000"},
		map[string]any{"role": "user", "content": "Audit the SQLite connection pool settings."},
	})
	sysT2 := mkRaw([]any{
		map[string]any{"role": "system", "content": "Base system prompt for coding assistant."},
		map[string]any{"role": "developer", "content": "Dynamic turn-2 state: memory_id=bbb token_budget=9400"},
		map[string]any{"role": "user", "content": "Audit the SQLite connection pool settings."},
		map[string]any{"role": "assistant", "content": "Checking db.go"},
		map[string]any{"role": "user", "content": "Also check busy_timeout."},
	})
	if fp(sysT1) != fp(sysT2) {
		t.Fatal("dynamic secondary system/developer message busted Mistral fallback fingerprint")
	}

	// 2. Assistant-less multi-user requests (stream=false regression): once user[0]
	//    is a real prompt (not a shared boilerplate preamble), appended user[1..N]
	//    messages must be ignored so stickiness holds across turns.
	largeSys := strings.Repeat("S", 8000)
	realUser0 := "Summarize the following incremental agent transcript and extract action items."
	multiUserT1 := mkRaw([]any{
		map[string]any{"role": "system", "content": largeSys},
		map[string]any{"role": "user", "content": realUser0},
		map[string]any{"role": "user", "content": strings.Repeat("turn-1-log-line\n", 1000)},
	})
	multiUserT2 := mkRaw([]any{
		map[string]any{"role": "system", "content": largeSys},
		map[string]any{"role": "user", "content": realUser0},
		map[string]any{"role": "user", "content": strings.Repeat("turn-2-different-log-line\n", 2000)},
		map[string]any{"role": "user", "content": "extra user message appended without assistant"},
	})
	multiUserOther := mkRaw([]any{
		map[string]any{"role": "system", "content": largeSys},
		map[string]any{"role": "user", "content": "Different real task for another conversation."},
		map[string]any{"role": "user", "content": strings.Repeat("turn-1-log-line\n", 1000)},
	})
	if fp(multiUserT1) != fp(multiUserT2) {
		t.Fatal("assistant-less multi-user conversation changed fingerprint when trailing user messages changed")
	}
	if fp(multiUserT1) == fp(multiUserOther) {
		t.Fatal("distinct assistant-less conversations collided on shared system prompt")
	}

	// 3. Multi-preamble cap & secondary user clipping:
	//    - Up to mistralMaxPreambleUsers (3) leading preamble user messages are accepted;
	//      a 4th leading user stops scanning even if it starts with a preamble tag.
	//    - Secondary real user messages (user[1+] after a preamble) are clipped at 4096B.
	p1 := "<environment_context>cwd=/repo/a</environment_context>"
	p2 := "<instructions>Follow repo rules.</instructions>"
	p3 := "<permissions>sandbox=workspace-write</permissions>"
	shared4k := strings.Repeat("a", 4096)
	clippedT1 := mkRaw([]any{
		map[string]any{"role": "system", "content": "Codex"},
		map[string]any{"role": "user", "content": p1},
		map[string]any{"role": "user", "content": shared4k + "-tail-turn1"},
	})
	clippedT2 := mkRaw([]any{
		map[string]any{"role": "system", "content": "Codex"},
		map[string]any{"role": "user", "content": p1},
		map[string]any{"role": "user", "content": shared4k + "-tail-turn2-appended"},
	})
	if fp(clippedT1) != fp(clippedT2) {
		t.Fatal("secondary user message tail beyond 4096 bytes should be clipped to preserve stickiness")
	}
	capT1 := mkRaw([]any{
		map[string]any{"role": "system", "content": "Codex"},
		map[string]any{"role": "user", "content": p1},
		map[string]any{"role": "user", "content": p2},
		map[string]any{"role": "user", "content": p3},
		map[string]any{"role": "user", "content": "<system-reminder>fourth-preamble-stops-here</system-reminder>"},
		map[string]any{"role": "user", "content": "trailing-user-A"},
	})
	capT2 := mkRaw([]any{
		map[string]any{"role": "system", "content": "Codex"},
		map[string]any{"role": "user", "content": p1},
		map[string]any{"role": "user", "content": p2},
		map[string]any{"role": "user", "content": p3},
		map[string]any{"role": "user", "content": "<system-reminder>fourth-preamble-stops-here</system-reminder>"},
		map[string]any{"role": "user", "content": "trailing-user-B"},
	})
	if fp(capT1) != fp(capT2) {
		t.Fatal("4th leading user message must cap preamble scanning and ignore subsequent user messages")
	}
}

func TestMistralStableConversationRawAndDecodedParity(t *testing.T) {
	pngPrefix := "data:image/png;base64," + strings.Repeat("A", 400)
	// Multi-byte UTF-8 and JSON escapes right across the 4096-byte secondary clip boundary.
	utf8Boundary := strings.Repeat("x", 4094) + "中文边界\n\"quoted\"\t\\slash\\" + strings.Repeat("z", 2000)
	unicodeEscapeBoundary := strings.Repeat("a", 4090) + "\u4e2d\u6587\u003cscript\u003e" + strings.Repeat("b", 2000)
	mkRaw := func(msgs []any) []byte {
		b, err := json.Marshal(map[string]any{
			"model":    "deepseek-v4-1-flash-1017",
			"messages": msgs,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cases := [][]byte{
		mistralLongPrefixBody(t, "short sys", "short question"),
		mistralLongPrefixBody(t, strings.Repeat("s", 5000)+" 2027-01-02T12:34:56Z", strings.Repeat("u", 5000)+"tail"),
		mistralLongPrefixBody(t, "Codex", "<environment_context>cwd=/a</environment_context>",
			map[string]any{"role": "user", "content": "Build feature X"},
			map[string]any{"role": "assistant", "content": "On it"},
		),
		mistralLongPrefixBody(t, "Agent", "<env/>",
			map[string]any{"role": "user", "content": "你好"},
			map[string]any{"role": "assistant", "content": "你好，请说"},
			map[string]any{"role": "user", "content": "优化查询"},
		),
		mistralLongPrefixBody(t, "Agent", []any{
			map[string]any{"type": "text", "text": "describe"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": pngPrefix + "X"}},
		}),
		// Dynamic second system + assistant-less trailing user messages.
		mkRaw([]any{
			map[string]any{"role": "system", "content": "Base system"},
			map[string]any{"role": "developer", "content": "Dynamic state"},
			map[string]any{"role": "user", "content": "Real task prompt"},
			map[string]any{"role": "user", "content": strings.Repeat("ignored", 1000)},
		}),
		// Clipped secondary user string with UTF-8 + single-char escapes across 4096B.
		mkRaw([]any{
			map[string]any{"role": "system", "content": "Codex"},
			map[string]any{"role": "user", "content": "<environment_context>cwd=/repo</environment_context>"},
			map[string]any{"role": "user", "content": utf8Boundary},
		}),
		// Clipped secondary user array blocks spanning the 4096B boundary with \u escapes.
		mkRaw([]any{
			map[string]any{"role": "system", "content": "Codex"},
			map[string]any{"role": "user", "content": "# AGENTS.md\nRepo guidelines"},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": strings.Repeat("p", 4094)},
				map[string]any{"type": "text", "text": "中文跨块截断" + strings.Repeat("q", 1000)},
			}},
		}),
		// Generic opener with clipped postAssistantUser containing \u escapes across 4096B.
		mkRaw([]any{
			map[string]any{"role": "system", "content": "Agent"},
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": utf8Boundary},
			map[string]any{"role": "user", "content": unicodeEscapeBoundary},
		}),
	}
	for i, raw := range cases {
		lazy, err := parseRoutingBodyWithHistory(raw, true, false)
		if err != nil {
			t.Fatalf("case %d lazy parse: %v", i, err)
		}
		var full map[string]any
		if err := json.Unmarshal(raw, &full); err != nil {
			t.Fatalf("case %d full unmarshal: %v", i, err)
		}
		gotLazy := mistralStableConversation(lazy)
		gotFull := mistralStableConversation(full)
		if gotLazy == "" || gotLazy != gotFull {
			t.Fatalf("case %d raw vs decoded mismatch:\n lazy=%q\n full=%q", i, gotLazy, gotFull)
		}
	}
}

func TestMistralGatewayLongConversationsGetDistinctCacheKeysAndAffinity(t *testing.T) {
	e := newMistralEnv(t)
	sharedSys := strings.Repeat("s", 5000)
	sharedEnv := "<environment_context>" + strings.Repeat("u", 5000) + "</environment_context>"

	// Codex-style multi-user preamble: shared system + shared user[0] env, distinct user[1] task.
	convATurn1 := mistralLongPrefixBody(t, sharedSys, sharedEnv,
		map[string]any{"role": "user", "content": "session-A-prompt"},
	)
	convBTurn1 := mistralLongPrefixBody(t, sharedSys, sharedEnv,
		map[string]any{"role": "user", "content": "session-B-prompt"},
	)
	convATurn2 := mistralLongPrefixBody(t, sharedSys, sharedEnv,
		map[string]any{"role": "user", "content": "session-A-prompt"},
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
		t.Fatal("distinct Codex multi-preamble conversations merged onto one X-Affinity and prompt_cache_key")
	}
	if affA1 != affA2 || keyA1 != keyA2 {
		t.Fatal("same Codex multi-preamble conversation changed X-Affinity or prompt_cache_key on turn 2")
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
	sharedEnv := "<environment_context>" + strings.Repeat("u", 5000) + "</environment_context>"
	bodyA1 := parse(mistralLongPrefixBody(t, sharedSys, sharedEnv,
		map[string]any{"role": "user", "content": "vip-task-A"},
	))
	bodyB1 := parse(mistralLongPrefixBody(t, sharedSys, sharedEnv,
		map[string]any{"role": "user", "content": "vip-task-B"},
	))
	bodyA2 := parse(mistralLongPrefixBody(t, sharedSys, sharedEnv,
		map[string]any{"role": "user", "content": "vip-task-A"},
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

func BenchmarkMistralIdentityFallback(b *testing.B) {
	s := &Server{secret: bytes.Repeat([]byte{21}, 32)}
	cfg := config.Default()
	const scope = "mistral\x00bench-client"

	// Realistic 64-turn coding-agent histories: 32KB system + 32KB env preamble + 64 turns.
	sysPrompt := strings.Repeat("You are a coding agent. Follow repository conventions.\n", 600) + "Current time: 2027-01-02T12:34:56Z"
	envPreamble := "<environment_context>\n" + strings.Repeat("file: internal/server/module.go\n", 1000) + "</environment_context>"
	bigAssistant := strings.Repeat("Analyzing codebase and executing tool calls. ", 500)

	mkHistory := func(extraLeading []map[string]any, turns int) map[string]any {
		msgs := make([]map[string]any, 0, 2+len(extraLeading)+turns*2)
		msgs = append(msgs, map[string]any{"role": "system", "content": sysPrompt})
		msgs = append(msgs, extraLeading...)
		for i := 0; i < turns; i++ {
			msgs = append(msgs,
				map[string]any{"role": "assistant", "content": bigAssistant},
				map[string]any{"role": "user", "content": fmt.Sprintf("follow-up turn %d with details", i)},
			)
		}
		raw, err := json.Marshal(map[string]any{
			"model":    "deepseek-v4-1-flash-1017",
			"messages": msgs,
		})
		if err != nil {
			b.Fatal(err)
		}
		obj, err := parseRoutingBodyWithHistory(raw, true, false)
		if err != nil {
			b.Fatal(err)
		}
		return obj
	}

	claudeObj := mkHistory([]map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": envPreamble},
			map[string]any{"type": "text", "text": "Fix cache collision in Mistral routing"},
		}},
	}, 64)
	codexObj := mkHistory([]map[string]any{
		{"role": "user", "content": envPreamble},
		{"role": "user", "content": "Fix cache collision in Mistral routing"},
	}, 64)
	genericObj := mkHistory([]map[string]any{
		{"role": "user", "content": envPreamble},
		{"role": "user", "content": "hi"},
	}, 64)

	explicitHdr := http.Header{"Session-Id": []string{"bench-session-123456"}}

	b.Run("explicit_header", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if id := s.mistralIdentity(cfg, scope, explicitHdr, codexObj); id.Fingerprint == "" {
				b.Fatal("empty")
			}
		}
	})
	b.Run("fallback_claude_64turns", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if id := s.mistralIdentity(cfg, scope, nil, claudeObj); id.Source != "message_hmac" {
				b.Fatal("unexpected")
			}
		}
	})
	b.Run("fallback_codex_preamble_64turns", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if id := s.mistralIdentity(cfg, scope, nil, codexObj); id.Source != "message_hmac" {
				b.Fatal("unexpected")
			}
		}
	})
	b.Run("fallback_generic_turn2_64turns", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if id := s.mistralIdentity(cfg, scope, nil, genericObj); id.Source != "message_hmac" {
				b.Fatal("unexpected")
			}
		}
	})
}

func BenchmarkMistralNormWriterVsRegex200KiB(b *testing.B) {
	payload := strings.Repeat("Repository instructions and prompt text 2027-01-02T12:34:56Z and 2027年1月2日 12:34:56.\n", 2400)
	b.Run("streaming_zero_regex", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		for b.Loop() {
			var hw mistralNormHashWriter
			hw.h = sha256.New()
			hw.writeNormalized(payload)
			hw.flush()
			var sum [sha256.Size]byte
			hw.h.Sum(sum[:0])
		}
	})
	b.Run("regex_replace_then_hash", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		for b.Loop() {
			norm := normalizeVolatileTimestamps(payload)
			sum := sha256.Sum256([]byte(norm))
			_ = sum
		}
	})
}
