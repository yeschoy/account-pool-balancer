package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
)

func TestCacheRangeTarget(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		sumP, sumRep, prompt, r int64
		remaining               int
		want                    int64
	}{
		{"first subsidized request reaches low", 0, 0, 10000, 1000, 1, 8000},
		{"rounded up to a block", 10000, 9000, 10000, 0, 1, 7040},
		{"already in range keeps real", 10000, 8000, 10000, 8000, 1, 8000},
		{"capped at 98% of this prompt", 100000, 0, 10000, 0, 1, 9792},
		{"a real value above the cap stands", 100000, 0, 10000, 9900, 1, 9900},
		{"never below real", 100000, 0, 1000, 1000, 1, 1000},
		{"no prompt", 0, 0, 0, 0, 1, 0},
		// three rounds left: (80% of 50000 - 12000 - 3*6000) / 3 = 3334 extra
		{"ramp spreads the gap over the rounds left", 20000, 12000, 10000, 6000, 3, 9344},
		{"ramp still capped at 98% of this prompt", 10000, 0, 10000, 0, 2, 9792},
	} {
		if got := cacheRangeTarget(tc.sumP, tc.sumRep, tc.prompt, tc.r, 80, 85, 98, false, tc.remaining); got != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, got, tc.want)
		}
	}
}
func TestCacheRangeTargetLowerAbove(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		sumP, sumRep, prompt, r int64
		lower                   bool
		want                    int64
	}{
		{"off keeps a high real value", 40000, 38000, 10000, 9500, false, 9500},
		{"far above is lowered but not below low of this prompt", 40000, 38000, 10000, 9500, true, 8000},
		{"near the edge lands at high, block aligned", 40000, 34000, 10000, 9500, true, 8448},
		{"in range is untouched", 40000, 33000, 10000, 8400, true, 8400},
		{"below range still raises", 40000, 0, 10000, 0, true, 9792},
		{"never above real", 40000, 38000, 10000, 8100, true, 8000},
	} {
		if got := cacheRangeTarget(tc.sumP, tc.sumRep, tc.prompt, tc.r, 80, 85, 98, tc.lower, 1); got != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, got, tc.want)
		}
	}
}

func TestCacheRangeLedgerLowerAboveSettlesInRange(t *testing.T) {
	c := newMistralCacheRange()
	now := time.Unix(1_800_000_000, 0)
	const prompt, real = 10000, 9500
	var last *cacheRangeLog
	lowered := 0
	for i := 0; i < 45; i++ {
		q := cacheRangeTestRequest(true)
		q.settings.LowerAbove = true
		got := c.observe(q, prompt, real, now)
		c.confirm(q, prompt, true, now)
		if got > real || got < ceilBlock(prompt*80/100) {
			t.Fatalf("round %d reported %d outside [80%%, real]", i+1, got)
		}
		if i < 2 && got != real {
			t.Fatalf("round %d changed during the real rounds: %d", i+1, got)
		}
		if q.log.Reason == "lowered" {
			lowered++
			if !q.log.Applied || q.log.Subsidy != got-real || q.log.Subsidy >= 0 {
				t.Fatalf("lowered log: %+v", q.log)
			}
		}
		last = q.log
		now = now.Add(time.Minute)
	}
	if lowered == 0 || last.RateAfter == nil || *last.RateAfter < 0.80 || *last.RateAfter > 0.85 {
		t.Fatalf("session did not settle in range: lowered=%d %+v", lowered, last)
	}
	ov := c.overview(func() config.MistralCacheRange {
		s := config.DefaultMistralCacheRange()
		s.Enabled, s.LowerAbove = true, true
		return s
	}(), now)
	if ov.Sessions != 1 || len(ov.Recent) != 1 || *ov.Recent[0].ReportedRate < 0.80 || *ov.Recent[0].ReportedRate > 0.85 || ov.Recent[0].SubsidyTokens >= 0 {
		t.Fatalf("session view: %+v", ov.Recent)
	}
}
func cacheRangeTestRequest(explicit bool) *cacheRangeRequest {
	st := config.DefaultMistralCacheRange()
	st.Enabled = true
	_ = explicit // the range treats inferred and explicit sessions alike
	return &cacheRangeRequest{key: "session-key-0123456789", model: "m", settings: st}
}

func TestCacheRangeLedgerRampsSessionTotalIntoRange(t *testing.T) {
	c := newMistralCacheRange()
	now := time.Unix(1_800_000_000, 0)
	const prompt, real = 10000, 6000
	var reasons []string
	var reported []int64
	var sumP, sumRe int64
	prev := 0.0
	var last *cacheRangeLog
	for i := 0; i < 45; i++ {
		q := cacheRangeTestRequest(true)
		got := c.observe(q, prompt, real, now)
		c.confirm(q, prompt, true, now)
		sumP, sumRe = sumP+prompt, sumRe+got
		total := float64(sumRe) / float64(sumP)
		if *q.log.RateAfter != total {
			t.Fatalf("round %d rateAfter %v is not the session total %v", i+1, *q.log.RateAfter, total)
		}
		if i >= 2 && i < 8 && total <= prev {
			t.Fatalf("round %d session total did not climb: %v -> %v", i+1, prev, total)
		}
		if i >= 8 && (total < 0.80 || total > 0.85) {
			t.Fatalf("round %d session total %v outside [80%%, 85%%]", i+1, total)
		}
		prev = total
		reasons = append(reasons, q.log.Reason)
		reported = append(reported, got)
		last = q.log
		now = now.Add(time.Minute)
	}
	if want := "warmup,warmup,ramping,ramping,subsidized"; strings.Join(reasons[:5], ",") != want {
		t.Fatalf("reasons %v", reasons[:5])
	}
	// Rounds 3-5 step the per-round rate 60% -> 80% in thirds (66.7%, 73.6%,
	// 80%, block aligned); later rounds close the session gap at the 98% cap.
	if fmt.Sprint(reported[:9]) != "[6000 6000 6720 7360 8000 9792 9792 9792 8576]" {
		t.Fatalf("reported %v", reported[:9])
	}
	// 45 one-minute rounds span more than the 30-minute idle limit; only a gap restarts.
	if last.Round != 45 || last.TargetRound != 5 {
		t.Fatalf("session restarted while active: %+v", last)
	}
}

func TestCacheRangeLedgerRampClimbsEachRound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		realRounds int
		want       string
	}{
		// low 95, target round 5, real cache always 0
		{"first round real", 1, "[0 2432 4800 7168 9536]"},
		{"two real rounds", 2, "[0 0 3200 6400 9536]"},
	} {
		c := newMistralCacheRange()
		now := time.Unix(1_800_000_000, 0)
		var got []int64
		for i := 0; i < 5; i++ {
			q := cacheRangeTestRequest(true)
			q.settings.LowPercent, q.settings.HighPercent, q.settings.RealRounds, q.settings.MaxRoundPercent = 95, 98, tc.realRounds, 99
			got = append(got, c.observe(q, 10000, 0, now))
			c.confirm(q, 10000, true, now)
			now = now.Add(time.Minute)
		}
		if fmt.Sprint(got) != tc.want {
			t.Errorf("%s: reported %v want %s", tc.name, got, tc.want)
		}
	}
}

func TestCacheRangeLedgerGrowingPromptsReachRangeAfterRamp(t *testing.T) {
	c := newMistralCacheRange()
	now := time.Unix(1_800_000_000, 0)
	// A cold first round, then the previous prompt cached each time.
	var sumP, sumRe, prevRep int64
	inRange := 0
	for i := 0; i < 12; i++ {
		p := int64(20000 + 2000*i)
		real := int64(0)
		if i > 0 {
			real = p - 2000
		}
		q := cacheRangeTestRequest(true)
		got := c.observe(q, p, real, now)
		c.confirm(q, p, true, now)
		if i < 2 && got != real {
			t.Fatalf("round %d changed during the real rounds: %d", i+1, got)
		}
		if i >= 2 && i < 5 && got*100/p <= prevRep*100/(p-2000) && got > real {
			t.Fatalf("round %d per-round rate did not climb: %d", i+1, got)
		}
		sumP, sumRe, prevRep = sumP+p, sumRe+got, got
		// Above high is only allowed when the real value alone put it there.
		if r := float64(sumRe) / float64(sumP); r >= 0.80 && (r <= 0.85 || got == real) {
			inRange++
		} else if inRange > 0 {
			t.Fatalf("round %d left the range: %v", i+1, r)
		}
		now = now.Add(2 * time.Minute)
	}
	if inRange == 0 {
		t.Fatal("session never reached the range")
	}
}
func TestCacheRangeLedgerRoundCap(t *testing.T) {
	for _, capPct := range []float64{0, 95} {
		c := newMistralCacheRange()
		now := time.Unix(1_800_000_000, 0)
		raised := false
		for i := 0; i < 20; i++ {
			q := cacheRangeTestRequest(true)
			q.settings.MaxRoundPercent = capPct
			got := c.observe(q, 10000, 2000, now)
			c.confirm(q, 10000, true, now)
			if float64(got) > 10000*q.settings.RoundCap()/100 {
				t.Fatalf("cap %v round %d reported %d", capPct, i+1, got)
			}
			raised = raised || got > 2000
			now = now.Add(time.Minute)
		}
		if !raised {
			t.Fatalf("cap %v never raised", capPct)
		}
	}
	// A real value above the cap is never lowered by it.
	c := newMistralCacheRange()
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < 8; i++ {
		q := cacheRangeTestRequest(true)
		q.settings.HighPercent = 99
		if got := c.observe(q, 10000, 9950, now); got != 9950 {
			t.Fatalf("round %d changed a 99.5%% real value: %d", i+1, got)
		}
		c.confirm(q, 10000, true, now)
	}
}

func TestCacheRangeLedgerIdleRestart(t *testing.T) {
	c := newMistralCacheRange()
	now := time.Unix(1_800_000_000, 0)
	run := func() *cacheRangeLog {
		q := cacheRangeTestRequest(true)
		c.observe(q, 10000, 1000, now)
		c.confirm(q, 10000, true, now)
		return q.log
	}
	for i := 0; i < 6; i++ {
		run()
		now = now.Add(29 * time.Minute)
	}
	if lg := run(); lg.Round != 7 || lg.Reason != "subsidized" {
		t.Fatalf("29-minute gaps restarted the session: %+v", lg)
	}
	now = now.Add(31 * time.Minute)
	lg := run()
	if lg.Round != 1 || lg.Reason != "warmup" || lg.RateBefore != nil || lg.ReportedCached != 1000 {
		t.Fatalf("idle session did not restart: %+v", lg)
	}
	sh := c.shard("session-key-0123456789")
	if s := sh.sessions["session-key-0123456789"]; s.seen != 1 || s.sumP != 10000 || s.sumRe != 1000 {
		t.Fatalf("restarted totals: %+v", s)
	}
}
func TestCacheRangeDecisionCases(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	warm := func(c *mistralCacheRange, explicit bool, real int64) {
		for i := 0; i < 6; i++ {
			q := cacheRangeTestRequest(explicit)
			c.observe(q, 10000, real, now)
			c.confirm(q, 10000, true, now)
		}
	}
	c := newMistralCacheRange()
	warm(c, true, 9500)
	q := cacheRangeTestRequest(true)
	if got := c.observe(q, 10000, 9500, now); got != 9500 || q.log.Reason != "above-range" || q.log.Applied {
		t.Fatalf("above range changed: %d %+v", got, q.log)
	}
	q = cacheRangeTestRequest(true)
	q.settings.LowerAbove = true
	if got := c.observe(q, 10000, 9500, now); got != 8000 || q.log.Reason != "lowered" || !q.log.Applied || q.log.Subsidy != -1500 {
		t.Fatalf("lowerAbove did not lower: %d %+v", got, q.log)
	}
	if got := c.observe(q, 10000, 9500, now); got != 8000 {
		t.Fatalf("a repeated usage frame must keep the lowered value: %d", got)
	}
	c = newMistralCacheRange()
	warm(c, false, 0)
	q = cacheRangeTestRequest(false)
	if got := c.observe(q, 10000, 0, now); got == 0 || !q.log.Applied {
		t.Fatalf("inferred session not subsidized: %d %+v", got, q.log)
	}
	c = newMistralCacheRange()
	warm(c, true, 0)
	q = cacheRangeTestRequest(true)
	q.settings.Enabled = false
	if got := c.observe(q, 10000, 0, now); got != 0 || q.log.Reason != "disabled" {
		t.Fatalf("disabled subsidized: %d", got)
	}
	// A failed rewrite must record the real value, not the planned subsidy.
	q = cacheRangeTestRequest(true)
	sh := c.shard(q.key)
	before := *sh.sessions[q.key]
	if got := c.observe(q, 10000, 0, now); got == 0 {
		t.Fatal("expected a subsidy")
	}
	c.confirm(q, 10000, false, now)
	if q.log.Reason != "rewrite-failed" || q.log.Subsidy != 0 || q.reported != 0 {
		t.Fatalf("failed rewrite kept the subsidy: %+v", q.log)
	}
	if s := sh.sessions[q.key]; s.sumRe != before.sumRe || s.sumP != before.sumP+10000 {
		t.Fatal("ledger recorded an unsent subsidy")
	}
}

func TestCacheRangeDropsDeprioritizeAccount(t *testing.T) {
	c := newMistralCacheRange()
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < cacheDropEvents; i++ {
		key := fmt.Sprintf("drop-session-%d", i)
		for _, real := range []int64{9000, 0} {
			q := &cacheRangeRequest{key: key, trackDrops: true, account: "acct-a", bindingHit: true, settings: config.DefaultMistralCacheRange()}
			c.observe(q, 10000, real, now)
			c.confirm(q, 10000, true, now)
		}
		if i < cacheDropEvents-1 && c.deprioritized(30*time.Minute, now)["acct-a"] {
			t.Fatal("deprioritized before enough drops")
		}
	}
	if !c.deprioritized(30*time.Minute, now)["acct-a"] {
		t.Fatal("repeat dropper not deprioritized")
	}
	if c.deprioritized(30*time.Minute, now.Add(31*time.Minute))["acct-a"] {
		t.Fatal("old drops still count")
	}
	// A switch to another account is not the bound account dropping its cache.
	c = newMistralCacheRange()
	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("switch-%d", i)
		q := &cacheRangeRequest{key: key, trackDrops: true, account: "acct-a", bindingHit: true, settings: config.DefaultMistralCacheRange()}
		c.observe(q, 10000, 9000, now)
		c.confirm(q, 10000, true, now)
		q = &cacheRangeRequest{key: key, trackDrops: true, account: "acct-b", bindingHit: true, settings: config.DefaultMistralCacheRange()}
		c.observe(q, 10000, 0, now)
		c.confirm(q, 10000, true, now)
	}
	if len(c.deprioritized(30*time.Minute, now)) != 0 {
		t.Fatal("account switch counted as a drop")
	}
}

func TestCacheRangeSessionCap(t *testing.T) {
	c := newMistralCacheRange()
	now := time.Now()
	for i := 0; i < cacheRangeMaxSessions+2000; i++ {
		q := cacheRangeTestRequest(true)
		q.key = "cap-" + strconv.Itoa(i)
		c.observe(q, 100, 0, now)
		c.confirm(q, 100, true, now)
	}
	n := 0
	for i := range c.shards {
		n += len(c.shards[i].sessions)
	}
	if n > cacheRangeMaxSessions {
		t.Fatalf("ledger grew to %d sessions", n)
	}
}

func TestRewriteCachedTokens(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"chat with details", `{"id":"x","usage":{"prompt_tokens":10000,"completion_tokens":2,"total_tokens":10002,"prompt_tokens_details":{"cached_tokens":1000}}}`,
			`{"id":"x","usage":{"prompt_tokens":10000,"completion_tokens":2,"total_tokens":10002,"prompt_tokens_details":{"cached_tokens":8448}}}`},
		{"chat without details", `{"usage":{"prompt_tokens":10000,"completion_tokens":2}}`, `{"usage":{"prompt_tokens":10000,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":8448}}}`},
		{"responses body", `{"id":"r","usage":{"input_tokens":10000,"input_tokens_details":{"cached_tokens":0},"output_tokens":5}}`,
			`{"id":"r","usage":{"input_tokens":10000,"input_tokens_details":{"cached_tokens":8448},"output_tokens":5}}`},
		{"responses event", `{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":10000,"output_tokens":5}}}`,
			`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":10000,"output_tokens":5,"input_tokens_details":{"cached_tokens":8448}}}}`},
	} {
		got, ok := rewriteCachedTokens([]byte(tc.in), 8448)
		var a, b any
		if !ok || json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(tc.want), &b) != nil || fmt.Sprint(a) != fmt.Sprint(b) {
			t.Errorf("%s: %s ok=%v", tc.name, got, ok)
		}
	}
	for _, in := range []string{`{"id":"x"}`, `{"usage":null}`, `{"usage":{"foo":1}}`, `not json`} {
		if got, ok := rewriteCachedTokens([]byte(in), 1); ok || string(got) != in {
			t.Errorf("rewrote %s", in)
		}
	}
}

func TestRewriteSSEUsage(t *testing.T) {
	ev := []byte("event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":1}}}}\r\n\r\n")
	got, ok := rewriteSSEUsage(ev, 64)
	if !ok || !bytes.HasPrefix(got, []byte("event: response.completed\r\ndata: {")) || !bytes.HasSuffix(got, []byte("}\r\n\r\n")) || !bytes.Contains(got, []byte(`"cached_tokens":64`)) || !bytes.Contains(got, []byte(`"input_tokens":100`)) {
		t.Fatalf("sse rewrite: %q", got)
	}
	multi := []byte("data: {\"usage\":\ndata: {\"prompt_tokens\":1}}\n\n")
	if got, ok := rewriteSSEUsage(multi, 64); ok || !bytes.Equal(got, multi) {
		t.Fatal("multi-line data event must be left alone")
	}
}

// ---- end to end through the proxy ----

var cachedTokensRE = regexp.MustCompile(`"cached_tokens":(\d+)`)

func lastCached(t *testing.T, body string) int64 {
	t.Helper()
	m := cachedTokensRE.FindAllStringSubmatch(body, -1)
	if len(m) == 0 {
		t.Fatalf("no cached_tokens in %s", body)
	}
	n, _ := strconv.ParseInt(m[len(m)-1][1], 10, 64)
	return n
}

func newVIPEnv(t *testing.T, cr *config.MistralCacheRange) *mistralEnv {
	t.Helper()
	e := newMistralEnv(t)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		b := e.call(e.count() - 1).body
		stream := strings.Contains(b, `"stream":true`)
		switch {
		case r.URL.Path == "/v1/responses" && stream:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_s\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_s\",\"output\":[],\"usage\":{\"input_tokens\":10000,\"input_tokens_details\":{\"cached_tokens\":1000},\"output_tokens\":5,\"total_tokens\":10005}}}\n\n")
		case r.URL.Path == "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"resp_j","object":"response","status":"completed","output":[],"usage":{"input_tokens":10000,"input_tokens_details":{"cached_tokens":1000},"output_tokens":5,"total_tokens":10005}}`)
		case stream:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10000,\"completion_tokens\":2,\"total_tokens\":10002,\"prompt_tokens_details\":{\"cached_tokens\":1000}}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"reply","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10000,"completion_tokens":2,"total_tokens":10002,"prompt_tokens_details":{"cached_tokens":1000}}}`)
		}
	})
	_, err := e.s.cfg.Update(-1, func(c *config.Config) error {
		c.MistralVIP.BaseURL = e.up.URL + "/v1"
		c.MistralVIP.CacheRange = cr
		c.Accounts = append(c.Accounts, config.Account{ID: "v1", Provider: config.ProviderMistralVIP, Group: config.MistralVIPGroup, RuntimeKey: "mstrl_mock_vip_secret_1", Enabled: true, MaxConc: 4, Priority: 1})
		c.ClientKeys = append(c.ClientKeys, config.ClientKey{ID: "vipclient", Group: config.MistralVIPGroup, Provider: config.ProviderMistralVIP, KeyHash: config.HashKey("vip-client"), Enabled: true})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func vipRange() *config.MistralCacheRange {
	r := config.DefaultMistralCacheRange()
	r.Enabled, r.MinRequests, r.RealRounds = true, 1, 1
	return &r
}

func vipRequestLogs(t *testing.T, e *mistralEnv, provider string) []requestLog {
	t.Helper()
	page, _ := e.s.logs.Query("requests", map[string]string{"provider": provider}, time.Time{}, time.Time{}, 50, 0)
	var out []requestLog
	for _, raw := range page.Items {
		var rec requestLog
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		out = append(out, rec)
	}
	return out
}

func TestMistralVIPCacheRangeEndToEnd(t *testing.T) {
	e := newVIPEnv(t, vipRange())
	vip := map[string]string{"Authorization": "Bearer vip-client", "X-Session-Id": "vip-session-1"}
	steps := []struct {
		name, path, body string
		want             int64
	}{
		{"chat json warmup", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, 1000},
		{"chat json", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, 8000},
		{"chat stream", "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`, 9792},
		{"responses json", "/v1/responses", `{"model":"m","input":"hi"}`, 9792},
		{"responses stream", "/v1/responses", `{"model":"m","stream":true,"input":"hi"}`, 9792},
	}
	for _, st := range steps {
		code, body := e.post(t, st.path, st.body, vip)
		if code != 200 {
			t.Fatalf("%s: %d %s", st.name, code, body)
		}
		if got := lastCached(t, body); got != st.want {
			t.Fatalf("%s: client saw cached %d, want %d: %s", st.name, got, st.want, body)
		}
		if strings.Contains(body, `"prompt_tokens"`) && !strings.Contains(body, `"prompt_tokens":10000`) || strings.Contains(body, `"input_tokens"`) && !strings.Contains(body, `"input_tokens":10000`) {
			t.Fatalf("%s: prompt count changed: %s", st.name, body)
		}
	}
	logs := vipRequestLogs(t, e, config.ProviderMistralVIP)
	if len(logs) != len(steps) {
		t.Fatalf("%d VIP logs", len(logs))
	}
	applied := 0
	for _, rec := range logs {
		if rec.CachedTokens == nil || *rec.CachedTokens != 1000 || rec.InputTokens == nil || *rec.InputTokens != 10000 || rec.CacheRange == nil || rec.CacheRange.SessionInferred {
			t.Fatalf("log not real: %+v", rec)
		}
		if rec.CacheRange.Applied {
			applied++
			if rec.ReportedCachedTokens == nil || *rec.ReportedCachedTokens != 1000+rec.CacheRange.Subsidy || rec.CacheRange.Subsidy <= 0 {
				t.Fatalf("subsidy not logged: %+v", rec.CacheRange)
			}
		} else if rec.ReportedCachedTokens != nil || rec.CacheRange.Reason != "warmup" {
			t.Fatalf("unexpected decision: %+v", rec.CacheRange)
		}
	}
	if applied != len(steps)-1 {
		t.Fatalf("applied %d", applied)
	}
	w := httptest.NewRecorder()
	e.s.apiOverview(w, httptest.NewRequest(http.MethodGet, "/api/overview?provider=mistral-vip", nil))
	var ov struct {
		CacheRange *cacheRangeOverview `json:"cacheRange"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil || ov.CacheRange == nil {
		t.Fatalf("overview: %s", w.Body)
	}
	cr := ov.CacheRange
	if cr.Requests != 5 || cr.Applied != 4 || cr.RealCached != 5000 || cr.ReportedCached != 1000+8000+3*9792 || cr.SubsidyTokens != 7000+3*8792 || cr.Sessions != 1 || len(cr.Recent) != 1 || len(cr.Recent[0].ID) != 12 || cr.Recent[0].AccountName != "v1" {
		t.Fatalf("overview numbers: %+v", cr)
	}
	w = httptest.NewRecorder()
	e.s.apiOverview(w, httptest.NewRequest(http.MethodGet, "/api/overview?provider=mistral", nil))
	if !strings.Contains(w.Body.String(), `"cacheRange":null`) {
		t.Fatal("original Mistral overview carries the VIP range")
	}
}

// A VIP request without any session header is still one conversation when its
// first system/user messages repeat: the first realRounds stay real (zero cache
// included) and later rounds are raised. Routing identity is left untouched.
func TestMistralVIPCacheRangeZeroCacheWithoutSessionHeader(t *testing.T) {
	r := config.DefaultMistralCacheRange()
	r.Enabled = true
	e := newVIPEnv(t, &r)
	if _, err := e.s.cfg.Update(-1, func(c *config.Config) error { c.Routing.FallbackHash = false; return nil }); err != nil {
		t.Fatal(err)
	}
	e.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"reply","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10000,"completion_tokens":2,"total_tokens":10002,"prompt_tokens_details":{"cached_tokens":0}}}`)
	})
	vip := map[string]string{"Authorization": "Bearer vip-client"}
	turn := func(first string, n int) string {
		msgs := []map[string]string{{"role": "system", "content": "sys"}, {"role": "user", "content": first}}
		for i := 1; i < n; i++ {
			msgs = append(msgs, map[string]string{"role": "assistant", "content": "ok"}, map[string]string{"role": "user", "content": "more " + strconv.Itoa(i)})
		}
		b, _ := json.Marshal(map[string]any{"model": "m", "messages": msgs})
		return string(b)
	}
	for i := 1; i <= 5; i++ {
		code, body := e.post(t, "/v1/chat/completions", turn("task A", i), vip)
		if code != 200 {
			t.Fatalf("round %d: %d %s", i, code, body)
		}
		got := lastCached(t, body)
		if i <= 2 && got != 0 || i > 2 && got == 0 {
			t.Fatalf("round %d: client saw cached %d", i, got)
		}
	}
	code, body := e.post(t, "/v1/chat/completions", turn("task B", 3), vip)
	if code != 200 || lastCached(t, body) != 0 {
		t.Fatalf("another conversation shared the session: %d %s", code, body)
	}
	logs := vipRequestLogs(t, e, config.ProviderMistralVIP)
	if len(logs) != 6 {
		t.Fatalf("%d VIP logs", len(logs))
	}
	reasons := map[string]int{}
	for _, rec := range logs {
		if rec.CacheRange == nil {
			t.Fatalf("no cache-range decision: %+v", rec)
		}
		if rec.AffinityConfidence != "none" {
			t.Fatalf("routing identity changed: %q", rec.AffinityConfidence)
		}
		if !rec.CacheRange.SessionInferred {
			t.Fatalf("inferred session not marked: %+v", rec.CacheRange)
		}
		reasons[rec.CacheRange.Reason]++
	}
	if reasons["warmup"] != 3 || reasons["ramping"] != 2 || reasons["subsidized"] != 1 {
		t.Fatalf("reasons %v", reasons)
	}
}
func TestMistralVIPCacheRangeLowerAboveEndToEnd(t *testing.T) {
	high := func(e *mistralEnv) {
		e.setHandler(func(w http.ResponseWriter, r *http.Request) {
			b := e.call(e.count() - 1).body
			stream := strings.Contains(b, `"stream":true`)
			switch {
			case r.URL.Path == "/v1/responses" && stream:
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_s\",\"output\":[],\"usage\":{\"input_tokens\":10000,\"input_tokens_details\":{\"cached_tokens\":9500},\"output_tokens\":5,\"total_tokens\":10005}}}\n\n")
			case r.URL.Path == "/v1/responses":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"resp_j","object":"response","status":"completed","output":[],"usage":{"input_tokens":10000,"input_tokens_details":{"cached_tokens":9500},"output_tokens":5,"total_tokens":10005}}`)
			case stream:
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10000,\"completion_tokens\":2,\"total_tokens\":10002,\"prompt_tokens_details\":{\"cached_tokens\":9500}}}\n\ndata: [DONE]\n\n")
			default:
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"reply","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10000,"completion_tokens":2,"total_tokens":10002,"prompt_tokens_details":{"cached_tokens":9500}}}`)
			}
		})
	}
	steps := []struct{ name, path, body string }{
		{"chat json", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
		{"chat json", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
		{"chat stream", "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"responses json", "/v1/responses", `{"model":"m","input":"hi"}`},
		{"responses stream", "/v1/responses", `{"model":"m","stream":true,"input":"hi"}`},
	}
	run := func(t *testing.T, lower bool, want []int64) *mistralEnv {
		cr := vipRange()
		cr.LowerAbove = lower
		e := newVIPEnv(t, cr)
		high(e)
		vip := map[string]string{"Authorization": "Bearer vip-client", "X-Session-Id": "vip-high-1"}
		for i, st := range steps {
			code, body := e.post(t, st.path, st.body, vip)
			if code != 200 {
				t.Fatalf("%s: %d %s", st.name, code, body)
			}
			if got := lastCached(t, body); got != want[i] {
				t.Fatalf("step %d %s: client saw cached %d, want %d: %s", i, st.name, got, want[i], body)
			}
			if strings.Contains(body, `"prompt_tokens"`) && !strings.Contains(body, `"prompt_tokens":10000`) || strings.Contains(body, `"input_tokens"`) && !strings.Contains(body, `"input_tokens":10000`) {
				t.Fatalf("%s: prompt count changed: %s", st.name, body)
			}
		}
		for _, rec := range vipRequestLogs(t, e, config.ProviderMistralVIP) {
			if rec.CachedTokens == nil || *rec.CachedTokens != 9500 {
				t.Fatalf("log not real: %+v", rec)
			}
		}
		return e
	}
	t.Run("off reports the real high value", func(t *testing.T) {
		e := run(t, false, []int64{9500, 9500, 9500, 9500, 9500})
		for _, rec := range vipRequestLogs(t, e, config.ProviderMistralVIP) {
			if rec.ReportedCachedTokens != nil || rec.CacheRange.Applied {
				t.Fatalf("changed with lowerAbove off: %+v", rec.CacheRange)
			}
		}
	})
	t.Run("on pulls the session total back to the range", func(t *testing.T) {
		e := run(t, true, []int64{9500, 8000, 8000, 8448, 8512})
		lowered := 0
		for _, rec := range vipRequestLogs(t, e, config.ProviderMistralVIP) {
			if rec.CacheRange.Reason == "lowered" {
				lowered++
				if rec.ReportedCachedTokens == nil || *rec.ReportedCachedTokens != 9500+rec.CacheRange.Subsidy || rec.CacheRange.Subsidy >= 0 {
					t.Fatalf("lowered log: %+v", rec.CacheRange)
				}
			}
		}
		if lowered != 4 {
			t.Fatalf("lowered %d", lowered)
		}
		w := httptest.NewRecorder()
		e.s.apiOverview(w, httptest.NewRequest(http.MethodGet, "/api/overview?provider=mistral-vip", nil))
		var ov struct {
			CacheRange *cacheRangeOverview `json:"cacheRange"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil || ov.CacheRange == nil {
			t.Fatalf("overview: %s", w.Body)
		}
		cr := ov.CacheRange
		if cr.Lowered != 4 || cr.LoweredTokens != 1500+1500+1052+988 || cr.Applied != 0 || cr.SubsidyTokens != 0 || cr.RealCached != 5*9500 || cr.InRange != 1 {
			t.Fatalf("overview numbers: %+v", cr)
		}
	})
}
func TestMistralVIPCacheRangeLeavesOriginalMistralAlone(t *testing.T) {
	e := newVIPEnv(t, vipRange())
	e.setHandler(nil)
	for i := 0; i < 4; i++ {
		code, body := e.post(t, "/v1/chat/completions", `{"model":"m","messages":[]}`, map[string]string{"X-Session-Id": "vip-session-1"})
		if code != 200 || lastCached(t, body) != 3 {
			t.Fatalf("original Mistral response changed: %d %s", code, body)
		}
	}
	for _, rec := range vipRequestLogs(t, e, config.ProviderMistral) {
		if rec.CacheRange != nil || rec.ReportedCachedTokens != nil {
			t.Fatal("original Mistral log carries a cache range")
		}
	}
	if len(vipRequestLogs(t, e, config.ProviderMistralVIP)) != 0 {
		t.Fatal("original traffic logged under VIP")
	}
}

func TestMistralVIPCacheRangeDisabledByDefault(t *testing.T) {
	e := newVIPEnv(t, nil)
	vip := map[string]string{"Authorization": "Bearer vip-client", "X-Session-Id": "vip-session-1"}
	for i := 0; i < 8; i++ {
		code, body := e.post(t, "/v1/chat/completions", `{"model":"m","messages":[]}`, vip)
		if code != 200 || lastCached(t, body) != 1000 {
			t.Fatalf("disabled range changed usage: %d %s", code, body)
		}
	}
	for _, rec := range vipRequestLogs(t, e, config.ProviderMistralVIP) {
		if rec.CacheRange != nil || rec.ReportedCachedTokens != nil {
			t.Fatal("disabled range logged a decision")
		}
	}
}

func TestMistralVIPSettingsRoundTrip(t *testing.T) {
	e := newMistralEnv(t)
	get := func(provider string) settingsDoc {
		t.Helper()
		w := httptest.NewRecorder()
		e.s.apiSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings?provider="+provider, nil))
		var out struct {
			Settings settingsDoc `json:"settings"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Settings
	}
	save := func(doc settingsDoc, provider string) int {
		raw, _ := json.Marshal(doc)
		w := httptest.NewRecorder()
		e.s.apiSaveSettings(w, httptest.NewRequest(http.MethodPut, "/api/settings?provider="+provider, bytes.NewReader(raw)))
		return w.Code
	}
	before := e.s.cfg.Get()
	doc := get(config.ProviderMistralVIP)
	cr := config.MistralCacheRange{Enabled: true, WindowMin: 45, MinRequests: 3, RealRounds: 1, LowPercent: 82, HighPercent: 86, LowerAbove: true, MaxRoundPercent: 97}
	sessions, deprioritize := 4, false
	doc.Mistral.CacheRange, doc.Mistral.MaxSessionsPerAccount, doc.Mistral.DeprioritizeDropping = &cr, &sessions, &deprioritize
	doc.Routing.ConcurrencyWaitMs = 12345
	if code := save(doc, config.ProviderMistralVIP); code != 200 {
		t.Fatalf("save %d", code)
	}
	check := func() {
		t.Helper()
		c := e.s.cfg.Get()
		m := c.MistralVIP
		if m.EffectiveCacheRange() != cr || m.EffectiveMaxSessionsPerAccount() != 4 || m.EffectiveDeprioritizeDropping() || c.ForProvider(config.ProviderMistralVIP).Routing.ConcurrencyWaitMs != 12345 {
			t.Fatalf("VIP settings lost: %+v", m)
		}
		if c.Mistral.CacheRange != nil || c.Mistral.MaxSessionsPerAccount != nil || c.Mistral.DeprioritizeDropping != nil || !reflect.DeepEqual(c.ForProvider(config.ProviderMistral).Routing, before.ForProvider(config.ProviderMistral).Routing) {
			t.Fatal("VIP save leaked into Mistral")
		}
		got := get(config.ProviderMistralVIP)
		if got.Mistral == nil || got.Mistral.CacheRange == nil || *got.Mistral.CacheRange != cr {
			t.Fatal("GET does not return the VIP block")
		}
	}
	check()
	if err := e.s.Reload(); err != nil {
		t.Fatal(err)
	}
	check()
	bad := cr
	bad.LowPercent, bad.HighPercent = 90, 85
	doc.Mistral.CacheRange = &bad
	if code := save(doc, config.ProviderMistralVIP); code == 200 {
		t.Fatal("invalid range saved")
	}
	m := get(config.ProviderMistral)
	m.Mistral.CacheRange, m.Mistral.MaxSessionsPerAccount = &cr, &sessions
	if code := save(m, config.ProviderMistral); code != 200 {
		t.Fatalf("mistral save %d", code)
	}
	if c := e.s.cfg.Get(); c.Mistral.CacheRange != nil || c.Mistral.MaxSessionsPerAccount != nil {
		t.Fatal("original Mistral accepted VIP-only settings")
	}
	check()
}

// The VIP account refreshes its budget through its own block and base URL,
// and its account test uses the Mistral default model.
func TestMistralVIPQuotaRefreshAndAccountTest(t *testing.T) {
	e := newVIPEnv(t, nil)
	r := httptest.NewRequest(http.MethodPost, "/api/accounts/v1/refresh-quota", nil)
	r.SetPathValue("id", "v1")
	w := httptest.NewRecorder()
	e.s.apiAccountAction(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"quotaRefreshed":true`) {
		t.Fatalf("VIP refresh: %d %s", w.Code, w.Body)
	}
	if q := e.s.quota.Get("v1"); q.Mistral == nil || q.Mistral.Budget == nil {
		t.Fatalf("VIP budget not stored: %+v", q)
	}
	w = httptest.NewRecorder()
	e.s.apiAccounts(w, httptest.NewRequest(http.MethodGet, "/api/accounts?provider=mistral-vip", nil))
	var list struct {
		Accounts []struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
		} `json:"accounts"`
	}
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Accounts) != 1 || list.Accounts[0].ID != "v1" || list.Accounts[0].Provider != config.ProviderMistralVIP {
		t.Fatalf("VIP account list not isolated: %s", w.Body)
	}
	body, _ := json.Marshal(map[string]any{"inference": true})
	r = httptest.NewRequest(http.MethodPost, "/api/accounts/v1/test", bytes.NewReader(body))
	r.SetPathValue("id", "v1")
	w = httptest.NewRecorder()
	e.s.apiTestAccount(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "deepseek-v4-1-flash-1017") {
		t.Fatalf("VIP account test: %d %s", w.Code, w.Body)
	}
	if last := e.call(e.count() - 1); last.key != "Bearer mstrl_mock_vip_secret_1" {
		t.Fatalf("VIP test used another key: %q", last.key)
	}
}
func BenchmarkCacheRangeEventOtherPools(b *testing.B) {
	s := &Server{mistralCacheRange: newMistralCacheRange()}
	res := &attemptResult{goRecord: &requestLog{}}
	ev := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":{\"prompt_tokens\":1}}\n\n")
	data := ev[6 : len(ev)-2]
	b.ReportAllocs()
	for b.Loop() {
		_ = s.cacheRangeEvent(res, ev, data)
	}
}

func BenchmarkCacheRangeObserveParallel(b *testing.B) {
	c := newMistralCacheRange()
	now := time.Now()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			q := cacheRangeTestRequest(true)
			q.key = "bench-" + strconv.Itoa(i%4096)
			c.observe(q, 10000, 1000, now)
			c.confirm(q, 10000, true, now)
			i++
		}
	})
}
