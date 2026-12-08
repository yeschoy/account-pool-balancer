package server

import (
	"container/list"
	"encoding/json"
	"hash/maphash"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"account-pool-balancer/internal/config"
)

// The VIP pool's per-session cache-rate range. Each session keeps a rolling
// window of {prompt, real cached, reported cached}; once it has enough history
// and its reported window rate is below the range, the final usage of the
// next response reports more cached tokens (never fewer than the real ones,
// never more than highPercent of that response's prompt). Above the range the
// real value is reported, unless lowerAbove asks to pull it back down to
// highPercent. Only the client's copy of cached_tokens changes; logs,
// statistics and quota stay real.
//
// The ledger is memory-only and sharded so concurrent sessions never share a
// lock; each request costs one map lookup and amortized O(1) window pruning.
const (
	cacheRangeShards      = 64
	cacheRangeMaxSessions = 20000
	cacheRangeMaxEvents   = 512
	cacheRangeBlock       = 64
	// A warm cache dropping to (almost) nothing on the same bound account.
	cacheDropPrevRate  = 0.5
	cacheDropNowRate   = 0.1
	cacheDropMinPrompt = 4096
	cacheDropEvents    = 3
)

type cacheRangeEvent struct {
	at                     int64
	prompt, real, reported int64
}

type cacheRangeSession struct {
	key                  string
	el                   *list.Element
	seen                 int
	events               []cacheRangeEvent
	head                 int
	sumP, sumReal, sumRe int64
	lastAt               int64
	lastReal             float64 // -1 until a request with a prompt was seen
	lastAccount          string
	model                string
}

func (s *cacheRangeSession) prune(cutoff int64) {
	for s.head < len(s.events) && s.events[s.head].at < cutoff {
		s.drop()
	}
	if s.head > 32 && s.head*2 > len(s.events) {
		n := copy(s.events, s.events[s.head:])
		s.events, s.head = s.events[:n], 0
	}
}

func (s *cacheRangeSession) drop() {
	e := s.events[s.head]
	s.sumP, s.sumReal, s.sumRe = s.sumP-e.prompt, s.sumReal-e.real, s.sumRe-e.reported
	s.head++
}

func (s *cacheRangeSession) window() int { return len(s.events) - s.head }

type cacheRangeShard struct {
	mu       sync.Mutex
	sessions map[string]*cacheRangeSession
	lru      list.List
}

type cacheRangeMinute struct {
	minute                 int64
	requests, applied      int64
	lowered                int64
	prompt, real, reported int64
	raised, reduced        int64
	subsidyCost            float64
	loweredCost            float64
	currency               string
}

type mistralCacheRange struct {
	seed   maphash.Seed
	shards [cacheRangeShards]cacheRangeShard

	sumMu sync.Mutex
	ring  [1440]cacheRangeMinute

	dropMu    sync.Mutex
	drops     map[string][]int64 // account -> recent drop times (bounded)
	dropView  atomic.Pointer[cacheDropView]
	dropDirty atomic.Bool
}

type cacheDropView struct {
	built time.Time
	set   map[string]bool
}

func newMistralCacheRange() *mistralCacheRange {
	c := &mistralCacheRange{seed: maphash.MakeSeed(), drops: map[string][]int64{}}
	for i := range c.shards {
		c.shards[i].sessions = map[string]*cacheRangeSession{}
	}
	return c
}

func (c *mistralCacheRange) shard(key string) *cacheRangeShard {
	return &c.shards[maphash.String(c.seed, key)%cacheRangeShards]
}

// cacheRangeRequest is one request's private state; nil for every other pool.
type cacheRangeRequest struct {
	key        string
	explicit   bool
	model      string
	settings   config.MistralCacheRange
	trackDrops bool
	// set per attempt before it runs
	account    string
	bindingHit bool
	// set once the final usage was decided
	decided  bool
	real     int64
	reported int64
	log      *cacheRangeLog
}

// cacheRangeLog is the request log's view of the decision.
type cacheRangeLog struct {
	Applied        bool     `json:"applied"`
	Reason         string   `json:"reason"`
	Round          int      `json:"round"`
	WindowRequests int      `json:"windowRequests"`
	RateBefore     *float64 `json:"rateBefore,omitempty"`
	RateAfter      *float64 `json:"rateAfter,omitempty"`
	RealCached     int64    `json:"realCached"`
	ReportedCached int64    `json:"reportedCached"`
	Subsidy        int64    `json:"subsidy"`
	SubsidyCost    *float64 `json:"subsidyCost,omitempty"`
	Currency       string   `json:"currency,omitempty"`
}

func newCacheRangeRequest(cfg *config.Config, provider, model string, ident Identity) *cacheRangeRequest {
	if provider != config.ProviderMistralVIP || ident.Fingerprint == "" {
		return nil
	}
	m := cfg.MistralFor(provider)
	settings, drops := m.EffectiveCacheRange(), m.EffectiveDeprioritizeDropping()
	if !settings.Enabled && !drops {
		return nil
	}
	return &cacheRangeRequest{key: ident.Fingerprint, explicit: ident.Confidence == "explicit", model: model, settings: settings, trackDrops: drops}
}

func floorBlock(n int64) int64 { return n / cacheRangeBlock * cacheRangeBlock }
func ceilBlock(n int64) int64 {
	return (n + cacheRangeBlock - 1) / cacheRangeBlock * cacheRangeBlock
}

// cacheRangeTarget is the pure decision: the cached tokens to report for one
// response. Below the range it raises the value so the window reaches
// lowPercent, capped at highPercent of this prompt and never below the real
// value. Above the range it keeps the real value unless lowerAbove is set;
// then it lowers it so the window returns to highPercent, keeping this
// response within [lowPercent, highPercent] of its prompt and never above the
// real value.
func cacheRangeTarget(sumP, sumRep, prompt, real int64, low, high float64, lowerAbove bool) int64 {
	total := sumP + prompt
	if total <= 0 {
		return real
	}
	window := float64(sumRep + real)
	if lowerAbove && window > high/100*float64(total) {
		want := floorBlock(int64(high/100*float64(total)) - sumRep)
		lo, hi := ceilBlock(int64(math.Ceil(low/100*float64(prompt)))), floorBlock(int64(high/100*float64(prompt)))
		lo = min(lo, hi)
		return min(real, min(max(want, lo), hi))
	}
	if window >= low/100*float64(total) {
		return real
	}
	need := ceilBlock(int64(math.Ceil(low/100*float64(total))) - sumRep)
	ceiling := floorBlock(int64(high / 100 * float64(prompt)))
	return max(min(need, ceiling), real)
}
func rate(cached, prompt int64) *float64 {
	if prompt <= 0 {
		return nil
	}
	r := float64(cached) / float64(prompt)
	return &r
}

// plan decides the value to report without recording it.
func (c *mistralCacheRange) plan(q *cacheRangeRequest, prompt, real int64, now time.Time) (int64, *cacheRangeLog) {
	lg := &cacheRangeLog{RealCached: real, ReportedCached: real}
	st := q.settings
	sh := c.shard(q.key)
	sh.mu.Lock()
	var seen, n int
	var sumP, sumRe int64
	if s := sh.sessions[q.key]; s != nil {
		s.prune(now.Add(-time.Duration(st.WindowMin) * time.Minute).UnixNano())
		seen, n, sumP, sumRe = s.seen, s.window(), s.sumP, s.sumRe
	}
	sh.mu.Unlock()
	lg.Round, lg.WindowRequests = seen+1, n
	lg.RateBefore = rate(sumRe, sumP)
	reported := real
	switch {
	case !st.Enabled:
		lg.Reason = "disabled"
	case !q.explicit && !st.IncludeFallback:
		lg.Reason = "fallback-identity"
	case prompt <= 0:
		lg.Reason = "no-prompt"
	case seen < st.RealRounds:
		lg.Reason = "warmup"
	case n < st.MinRequests:
		lg.Reason = "min-requests"
	default:
		reported = cacheRangeTarget(sumP, sumRe, prompt, real, st.LowPercent, st.HighPercent, st.LowerAbove)
		switch {
		case reported > real:
			lg.Reason, lg.Applied = "subsidized", true
		case reported < real:
			lg.Reason, lg.Applied = "lowered", true
		case float64(sumRe+real) > st.HighPercent/100*float64(sumP+prompt):
			lg.Reason = "above-range"
		default:
			lg.Reason = "in-range"
		}
	}
	lg.ReportedCached, lg.Subsidy = reported, reported-real
	lg.RateAfter = rate(sumRe+reported, sumP+prompt)
	return reported, lg
}

// commit records what the client was actually sent, and the real-cache drop
// signal for the account that served it.
func (c *mistralCacheRange) commit(q *cacheRangeRequest, prompt, real, reported int64, now time.Time) {
	at := now.UnixNano()
	window := time.Duration(max(q.settings.WindowMin, 1)) * time.Minute
	sh := c.shard(q.key)
	sh.mu.Lock()
	s := sh.sessions[q.key]
	if s == nil {
		s = &cacheRangeSession{key: q.key, lastReal: -1}
		s.el = sh.lru.PushFront(s)
		sh.sessions[q.key] = s
		for sh.lru.Len() > cacheRangeMaxSessions/cacheRangeShards {
			old := sh.lru.Back().Value.(*cacheRangeSession)
			sh.lru.Remove(old.el)
			delete(sh.sessions, old.key)
		}
	} else {
		sh.lru.MoveToFront(s.el)
	}
	s.prune(now.Add(-window).UnixNano())
	if s.window() >= cacheRangeMaxEvents {
		s.drop()
	}
	s.events = append(s.events, cacheRangeEvent{at: at, prompt: prompt, real: real, reported: reported})
	s.sumP, s.sumReal, s.sumRe = s.sumP+prompt, s.sumReal+real, s.sumRe+reported
	s.seen++
	dropped := false
	if prompt > 0 {
		now := float64(real) / float64(prompt)
		dropped = q.trackDrops && q.bindingHit && q.account != "" && s.lastAccount == q.account &&
			s.lastReal >= cacheDropPrevRate && now < cacheDropNowRate && prompt >= cacheDropMinPrompt
		s.lastReal = now
	}
	s.lastAt, s.lastAccount, s.model = at, q.account, q.model
	sh.mu.Unlock()
	if dropped {
		c.recordDrop(q.account, at)
	}
}

// observe runs once per request on the final usage. It returns the value to
// send; the caller reports back through confirm whether it could.
func (c *mistralCacheRange) observe(q *cacheRangeRequest, prompt, real int64, now time.Time) int64 {
	if q.decided {
		if q.reported < q.real {
			return min(q.reported, real)
		}
		return max(q.reported, real)
	}
	reported, lg := c.plan(q, prompt, real, now)
	q.decided, q.real, q.reported, q.log = true, real, reported, lg
	return reported
}

// confirm commits the decision; sent=false (the usage could not be rewritten)
// records the real value instead, so the window never counts a subsidy the
// client did not receive.
func (c *mistralCacheRange) confirm(q *cacheRangeRequest, prompt int64, sent bool, now time.Time) {
	if !sent && q.reported != q.real {
		q.reported = q.real
		q.log.Applied, q.log.Reason, q.log.ReportedCached, q.log.Subsidy = false, "rewrite-failed", q.real, 0
	}
	c.commit(q, prompt, q.real, q.reported, now)
}

func (c *mistralCacheRange) recordDrop(account string, at int64) {
	c.dropMu.Lock()
	ts := append(c.drops[account], at)
	if len(ts) > 8 {
		ts = ts[len(ts)-8:]
	}
	c.drops[account] = ts
	c.dropMu.Unlock()
	c.dropDirty.Store(true)
}

// deprioritized is the shared, read-only set of accounts that dropped a warm
// cache at least cacheDropEvents times within window. It is rebuilt at most
// every few seconds, so the hot path only loads a pointer.
func (c *mistralCacheRange) deprioritized(window time.Duration, now time.Time) map[string]bool {
	v := c.dropView.Load()
	if v != nil && !c.dropDirty.Load() && now.Sub(v.built) < 10*time.Second {
		return v.set
	}
	if !c.dropMu.TryLock() {
		if v != nil {
			return v.set
		}
		return nil
	}
	defer c.dropMu.Unlock()
	c.dropDirty.Store(false)
	cutoff := now.Add(-window).UnixNano()
	set := map[string]bool{}
	for id, ts := range c.drops {
		n := 0
		for _, t := range ts {
			if t >= cutoff {
				n++
			}
		}
		if n == 0 {
			delete(c.drops, id)
		} else if n >= cacheDropEvents {
			set[id] = true
		}
	}
	c.dropView.Store(&cacheDropView{built: now, set: set})
	return set
}

// record adds a finished request to the rolling summary.
func (c *mistralCacheRange) record(lg *cacheRangeLog, prompt int64, now time.Time) {
	minute := now.Unix() / 60
	c.sumMu.Lock()
	b := &c.ring[minute%int64(len(c.ring))]
	if b.minute != minute {
		*b = cacheRangeMinute{minute: minute}
	}
	b.requests++
	b.prompt += prompt
	b.real += lg.RealCached
	b.reported += lg.ReportedCached
	switch {
	case lg.Subsidy > 0:
		b.applied++
		b.raised += lg.Subsidy
	case lg.Subsidy < 0:
		b.lowered++
		b.reduced -= lg.Subsidy
	}
	if lg.SubsidyCost != nil {
		if *lg.SubsidyCost >= 0 {
			b.subsidyCost += *lg.SubsidyCost
		} else {
			b.loweredCost -= *lg.SubsidyCost
		}
		b.currency = lg.Currency
	}
	c.sumMu.Unlock()
}

type cacheRangeSessionView struct {
	ID           string   `json:"id"` // a short prefix of the session HMAC, never the raw id
	Model        string   `json:"model,omitempty"`
	Account      string   `json:"account,omitempty"`
	AccountName  string   `json:"accountName,omitempty"`
	Requests     int      `json:"requests"`
	Rounds       int      `json:"rounds"`
	RealRate     *float64 `json:"realRate"`
	ReportedRate *float64 `json:"reportedRate"`
	LastAt       string   `json:"lastAt"`
	// SubsidyTokens is the net reported-minus-real; negative when lowered.
	SubsidyTokens  int64 `json:"subsidyTokens"`
	PromptTokens   int64 `json:"promptTokens"`
	ReportedTokens int64 `json:"reportedTokens"`
}

type cacheRangeOverview struct {
	Settings       config.MistralCacheRange `json:"settings"`
	WindowMin      int                      `json:"windowMin"`
	Requests       int64                    `json:"requests"`
	Applied        int64                    `json:"applied"`
	PromptTokens   int64                    `json:"promptTokens"`
	RealCached     int64                    `json:"realCached"`
	ReportedCached int64                    `json:"reportedCached"`
	RealRate       *float64                 `json:"realRate"`
	ReportedRate   *float64                 `json:"reportedRate"`
	SubsidyTokens  int64                    `json:"subsidyTokens"`
	SubsidyCost    float64                  `json:"subsidyCost"`
	Lowered        int64                    `json:"lowered"`
	LoweredTokens  int64                    `json:"loweredTokens"`
	LoweredCost    float64                  `json:"loweredCost"`
	Currency       string                   `json:"currency,omitempty"`
	Sessions       int                      `json:"sessions"`
	InRange        int                      `json:"sessionsInRange"`
	Below          int                      `json:"sessionsBelow"`
	Above          int                      `json:"sessionsAbove"`
	Deprioritized  []string                 `json:"deprioritizedAccounts"`
	// DeprioritizedNames is filled by the admin API, parallel to Deprioritized.
	DeprioritizedNames []string                `json:"deprioritizedNames,omitempty"`
	Recent             []cacheRangeSessionView `json:"recentSessions"`
}

// overview summarizes the last window for the console. It walks every shard,
// so it is for the admin API only.
func (c *mistralCacheRange) overview(settings config.MistralCacheRange, now time.Time) *cacheRangeOverview {
	window := time.Duration(max(settings.WindowMin, 1)) * time.Minute
	out := &cacheRangeOverview{Settings: settings, WindowMin: settings.WindowMin, Deprioritized: []string{}, Recent: []cacheRangeSessionView{}}
	from := now.Add(-window).Unix() / 60
	c.sumMu.Lock()
	for _, b := range c.ring {
		if b.minute > from && b.minute <= now.Unix()/60 {
			out.Requests += b.requests
			out.Applied += b.applied
			out.Lowered += b.lowered
			out.PromptTokens += b.prompt
			out.RealCached += b.real
			out.ReportedCached += b.reported
			out.SubsidyTokens += b.raised
			out.LoweredTokens += b.reduced
			out.SubsidyCost += b.subsidyCost
			out.LoweredCost += b.loweredCost
			if b.currency != "" {
				out.Currency = b.currency
			}
		}
	}
	c.sumMu.Unlock()
	out.RealRate, out.ReportedRate = rate(out.RealCached, out.PromptTokens), rate(out.ReportedCached, out.PromptTokens)
	cutoff := now.Add(-window).UnixNano()
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for el := sh.lru.Front(); el != nil; el = el.Next() {
			s := el.Value.(*cacheRangeSession)
			if s.lastAt < cutoff {
				break // LRU order: everything behind is older
			}
			s.prune(cutoff)
			out.Sessions++
			if r := rate(s.sumRe, s.sumP); r != nil {
				switch {
				case *r*100 < settings.LowPercent:
					out.Below++
				case *r*100 <= settings.HighPercent:
					out.InRange++
				default:
					out.Above++
				}
			}
			id := s.key
			if len(id) > 12 {
				id = id[:12]
			}
			out.Recent = append(out.Recent, cacheRangeSessionView{ID: id, Model: s.model, Account: s.lastAccount, Requests: s.window(), Rounds: s.seen,
				RealRate: rate(s.sumReal, s.sumP), ReportedRate: rate(s.sumRe, s.sumP), LastAt: time.Unix(0, s.lastAt).UTC().Format(time.RFC3339),
				SubsidyTokens: s.sumRe - s.sumReal, PromptTokens: s.sumP, ReportedTokens: s.sumRe})
		}
		sh.mu.Unlock()
	}
	sort.Slice(out.Recent, func(i, j int) bool { return out.Recent[i].LastAt > out.Recent[j].LastAt })
	if len(out.Recent) > 50 {
		out.Recent = out.Recent[:50]
	}
	for id := range c.deprioritized(window, now) {
		out.Deprioritized = append(out.Deprioritized, id)
	}
	sort.Strings(out.Deprioritized)
	return out
}

// rewriteCachedTokens splices the reported cached_tokens into one usage
// object (Chat usage, Responses usage, or a Responses event's response.usage)
// without re-encoding anything else. data must already be valid JSON.
func rewriteCachedTokens(data []byte, reported int64) ([]byte, bool) {
	root := scanMistralObject(data)
	if root == nil {
		return data, false
	}
	holder, usageRaw := root, root.get("usage")
	var parent *mistralWireObject
	if !isJSONObject(usageRaw) {
		resp := root.get("response")
		if !isJSONObject(resp) {
			return data, false
		}
		parent = scanMistralObject(resp)
		if parent == nil {
			return data, false
		}
		holder, usageRaw = parent, parent.get("usage")
		if !isJSONObject(usageRaw) {
			return data, false
		}
	}
	usage := scanMistralObject(usageRaw)
	detailsKey := ""
	switch {
	case usage.get("prompt_tokens") != nil:
		detailsKey = "prompt_tokens_details"
	case usage.get("input_tokens") != nil:
		detailsKey = "input_tokens_details"
	default:
		return data, false
	}
	value := []byte(strconv.FormatInt(reported, 10))
	if details := usage.get(detailsKey); isJSONObject(details) {
		d := scanMistralObject(details)
		d.set("cached_tokens", value)
		usage.set(detailsKey, d.render())
	} else {
		usage.set(detailsKey, append(append([]byte(`{"cached_tokens":`), value...), '}'))
	}
	holder.set("usage", usage.render())
	if parent != nil {
		root.set("response", parent.render())
	}
	return root.render(), true
}

func isJSONObject(v []byte) bool {
	for _, b := range v {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		}
		return false
	}
	return false
}

// rewriteSSEUsage splices into the single data line of one SSE event; an event
// with several data lines is left alone (reported as not rewritten).
func rewriteSSEUsage(ev []byte, reported int64) ([]byte, bool) {
	start, end := -1, -1
	for i := 0; i < len(ev); {
		j := i
		for j < len(ev) && ev[j] != '\n' {
			j++
		}
		lineEnd := j
		if lineEnd > i && ev[lineEnd-1] == '\r' {
			lineEnd--
		}
		if lineEnd-i >= 5 && string(ev[i:i+5]) == "data:" {
			if start >= 0 {
				return ev, false
			}
			start = i + 5
			if start < lineEnd && ev[start] == ' ' {
				start++
			}
			end = lineEnd
		}
		i = j + 1
	}
	if start < 0 || !json.Valid(ev[start:end]) {
		return ev, false
	}
	data, ok := rewriteCachedTokens(ev[start:end], reported)
	if !ok {
		return ev, false
	}
	out := make([]byte, 0, len(ev)+len(data)-(end-start))
	out = append(out, ev[:start]...)
	out = append(out, data...)
	return append(out, ev[end:]...), true
}

// applyCacheRange decides the final usage once per request and returns the
// payload to send. sse selects the single-data-line event splice.
func (s *Server) applyCacheRange(q *cacheRangeRequest, u usage, payload []byte, sse bool) []byte {
	// A frame without a prompt count (or a zero placeholder) is not the final
	// usage; deciding on it would freeze the request at "no-prompt".
	if q == nil || u.in == nil || *u.in <= 0 {
		return payload
	}
	prompt, real := *u.in, int64(0)
	if u.cached != nil {
		real = *u.cached
	}
	now := time.Now()
	first := !q.decided
	reported := s.mistralCacheRange.observe(q, prompt, real, now)
	out, ok := payload, true
	if reported != real {
		if sse {
			out, ok = rewriteSSEUsage(payload, reported)
		} else {
			out, ok = rewriteCachedTokens(payload, reported)
		}
	}
	if first {
		s.mistralCacheRange.confirm(q, prompt, ok, now)
	}
	if !ok {
		return payload
	}
	return out
}

// cacheRangeEvent applies the range to a stream event carrying final usage.
// Every other event (and every other pool) returns after a nil check.
func (s *Server) cacheRangeEvent(res *attemptResult, ev, data []byte) []byte {
	if res.goRecord == nil || res.goRecord.cacheRange == nil || !hasUsage(data) {
		return ev
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return ev
	}
	// Responses streams carry the authoritative usage only on their terminal
	// event; earlier snapshots must not decide the request.
	if t, _ := m["type"].(string); strings.HasPrefix(t, "response.") && t != "response.completed" && t != "response.incomplete" {
		return ev
	}
	u := res.usage
	scanUsage(m, &u)
	return s.applyCacheRange(res.goRecord.cacheRange, u, ev, true)
}
