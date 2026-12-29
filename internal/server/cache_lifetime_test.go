package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"account-pool-balancer/internal/stats"
)

func TestCacheLifetimeSeedsOnceFromRequestLogs(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ts := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	early := now.Add(-50 * time.Hour).Format(time.RFC3339Nano)
	lines := []string{
		// Chat usage: prompt tokens already include the cache reads.
		`{"ts":"` + early + `","provider":"mistral","path":"/v1/chat/completions","inboundProtocol":"openai","accountId":"m1","model":"dsk","inputTokens":100,"cachedTokens":60}`,
		// Mistral Messages adapter records Chat usage although the client spoke Messages.
		`{"ts":"` + ts + `","provider":"mistral","path":"/v1/messages","inboundProtocol":"anthropic","accountId":"m1","model":"dsk","inputTokens":200,"cachedTokens":50}`,
		// Messages usage excludes cache reads; strict Responses pools also add writes.
		`{"ts":"` + ts + `","provider":"factory","path":"/v1/messages","inboundProtocol":"anthropic","accountId":"f1","model":"claude","inputTokens":10,"cachedTokens":80,"cacheCreationTokens":10}`,
		`{"ts":"` + ts + `","provider":"river","path":"/v1/messages","inboundProtocol":"anthropic","accountId":"r1","model":"claude","inputTokens":20,"cachedTokens":80,"cacheCreationTokens":30}`,
		// Not measured: no cache usage reported.
		`{"ts":"` + ts + `","provider":"mistral","path":"/v1/chat/completions","inboundProtocol":"openai","accountId":"m1","model":"dsk","inputTokens":999}`,
		`not json`,
	}
	logPath := filepath.Join(dir, "logs", "requests-"+now.Format("2006-01-02")+".jsonl")
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(s *Server, provider string, want stats.CacheTally) {
		t.Helper()
		if got := s.stats.LifetimeFor(provider).Total; got != want {
			t.Fatalf("%q lifetime = %+v, want %+v", provider, got, want)
		}
	}
	check(s, "mistral", stats.CacheTally{Prompt: 300, Cached: 110, Requests: 2})
	check(s, "factory", stats.CacheTally{Prompt: 100, Cached: 80, Requests: 1})
	check(s, "river", stats.CacheTally{Prompt: 100, Cached: 80, Requests: 1})
	check(s, "", stats.CacheTally{Prompt: 500, Cached: 270, Requests: 4})
	if got := s.stats.LifetimeFor("mistral").Since.Format(time.RFC3339Nano); got != early {
		t.Fatalf("since = %s, want earliest log %s", got, early)
	}
	if got := s.stats.LifetimeFor("mistral").Accounts["m1"]; got.Requests != 2 {
		t.Fatalf("account tally: %+v", got)
	}
	// Live traffic adds on top; the 24h reset leaves the lifetime alone.
	in, cached := int64(100), int64(100)
	s.stats.Record(stats.Sample{Provider: "mistral", AccountID: "m1", Model: "dsk", Input: &in, Cached: &cached, Prompt: 100})
	s.stats.ResetCacheRates("mistral")
	check(s, "mistral", stats.CacheTally{Prompt: 400, Cached: 210, Requests: 3})
	if err := s.saveMetadata(true); err != nil {
		t.Fatal(err)
	}
	s.logs.Close()

	// A persisted tally is never reseeded, so logs already counted live are
	// not counted twice.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"ts":"` + ts + `","provider":"mistral","path":"/v1/chat/completions","inboundProtocol":"openai","accountId":"m1","model":"dsk","inputTokens":100,"cachedTokens":100}` + "\n")
	f.Close()
	restarted, err := New(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.logs.Close)
	check(restarted, "mistral", stats.CacheTally{Prompt: 400, Cached: 210, Requests: 3})
	check(restarted, "", stats.CacheTally{Prompt: 600, Cached: 370, Requests: 5})
}

func TestStatsPromptMatchesCacheRateDefinition(t *testing.T) {
	p := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		provider  string
		anthropic bool
		in        *int64
		want      int64
	}{
		{"mistral", false, p(100), 100},
		{"river", true, p(20), 100},   // + cached only
		{"factory", true, p(10), 110}, // + cached + writes
		{"factory", false, p(10), 10},
		{"river", true, nil, 0},
	} {
		if got := statsPrompt(tc.provider, tc.anthropic, tc.in, p(80), p(20)); got != tc.want {
			t.Errorf("%s anthropic=%v: %d, want %d", tc.provider, tc.anthropic, got, tc.want)
		}
	}
}
