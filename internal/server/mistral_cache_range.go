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

// The VIP pool's per-session cache-rate range. The target is the whole
// session's total rate, sum(reported cached) / sum(prompt), not a per-round
// average. The first realRounds responses are always real; from the next one
// each response's own rate climbs a step at a time from the previous round to
// lowPercent by round minRequests (the "target round"), and from then on the
// session total is pulled into the range as fast as the round cap allows and
// held there. A response never reports fewer cached tokens
// than it really had when raising, nor more than maxRoundPercent of its prompt. Above the range
// the real value stands unless lowerAbove asks to pull the total back down to
// highPercent the same gradual way. Sessions inferred from the messages count
// the same as explicit ones. A session idle for windowMin minutes
// starts over. Only the client's copy of cached_tokens changes; logs,
// statistics and quota stay real.
//
// The ledger is memory-only and sharded so concurrent sessions never share a
// lock; each session is a few running sums, so every request is O(1).
const (
	cacheRangeShards      = 64
	cacheRangeMaxSessions = 20000
	cacheRangeBlock       = 64
	// A warm cache dropping to (almost) nothing on the same bound account.
	cacheDropPrevRate  = 0.5
	cacheDropNowRate   = 0.1
	cacheDropMinPrompt = 4096
	cacheDropEvents    = 3
)

type cacheRangeSession struct {
	key                  string
	el                   *list.Element
	seen                 int
	sumP, sumReal, sumRe int64
	lastAt               int64
	lastReal             float64 // -1 until a request with a prompt was seen
	lastRep              float64 // reported rate of the last round with a prompt
	lastAccount          string
	model                string
}

// live reports whether the session is still the same conversation at cutoff
// (its last response is newer than the idle limit).
func (s *cacheRangeSession) live(cutoff int64) bool { return s != nil && s.lastAt >= cutoff }

func (s *cacheRangeSession) restart() {
	s.seen, s.sumP, s.sumReal, s.sumRe, s.lastReal, s.lastRep, s.lastAccount = 0, 0, 0, 0, -1, 0, ""
}

func cacheRangeIdle(st config.MistralCacheRange) time.Duration {
	return time.Duration(max(st.WindowMin, 1)) * time.Minute
}

// cacheRangeTargetRound is the round by which the session total must be in
// range; it is never earlier than the first round after the real ones.
func cacheRangeTargetRound(st config.MistralCacheRange) int {
	return max(st.MinRequests, st.RealRounds+1)
}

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
	model      string
	settings   config.MistralCacheRange
	trackDrops bool
	inferred   bool // session keyed by the first messages, no session id sent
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
	TargetRound    int      `json:"targetRound"`
	RateBefore     *float64 `json:"rateBefore,omitempty"`
	RateAfter      *float64 `json:"rateAfter,omitempty"`
	RealCached     int64    `json:"realCached"`
	ReportedCached int64    `json:"reportedCached"`
	Subsidy        int64    `json:"subsidy"`
	SubsidyCost    *float64 `json:"subsidyCost,omitempty"`
	Currency       string   `json:"currency,omitempty"`
	// SessionInferred: the client sent no session id; the session was keyed
	// by its first system/user messages.
	SessionInferred bool `json:"sessionInferred,omitempty"`
}

// newCacheRangeRequest is nil for every other pool and when both the range
// and drop tracking are off. Without a session header or body id the session
// falls back to the first system/user messages, so a header-less client still
// has rounds; routing keeps its own identity.
func (s *Server) newCacheRangeRequest(cfg *config.Config, provider, model, scope string, ident Identity, body map[string]any) *cacheRangeRequest {
	if provider != config.ProviderMistralVIP {
		return nil
	}
	m := cfg.MistralFor(provider)
	settings, drops := m.EffectiveCacheRange(), m.EffectiveDeprioritizeDropping()
	if !settings.Enabled && !drops {
		return nil
	}
	key, inferred := ident.Fingerprint, false
	if key == "" {
		// Drop tracking needs a bound account, which a header-less request
		// never has, so only the range itself pays for the message hash.
		if !settings.Enabled {
			return nil
		}
		stable := stableConversationFull(routingHistory(body))
		if stable == "" {
			return nil
		}
		key, inferred = s.fingerprint(scope, "messages", stable), true
	}
	return &cacheRangeRequest{key: key, model: model, settings: settings, trackDrops: drops, inferred: inferred}
}

func floorBlock(n int64) int64 { return n / cacheRangeBlock * cacheRangeBlock }
func ceilBlock(n int64) int64 {
	return (n + cacheRangeBlock - 1) / cacheRangeBlock * cacheRangeBlock
}

// cacheRangeTarget is the pure decision: the cached tokens to report for one
// response, given the session totals before it. remaining counts the rounds
// left until the target round, this one included (1 at or after it). The
// rounds left are assumed to look like this one, and the change needed to put
// the session total on the range bound after all of them is spread evenly, so
// the total climbs a step per round and lands in range on the target round
// whenever a response can carry it. Raising never goes below the real value,
// above roundCap percent of this prompt, or past the session's high bound. Lowering (lowerAbove
// only) never goes above the real value, below lowPercent of this prompt, or
// below the session's low bound.
func cacheRangeTarget(sumP, sumRep, prompt, real int64, low, high, roundCap float64, lowerAbove bool, remaining int) int64 {
	total := sumP + prompt
	if total <= 0 || prompt <= 0 {
		return real
	}
	steps := int64(max(remaining, 1))
	cur := sumRep + real
	lowGoal := int64(math.Ceil(low / 100 * float64(total)))
	highGoal := int64(high / 100 * float64(total))
	projP, projRep := float64(sumP+steps*prompt), float64(sumRep+steps*real)
	switch {
	case cur < lowGoal:
		need := int64(math.Ceil((low/100*projP - projRep) / float64(steps)))
		want := ceilBlock(real + max(need, 0))
		want = min(want, floorBlock(highGoal-sumRep), floorBlock(int64(roundCap/100*float64(prompt))))
		return max(want, real)
	case lowerAbove && cur > highGoal:
		cut := int64(math.Ceil((projRep - high/100*projP) / float64(steps)))
		want := floorBlock(real - max(cut, 0))
		floor := max(ceilBlock(lowGoal-sumRep), ceilBlock(int64(math.Ceil(low/100*float64(prompt)))), 0)
		return min(max(want, floor), real)
	}
	return real
}

// cacheRangeRamp is the per-round climb up to the target round: each response
// reports a rate a share of the way from the previous round's reported rate
// to low, landing on low at the target round, so the client sees the cache
// warm up gradually instead of jumping to the cap. The session total is not
// required to be in range yet; rounds after the target close the gap through
// cacheRangeTarget. Never below real, above roundCap of this prompt, or past
// the session's high bound.
func cacheRangeRamp(sumP, sumRep, prompt, real int64, prevRate, low, high, roundCap float64, remaining int) int64 {
	if prompt <= 0 {
		return real
	}
	prevRate = min(max(prevRate, 0), low/100)
	r := prevRate + (low/100-prevRate)/float64(max(remaining, 1))
	want := ceilBlock(int64(math.Ceil(r * float64(prompt))))
	highGoal := int64(high / 100 * float64(sumP+prompt))
	want = min(want, floorBlock(highGoal-sumRep), floorBlock(int64(roundCap/100*float64(prompt))))
	return max(want, real)
}

func rate(cached, prompt int64) *float64 {
	if prompt <= 0 {
		return nil
	}
	r := float64(cached) / float64(prompt)
	return &r
}

func (c *mistralCacheRange) planState(q *cacheRangeRequest, seen int, sumP, sumRe, prompt, real int64, prevRate float64) (int64, *cacheRangeLog) {
	lg := &cacheRangeLog{RealCached: real, ReportedCached: real, SessionInferred: q.inferred}
	st := q.settings
	target := cacheRangeTargetRound(st)
	lg.Round, lg.TargetRound = seen+1, target
	lg.RateBefore = rate(sumRe, sumP)
	reported := real
	switch {
	case !st.Enabled:
		lg.Reason = "disabled"
	case prompt <= 0:
		lg.Reason = "no-prompt"
	case seen < st.RealRounds:
		lg.Reason = "warmup"
	default:
		lowerNow := st.LowerAbove && float64(sumRe+real) > st.HighPercent/100*float64(sumP+prompt)
		if seen+1 <= target && !lowerNow {
			reported = cacheRangeRamp(sumP, sumRe, prompt, real, prevRate, st.LowPercent, st.HighPercent, st.RoundCap(), target-seen)
		} else {
			reported = cacheRangeTarget(sumP, sumRe, prompt, real, st.LowPercent, st.HighPercent, st.RoundCap(), st.LowerAbove, target-seen)
		}
		switch {
		case reported > real && seen+1 < target:
			lg.Reason, lg.Applied = "ramping", true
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

// plan decides the value to report without recording it.
func (c *mistralCacheRange) plan(q *cacheRangeRequest, prompt, real int64, now time.Time) (int64, *cacheRangeLog) {
	sh := c.shard(q.key)
	sh.mu.Lock()
	var seen int
	var sumP, sumRe int64
	var prevRate float64
	if s := sh.sessions[q.key]; s.live(now.Add(-cacheRangeIdle(q.settings)).UnixNano()) {
		seen, sumP, sumRe, prevRate = s.seen, s.sumP, s.sumRe, s.lastRep
	}
	sh.mu.Unlock()
	return c.planState(q, seen, sumP, sumRe, prompt, real, prevRate)
}

func (c *mistralCacheRange) commitLocked(sh *cacheRangeShard, q *cacheRangeRequest, prompt, real, reported int64, now time.Time) bool {
	at := now.UnixNano()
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
		if !s.live(now.Add(-cacheRangeIdle(q.settings)).UnixNano()) {
			s.restart()
		}
	}
	s.sumP, s.sumReal, s.sumRe = s.sumP+prompt, s.sumReal+real, s.sumRe+reported
	s.seen++
	dropped := false
	if prompt > 0 {
		nowRate := float64(real) / float64(prompt)
		dropped = q.trackDrops && q.bindingHit && q.account != "" && s.lastAccount == q.account &&
			s.lastReal >= cacheDropPrevRate && nowRate < cacheDropNowRate && prompt >= cacheDropMinPrompt
		s.lastReal, s.lastRep = nowRate, float64(reported)/float64(prompt)
	}
	s.lastAt, s.lastAccount, s.model = at, q.account, q.model
	return dropped
}

// commit records what the client was actually sent, and the real-cache drop
// signal for the account that served it.
func (c *mistralCacheRange) commit(q *cacheRangeRequest, prompt, real, reported int64, now time.Time) {
	sh := c.shard(q.key)
	sh.mu.Lock()
	dropped := c.commitLocked(sh, q, prompt, real, reported, now)
	sh.mu.Unlock()
	if dropped {
		c.recordDrop(q.account, now.UnixNano())
	}
}

// observeAndCommitIfUnchanged collapses plan + commit into a single shard lock
// when the decision requires no payload rewrite.
func (c *mistralCacheRange) observeAndCommitIfUnchanged(q *cacheRangeRequest, prompt, real int64, now time.Time) (int64, bool) {
	if q.decided {
		if q.reported < q.real {
			return min(q.reported, real), true
		}
		return max(q.reported, real), true
	}
	sh := c.shard(q.key)
	sh.mu.Lock()
	var seen int
	var sumP, sumRe int64
	var prevRate float64
	if s := sh.sessions[q.key]; s.live(now.Add(-cacheRangeIdle(q.settings)).UnixNano()) {
		seen, sumP, sumRe, prevRate = s.seen, s.sumP, s.sumRe, s.lastRep
	}
	reported, lg := c.planState(q, seen, sumP, sumRe, prompt, real, prevRate)
	q.decided, q.real, q.reported, q.log = true, real, reported, lg
	if reported != real {
		sh.mu.Unlock()
		return reported, false
	}
	dropped := c.commitLocked(sh, q, prompt, real, reported, now)
	sh.mu.Unlock()
	if dropped {
		c.recordDrop(q.account, now.UnixNano())
	}
	return reported, true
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
// records the real value instead, so the session never counts a subsidy the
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
	type recentCandidate struct {
		key     string
		model   string
		account string
		seen    int
		sumP    int64
		sumReal int64
		sumRe   int64
		lastAt  int64
	}
	var candidates []recentCandidate
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		kept := 0
		for el := sh.lru.Front(); el != nil; el = el.Next() {
			s := el.Value.(*cacheRangeSession)
			if s.lastAt < cutoff {
				break // LRU order: everything behind is older
			}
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
			if kept < 50 {
				kept++
				candidates = append(candidates, recentCandidate{
					key: s.key, model: s.model, account: s.lastAccount, seen: s.seen,
					sumP: s.sumP, sumReal: s.sumReal, sumRe: s.sumRe, lastAt: s.lastAt,
				})
			}
		}
		sh.mu.Unlock()
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].lastAt > candidates[j].lastAt })
	if len(candidates) > 50 {
		candidates = candidates[:50]
	}
	out.Recent = make([]cacheRangeSessionView, len(candidates))
	for i, s := range candidates {
		id := s.key
		if len(id) > 12 {
			id = id[:12]
		}
		out.Recent[i] = cacheRangeSessionView{
			ID: id, Model: s.model, Account: s.account, Requests: s.seen, Rounds: s.seen,
			RealRate: rate(s.sumReal, s.sumP), ReportedRate: rate(s.sumRe, s.sumP),
			LastAt:        time.Unix(0, s.lastAt).UTC().Format(time.RFC3339),
			SubsidyTokens: s.sumRe - s.sumReal, PromptTokens: s.sumP, ReportedTokens: s.sumRe,
		}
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
	reported, committed := s.mistralCacheRange.observeAndCommitIfUnchanged(q, prompt, real, now)
	if committed && reported == real {
		return payload
	}
	out, ok := payload, true
	if reported != real {
		if sse {
			out, ok = rewriteSSEUsage(payload, reported)
		} else {
			out, ok = rewriteCachedTokens(payload, reported)
		}
	}
	if !committed {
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
	out, _ := s.cacheRangeEventParsed(res, ev, data)
	return out
}

func (s *Server) cacheRangeEventParsed(res *attemptResult, ev, data []byte) ([]byte, map[string]any) {
	if res.goRecord == nil || res.goRecord.cacheRange == nil || !hasUsage(data) {
		return ev, nil
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return ev, nil
	}
	// Responses streams carry the authoritative usage only on their terminal
	// event; earlier snapshots must not decide the request.
	if t, _ := m["type"].(string); strings.HasPrefix(t, "response.") && t != "response.completed" && t != "response.incomplete" {
		return ev, m
	}
	u := res.usage
	scanUsage(m, &u)
	return s.applyCacheRange(res.goRecord.cacheRange, u, ev, true), m
}
