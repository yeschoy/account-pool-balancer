package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/logstore"
)

func TestGoPrivateBodyPreservesPrivacyAndFastPaths(t *testing.T) {
	// 1. Clean JSON object without private keys returns unchanged valid JSON.
	clean := []byte(`{"model":"kimi-k2.5","messages":[{"role":"user","content":"hello"}]}`)
	if got := goPrivateBody(clean); !bytes.Equal(got, clean) {
		t.Fatalf("clean body unexpectedly modified: %s", got)
	}

	// 2. Top-level and metadata private keys are redacted while large messages stay intact.
	withSecrets := []byte(`{
		"model": "kimi-k2.5",
		"prompt_cache_key": "secret-cache-1",
		"promptCacheKey": "secret-cache-2",
		"session_id": "sess-top",
		"conversation_id": "conv-top",
		"thread_id": "thread-top",
		"previous_response_id": "prev-1",
		"metadata": {
			"user_id": "u-secret",
			"session_id": "meta-sess",
			"sessionId": "meta-sess-camel",
			"conversation_id": "meta-conv",
			"thread_id": "meta-thread",
			"parent_session_id": "meta-parent",
			"project_id": "meta-proj",
			"keep": "visible"
		},
		"messages": [{"role":"user","content":"keep-this-content"}]
	}`)
	redacted := string(goPrivateBody(withSecrets))
	for _, leak := range []string{
		"secret-cache-1", "secret-cache-2", "sess-top", "conv-top", "thread-top", "prev-1",
		"u-secret", "meta-sess", "meta-sess-camel", "meta-conv", "meta-thread", "meta-parent", "meta-proj",
	} {
		if strings.Contains(redacted, leak) {
			t.Fatalf("goPrivateBody leaked %q in %s", leak, redacted)
		}
	}
	if !strings.Contains(redacted, "keep-this-content") || !strings.Contains(redacted, `"keep":"visible"`) {
		t.Fatalf("goPrivateBody lost non-private fields: %s", redacted)
	}

	// 3. SSE / non-object / malformed payloads return the exact omission sentinel.
	for _, bad := range []string{
		"data: {\"id\":\"1\"}\n\n",
		"   null  ",
		`[1,2,3]`,
		`{"session_id":"leak", broken`,
	} {
		got := string(goPrivateBody([]byte(bad)))
		if got != string(goBodyOmitted) {
			t.Fatalf("goPrivateBody(%q) = %q, want %q", bad, got, goBodyOmitted)
		}
	}
}

func TestRedactSecretsCorrectnessAndPrefixFallback(t *testing.T) {
	cfg := config.Default()
	cfg.Accounts = []config.Account{
		{ID: "a1", RuntimeKey: "customkey-12345678", ControlKey: "ctrlsecret-abcdef", ProxyURL: "http://proxyuser:proxypass@10.0.0.1:8080"},
	}
	cases := []struct {
		in   string
		leak string
	}{
		{"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.abc.def", "eyJhbGci"},
		{"authorization: bEaReR token_mixed_case_12345", "token_mixed_case"},
		{"key sk-amr-secret999999", "secret999999"},
		{"key sk-live1234567890abcdef", "live1234567890"},
		{"ctrl vela_ctrl_xyz9876543", "xyz9876543"},
		{"rev rv_abcdef0123456789ab", "abcdef0123456789"},
		{"th thk_live_secret_token", "secret_token"},
		{"ms mstrl_secret_token_99", "secret_token_99"},
		{"fk fk-1234567890", "1234567890"},
		{"proxy socks5h://alice:s3cr3t@1.2.3.4:1080/path", "s3cr3t"},
		{"cookie __Secure-better-auth.session_token=abc.def.ghi; Path=/", "abc.def.ghi"},
		{"account customkey-12345678 and ctrlsecret-abcdef", "customkey-12345678"},
	}
	for _, tc := range cases {
		got := redactSecrets(cfg, tc.in)
		if strings.Contains(got, tc.leak) || !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("redactSecrets(%q) = %q, leaked %q", tc.in, got, tc.leak)
		}
	}
	// Normal HTTPS URL without credentials must remain untouched.
	plain := `{"url":"https://docs.example.com/api/v1/chat","msg":"all good"}`
	if got := redactSecrets(cfg, plain); got != plain {
		t.Fatalf("normal URL unexpectedly redacted: %q", got)
	}
	// >24 unique account prefixes falls back safely to full replacer.
	manyCfg := config.Default()
	manyCfg.Revision = 9999
	for i := 0; i < 30; i++ {
		manyCfg.Accounts = append(manyCfg.Accounts, config.Account{
			ID:         fmt.Sprintf("a%d", i),
			RuntimeKey: fmt.Sprintf("p%02dx-secret-key-%d", i, i),
		})
	}
	if got := redactSecrets(manyCfg, "leaked p29x-secret-key-29 here"); strings.Contains(got, "p29x-secret-key-29") {
		t.Fatalf("many-prefix fallback leaked secret: %q", got)
	}
}

func TestCaptureWriterCircularTailStreaming(t *testing.T) {
	cw := &captureWriter{ResponseWriter: httptest.NewRecorder(), max: 32} // h = 16
	var full bytes.Buffer
	for i := 0; i < 50; i++ {
		chunk := fmt.Sprintf("c%02d-", i) // 4 bytes * 50 = 200 bytes
		full.WriteString(chunk)
		if _, err := cw.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	got, cut := cw.body()
	if !cut {
		t.Fatal("expected cut=true")
	}
	all := full.String()
	wantHead := all[:16]
	wantTail := all[len(all)-16:]
	s := string(got)
	if !strings.HasPrefix(s, wantHead) || !strings.HasSuffix(s, wantTail) || !strings.Contains(s, fmt.Sprintf("省略 %d 字节", len(all)-32)) {
		t.Fatalf("circular captureWriter mismatch:\ngot:  %q\nhead: %q\ntail: %q", s, wantHead, wantTail)
	}
	if len(cw.tail) > 16 || cap(cw.tail) > 32 {
		t.Fatalf("tail exceeded bound: len=%d cap=%d", len(cw.tail), cap(cw.tail))
	}
}

func TestGoDetailHighConcurrencyNoRaceNoLeak(t *testing.T) {
	st, err := logstore.Open(t.TempDir(), func() logstore.Limits {
		return logstore.Limits{
			RetentionDays:  7,
			MaxTotalBytes:  64 << 20,
			MaxQueuedBytes: 64 << 20,
			MaxRecords:     map[string]int{"requests": 5000, "details": 1000},
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	for !st.Ready() {
		time.Sleep(time.Millisecond)
	}
	s := &Server{logs: st}
	t.Cleanup(func() { s.closeDetails(); st.Close() })

	cfg := config.Default()
	cfg.Routing.SessionHeaders = []string{"X-Custom-Session"}
	cfg.Accounts = []config.Account{
		{ID: "go1", Provider: config.ProviderOpenCodeGo, RuntimeKey: "sk-go-topsecret-1234567890"},
	}

	reqBody := []byte(`{"model":"kimi-k2.5","prompt_cache_key":"private-cache-key","metadata":{"session_id":"private-meta-sess"},"messages":[{"role":"user","content":"hello world"}]}`)
	respBody := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hi sk-go-topsecret-1234567890"}}]}`)

	const goroutines = 16
	const perG = 20 // 320 total <= detailMaxJobs (512)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := range goroutines {
		go func(g int) {
			defer wg.Done()
			for i := range perG {
				rid := fmt.Sprintf("go_req_%d_%d", g, i)
				now := time.Now().UTC()
				rec := &requestLog{
					TS:        now,
					RequestID: rid,
					Provider:  config.ProviderOpenCodeGo,
					AccountID: "go1",
					Model:     "kimi-k2.5",
					Status:    200,
					Result:    "success",
					Protocol:  "openai",
					Stream:    false,
				}
				st.Append("requests", now, rec)
				d := &detailLog{
					TS:        now,
					RequestID: rid,
					Provider:  config.ProviderOpenCodeGo,
					AccountID: "go1",
					Model:     "kimi-k2.5",
					Status:    200,
					Result:    "success",
					Protocol:  "openai",
				}
				reqH := http.Header{
					"Authorization":    {"Bearer client-secret-token"},
					"X-Session-Id":     {"private-header-sess"},
					"X-Custom-Session": {"private-custom-sess"},
					"Content-Type":     {"application/json"},
				}
				respH := http.Header{
					"Content-Type": {"application/json"},
					"Set-Cookie":   {"session=cookie-secret"},
				}
				in := detailInput{
					cfg:        cfg,
					d:          d,
					max:        64 << 10,
					reqHeader:  reqH,
					respHeader: respH,
					reqBody:    reqBody,
					respBody:   respBody,
				}
				if !s.enqueueDetail(int64(len(reqBody)+len(respBody)), func() { s.buildDetail(in) }) {
					t.Errorf("detail job %s unexpectedly dropped", rid)
				}
			}
		}(g)
	}
	wg.Wait()
	s.waitDetails()

	if dropped := st.Dropped(); dropped != 0 {
		t.Fatalf("dropped = %d, want 0", dropped)
	}
	page, err := st.Query("details", map[string]string{"provider": config.ProviderOpenCodeGo}, time.Time{}, time.Time{}, 500, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != goroutines*perG {
		t.Fatalf("details count = %d, want %d", len(page.Items), goroutines*perG)
	}
	for _, raw := range page.Items {
		txt := string(raw)
		for _, leak := range []string{
			"private-cache-key", "private-meta-sess", "private-header-sess",
			"private-custom-sess", "client-secret-token", "cookie-secret",
			"sk-go-topsecret-1234567890",
		} {
			if strings.Contains(txt, leak) {
				t.Fatalf("detail record leaked %q: %s", leak, txt)
			}
		}
		var d detailLog
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if d.RequestHeaders["Content-Type"][0] != "application/json" {
			t.Fatalf("non-secret header corrupted: %+v", d.RequestHeaders)
		}
	}
}

func makeGoBenchBody(withPrivate bool) []byte {
	msgs := make([]map[string]any, 0, 120)
	for i := range 120 {
		msgs = append(msgs, map[string]any{
			"role":    "user",
			"content": fmt.Sprintf("Turn %d: %s", i, strings.Repeat("hello world ", 60)),
		})
	}
	doc := map[string]any{
		"model":    "kimi-k2.5",
		"stream":   true,
		"messages": msgs,
	}
	if withPrivate {
		doc["prompt_cache_key"] = "cache-key-abc-123"
		doc["metadata"] = map[string]any{"session_id": "sess-xyz-999", "keep": "ok"}
	}
	b, _ := json.Marshal(doc)
	return b
}

func BenchmarkGoPrivateBodyClean100KB(b *testing.B) {
	body := makeGoBenchBody(false)
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		_ = goPrivateBody(body)
	}
}

func BenchmarkGoPrivateBodyRedacted100KB(b *testing.B) {
	body := makeGoBenchBody(true)
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		_ = goPrivateBody(body)
	}
}

func BenchmarkGoPrivateBodySSE(b *testing.B) {
	sse := bytes.Repeat([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"), 500)
	b.SetBytes(int64(len(sse)))
	for b.Loop() {
		_ = goPrivateBody(sse)
	}
}

func BenchmarkCaptureWriterSSE(b *testing.B) {
	chunk := []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"token \"}}]}\n\n")
	for b.Loop() {
		cw := &captureWriter{ResponseWriter: discardLogBody{}, max: 64 << 10}
		for range 1000 {
			_, _ = cw.Write(chunk)
		}
		_, _ = cw.body()
	}
}

func BenchmarkAppendParallel(b *testing.B) {
	st, _ := logstore.Open(b.TempDir(), func() logstore.Limits {
		return logstore.Limits{RetentionDays: 30, MaxTotalBytes: 1 << 30, MaxRecords: map[string]int{"requests": 50000, "errors": 10000, "details": 500}}
	})
	defer st.Close()
	now := time.Now().UTC()
	b.RunParallel(func(pb *testing.PB) {
		rec := &requestLog{TS: now, RequestID: "req_1", Provider: config.ProviderOpenCodeGo, AccountID: "go1", Path: "/v1/chat/completions", Model: "kimi-k2.5", Status: 200, Result: "success", Protocol: "openai", Attempts: []attemptLog{{Account: "go1"}}}
		for pb.Next() {
			st.Append("requests", rec.TS, rec)
		}
	})
}

func BenchmarkGoBuildDetailParallel(b *testing.B) {
	st, _ := logstore.Open(b.TempDir(), func() logstore.Limits {
		return logstore.Limits{RetentionDays: 30, MaxTotalBytes: 1 << 30, MaxRecords: map[string]int{"requests": 50000, "details": 500}}
	})
	defer st.Close()
	s := &Server{logs: st}
	cfg := config.Default()
	for i := range 20 {
		cfg.Accounts = append(cfg.Accounts, config.Account{ID: fmt.Sprintf("go%d", i), Provider: config.ProviderOpenCodeGo, RuntimeKey: fmt.Sprintf("sk-go-secretkey-%02d-abcdef", i)})
	}
	reqBody := makeGoBenchBody(true)
	respBody := bytes.Repeat([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"), 200)
	reqH := http.Header{
		"Authorization": {"Bearer client-secret"},
		"X-Session-Id":  {"sess-1"},
		"Content-Type":  {"application/json"},
		"User-Agent":    {"opencode/1.0"},
	}
	respH := http.Header{"Content-Type": {"text/event-stream"}}
	now := time.Now().UTC()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			d := &detailLog{TS: now, RequestID: "req_1", Provider: config.ProviderOpenCodeGo, AccountID: "go1", Model: "kimi-k2.5", Status: 200, Result: "success", Protocol: "openai"}
			s.buildDetail(detailInput{cfg: cfg, d: d, max: 64 << 10, reqHeader: reqH, respHeader: respH, reqBody: reqBody, respBody: respBody})
		}
	})
}
