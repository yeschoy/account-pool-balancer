package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/pool"
	"account-pool-balancer/internal/quota"
)

const (
	tcmaasSessionMaxEntries = 8192
	tcmaasSessionGenTTL     = 2 * time.Hour
)

type tcmaasSessionGen struct {
	gen       int
	expiresAt time.Time
}

// tcmaasSessionTracker remembers X-Session-ID generations rotated after
// TokenHub returns HTTP 410 / 410001 (CodeSessionExpired: the backend
// inference instance pinned by X-Session-ID went offline). Storing only HMAC
// keys keeps raw session identifiers out of long-lived server state.
type tcmaasSessionTracker struct {
	mu       sync.Mutex
	entries  map[string]tcmaasSessionGen
	rebuilds atomic.Int64
}

func (t *tcmaasSessionTracker) effective(trackKey, baseSession string, now time.Time) string {
	if trackKey == "" || baseSession == "" {
		return baseSession
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return baseSession
	}
	ent, ok := t.entries[trackKey]
	if !ok || ent.gen <= 0 {
		return baseSession
	}
	if !now.Before(ent.expiresAt) {
		delete(t.entries, trackKey)
		return baseSession
	}
	ent.expiresAt = now.Add(tcmaasSessionGenTTL)
	t.entries[trackKey] = ent
	return tcmaasSessionWithGen(baseSession, ent.gen)
}

func (t *tcmaasSessionTracker) rotate(trackKey, baseSession string, now time.Time) (string, int) {
	if trackKey == "" || baseSession == "" {
		return baseSession, 0
	}
	t.mu.Lock()
	if t.entries == nil {
		t.entries = make(map[string]tcmaasSessionGen, 64)
	}
	gen := 1
	if prev, ok := t.entries[trackKey]; ok && now.Before(prev.expiresAt) {
		gen = prev.gen + 1
	}
	if len(t.entries) >= tcmaasSessionMaxEntries {
		for k, v := range t.entries {
			if !now.Before(v.expiresAt) {
				delete(t.entries, k)
			}
		}
		if len(t.entries) >= tcmaasSessionMaxEntries {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range t.entries {
				if oldestKey == "" || v.expiresAt.Before(oldestAt) {
					oldestKey, oldestAt = k, v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(t.entries, oldestKey)
			}
		}
	}
	t.entries[trackKey] = tcmaasSessionGen{gen: gen, expiresAt: now.Add(tcmaasSessionGenTTL)}
	t.mu.Unlock()
	t.rebuilds.Add(1)
	return tcmaasSessionWithGen(baseSession, gen), gen
}

func (t *tcmaasSessionTracker) rebuildCount() int64 {
	return t.rebuilds.Load()
}

func tcmaasSessionWithGen(base string, gen int) string {
	if gen <= 0 {
		return base
	}
	suffix := "-g" + strconv.Itoa(gen)
	if len(base)+len(suffix) > 512 {
		base = clip(base, 512-len(suffix))
	}
	return base + suffix
}

func isTencentCloudSessionExpired(res *attemptResult) bool {
	if res == nil || res.status != http.StatusGone {
		return false
	}
	if len(res.body) == 0 {
		return true
	}
	lower := strings.ToLower(string(res.body))
	return strings.Contains(lower, "410001") ||
		strings.Contains(lower, "session expired") ||
		strings.Contains(lower, "codesessionexpired") ||
		strings.Contains(lower, "已下线")
}

type tencentCloudMaaSOverview struct {
	QuotaState           string              `json:"quotaState"`
	QuotaReason          string              `json:"quotaReason"`
	CatalogFresh         int                 `json:"catalogFresh"`
	CatalogUnknown       int                 `json:"catalogUnknown"`
	Bindings             pool.BindingSummary `json:"bindings"`
	InjectPromptCacheKey bool                `json:"injectPromptCacheKey"`
	InjectSessionHeader  bool                `json:"injectSessionHeader"`
	SessionRebuilds      int64               `json:"sessionRebuilds"`
}

func (s *Server) tencentCloudMaaSOverviewFor(cfg *config.Config, views []accountView) *tencentCloudMaaSOverview {
	out := &tencentCloudMaaSOverview{
		QuotaState:           quota.TencentCloudMaaSQuotaNotConnected,
		QuotaReason:          quota.TencentCloudMaaSQuotaReason,
		InjectPromptCacheKey: cfg.TencentCloudMaaS.EffectiveInjectPromptCacheKey(),
		InjectSessionHeader:  cfg.TencentCloudMaaS.EffectiveInjectSessionHeader(),
		SessionRebuilds:      s.tcmaasSessions.rebuildCount(),
	}
	ids := map[string]bool{}
	for _, v := range views {
		if v.Provider != config.ProviderTencentCloudMaaS {
			continue
		}
		ids[v.ID] = true
		if v.TencentCloudMaaS != nil && v.TencentCloudMaaS.CatalogFresh {
			out.CatalogFresh++
		} else {
			out.CatalogUnknown++
		}
	}
	if len(ids) > 0 {
		out.Bindings = s.pool.BindingSummaryFor(ids)
	}
	return out
}

const tcmaasTransportPrefix = "\x00tcmaas:"

func (s *Server) tcmaasHTTPClient(cfg *config.Config, proxy string) *http.Client {
	key := tcmaasTransportPrefix + "unbounded:" + proxy
	return &http.Client{
		Transport:     s.tcmaasTransport(proxy, key),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s *Server) tcmaasTransport(proxyURL, key string) *http.Transport {
	if t, ok := s.transports.Load(key); ok {
		return t.(*http.Transport)
	}
	s.tmu.Lock()
	defer s.tmu.Unlock()
	if t, ok := s.transports.Load(key); ok {
		return t.(*http.Transport)
	}
	t := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          2048,
		MaxIdleConnsPerHost:   512,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		ReadBufferSize:        64 << 10,
		WriteBufferSize:       64 << 10,
	}
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			t.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("invalid proxy URL") }
		} else {
			t.Proxy = http.ProxyURL(u)
		}
	}
	s.transports.Store(key, t)
	return t
}

// tencentCloudMaaSCachePlan holds the resolved session identity, secondary
// cache affinity key, and the prompt_cache_key / X-Session-ID values to send
// upstream to Tencent Cloud TokenHub for maximum Prompt Cache hit rate
// (product/1300/85047).
type tencentCloudMaaSCachePlan struct {
	ident           Identity
	cacheAffinity   string
	cacheHintSource string
	promptCacheKey  string
	baseSessionID   string
	sessionTrackKey string
	sessionID       string
	hasBodyCacheKey bool
}

// tencentCloudMaaSIdentity resolves conversation identity and prompt-cache
// keys for Tencent Cloud TokenHub:
//  1. If the caller already supplies prompt_cache_key (or normalized
//     promptCacheKey) in the JSON body, it is kept verbatim and reused for
//     cache affinity and X-Session-ID.
//  2. If the caller is Claude Code, Codex, OpenCode, or another agent sending
//     session headers / parent session headers / metadata.parent_session_id /
//     metadata.user_id / previous_response_id, we extract that session
//     identifier and place it in prompt_cache_key and X-Session-ID (short
//     values < 8 chars are hashed with client scope so distinct tenants never
//     collide). When a parent session or previous_response_id wins,
//     X-Session-ID aligns to it so parent and sub-agents hit the same node.
//  3. If no session or cache header is provided, we synthesize a deterministic
//     conversation-level key (<prefix><hmac>) from system + first user turn
//     (resistant to volatile timestamps and multimodal-only first turns). Pool
//     sticky fallback honors cfg.Routing.FallbackHash independently.
func (s *Server) tencentCloudMaaSIdentity(cfg *config.Config, scope string, h http.Header, body map[string]any, rid string) tencentCloudMaaSCachePlan {
	var plan tencentCloudMaaSCachePlan
	plan.cacheHintSource = "none"

	// 1. Check explicit prompt_cache_key (body canonical, body camelCase alias, or header).
	rawCacheKey := ""
	if v, ok := validValue(lookup(body, "prompt_cache_key")); ok {
		rawCacheKey = v
		plan.hasBodyCacheKey = true
		plan.cacheHintSource = "body.prompt_cache_key"
	} else if v, ok := validValue(lookup(body, "promptCacheKey")); ok {
		rawCacheKey = v
		plan.cacheHintSource = "body.promptCacheKey"
	} else {
		for _, name := range []string{"X-Prompt-Cache-Key", "Prompt-Cache-Key"} {
			if v, ok := validValue(headerValue(h, name)); ok {
				rawCacheKey = v
				plan.cacheHintSource = "header.prompt_cache_key"
				break
			}
		}
	}

	// 2. Extract session identity & raw session value (previous_response_id,
	//    custom SessionHeaders, parent headers, metadata.parent_session_id,
	//    standard agent session headers, body session fields, Claude metadata).
	rawSession := ""
	if v, ok := validValue(lookup(body, "previous_response_id")); ok {
		plan.ident = Identity{
			Source:      "body",
			KeyType:     "previous_response_id",
			Confidence:  "explicit",
			Fingerprint: s.responseFingerprint(scope, v),
		}
		if prevSess := s.pool.UpstreamSession(plan.ident.Fingerprint); prevSess != "" {
			rawSession = prevSess
		}
	}

	if rawSession == "" {
		// Check admin-configured custom session headers first.
		for _, name := range cfg.Routing.SessionHeaders {
			if v, ok := validValue(headerValue(h, name)); ok {
				rawSession = v
				if plan.ident.Fingerprint == "" {
					plan.ident = Identity{Source: "header", KeyType: "custom_header", Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
				}
				break
			}
		}
	}

	if rawSession == "" {
		// Parent session headers (sub-agents inherit parent conversation cache).
		for _, name := range parentHeaders {
			if v, ok := validValue(headerValue(h, name)); ok {
				rawSession = v
				if plan.ident.Fingerprint == "" {
					plan.ident = Identity{Source: "header", KeyType: "parent_session", Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
				}
				break
			}
		}
	}

	if rawSession == "" {
		// Parent session inside JSON metadata (matches identity.go).
		if v, ok := validValue(lookup(body, "metadata.parent_session_id")); ok {
			rawSession = v
			if plan.ident.Fingerprint == "" {
				plan.ident = Identity{Source: "body", KeyType: "parent_session", Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
			}
		}
	}

	if rawSession == "" {
		// Claude Code, Codex, OpenCode, and standard session headers.
		for _, sh := range sessionHeaders {
			if v, ok := validValue(headerValue(h, sh.name)); ok {
				rawSession = v
				if plan.ident.Fingerprint == "" {
					plan.ident = Identity{Source: "header", KeyType: sh.keyType, Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
				}
				break
			}
		}
	}

	if rawSession == "" {
		// Body session fields (excluding prompt_cache_key already inspected above).
		for _, bk := range bodyKeys {
			if bk.path == "prompt_cache_key" {
				continue
			}
			if v, ok := validValue(lookup(body, bk.path)); ok {
				rawSession = v
				if plan.ident.Fingerprint == "" {
					plan.ident = Identity{Source: "body", KeyType: bk.keyType, Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
				}
				break
			}
		}
	}

	if rawSession == "" {
		// Claude Code metadata.user_id / user field session extraction
		// (compound string or full JSON session/agent/thread/parent keys).
		for _, path := range []string{"metadata.user_id", "user"} {
			if cs := mistralClaudeUserSession(lookup(body, path)); cs != "" {
				if v, ok := validValue(cs); ok {
					rawSession = v
					if plan.ident.Fingerprint == "" {
						plan.ident = Identity{Source: "body", KeyType: "claude_user_session", Confidence: "explicit", Fingerprint: s.fingerprint(scope, "session", v)}
					}
					break
				}
			}
		}
	}

	// If caller supplied explicit prompt_cache_key without a separate session
	// header, bind conversation identity to it too so sticky routing holds.
	if plan.ident.Fingerprint == "" && rawCacheKey != "" {
		src := "header"
		if plan.hasBodyCacheKey || plan.cacheHintSource == "body.promptCacheKey" {
			src = "body"
		}
		plan.ident = Identity{
			Source:      src,
			KeyType:     "prompt_cache_key",
			Confidence:  "explicit",
			Fingerprint: s.fingerprint(scope, "session", rawCacheKey),
		}
	}

	// Compute deterministic conversation fingerprint from model + leading
	// system/developer + all pre-assistant user messages (with adaptive turn-2
	// specialization for generic short greetings) when neither explicit session
	// nor cache key was provided. Pool sticky binding honors
	// cfg.Routing.FallbackHash; prompt_cache_key synthesis uses convFP
	// regardless so headerless Prompt Cache still works.
	convFP := ""
	if plan.ident.Fingerprint == "" {
		if stable := tcmaasStableConversation(body); stable != "" {
			convFP = s.fingerprint(scope, "tcmaas-conv", stable)
			if cfg.Routing.FallbackHash {
				plan.ident = Identity{
					Source:      "message_hmac",
					KeyType:     "message_hmac",
					Confidence:  "fallback",
					Fingerprint: convFP,
				}
			}
		}
	}
	if plan.ident.Source == "" {
		plan.ident.Source, plan.ident.KeyType, plan.ident.Confidence = "none", "none", "none"
	}

	// 3. Resolve the prompt_cache_key value to inject (and X-Session-ID).
	prefix := cfg.TencentCloudMaaS.EffectivePromptCacheKeyPrefix()
	switch {
	case plan.hasBodyCacheKey:
		// Body already carries canonical prompt_cache_key; keep it verbatim.
		plan.promptCacheKey = rawCacheKey
	case rawCacheKey != "":
		// Header X-Prompt-Cache-Key / Prompt-Cache-Key or body.promptCacheKey.
		plan.promptCacheKey = s.tcmaasSafeID(scope, "tcmaas-ck", prefix, rawCacheKey)
	case rawSession != "":
		// Claude Code / Codex / OpenCode / generic session header or metadata.
		// Pass clean 8..128-char ASCII IDs straight through; hash degenerate,
		// overlong, or non-ASCII values to avoid collisions and upstream rejections.
		plan.promptCacheKey = s.tcmaasSafeID(scope, "tcmaas-sess", prefix, rawSession)
		if plan.cacheHintSource == "none" {
			plan.cacheHintSource = "session." + plan.ident.KeyType
		}
	case convFP != "":
		// Auto-generated conversation-level cache key from stable conversation.
		plan.promptCacheKey = prefix + convFP[:32]
		if plan.cacheHintSource == "none" {
			plan.cacheHintSource = "auto.conversation"
		}
	default:
		// Last-resort per-request key only when body has neither messages nor
		// session headers at all.
		plan.promptCacheKey = prefix + s.fingerprint(scope, "tcmaas-req", rid)[:32]
		if plan.cacheHintSource == "none" {
			plan.cacheHintSource = "auto.request"
		}
	}

	// X-Session-ID resolution:
	//  - When a parent session or previous_response_id chain won, force
	//    X-Session-ID to match promptCacheKey so parent & sub-agents (and
	//    Responses continuations) always land on the exact same inference node.
	//  - Otherwise preserve a caller's explicit X-Session-ID when safe
	//    (8..128 ASCII chars without whitespace), or align with promptCacheKey.
	alignToCacheKey := plan.ident.KeyType == "parent_session" || plan.ident.KeyType == "previous_response_id"
	if !alignToCacheKey {
		if callerSess, ok := validValue(headerValue(h, "X-Session-Id")); ok {
			plan.baseSessionID = s.tcmaasSafeID(scope, "tcmaas-sess", prefix, callerSess)
		}
	}
	if plan.baseSessionID == "" {
		plan.baseSessionID = s.tcmaasSafeID(scope, "tcmaas-ck-sess", prefix, plan.promptCacheKey)
	}
	if plan.baseSessionID != "" {
		plan.sessionTrackKey = s.fingerprint(scope, "tcmaas-sgen", plan.baseSessionID)
		plan.sessionID = s.tcmaasSessions.effective(plan.sessionTrackKey, plan.baseSessionID, time.Now())
	}

	// Persist the effective cache key on the Identity so previous_response_id
	// follow-ups (via BindWithSession) reuse the exact same key.
	plan.ident.UpstreamSession = plan.promptCacheKey
	plan.ident.SessionHeader = plan.sessionID

	// Secondary model-scoped cache affinity for pool routing (matches Go pool).
	if plan.promptCacheKey != "" {
		plan.cacheAffinity = s.fingerprint(scope, "tcmaas-cache:"+lookup(body, "model"), plan.promptCacheKey)
	}
	return plan
}

const tcmaasMaxSafeIDLen = 128

func isTCMaaSSafeID(v string) bool {
	if len(v) < 8 || len(v) > tcmaasMaxSafeIDLen {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= 0x20 || v[i] >= 0x7f {
			return false
		}
	}
	return true
}

func (s *Server) tcmaasSafeID(scope, tag, prefix, raw string) string {
	if raw == "" {
		return ""
	}
	if isTCMaaSSafeID(raw) {
		return raw
	}
	return prefix + s.fingerprint(scope, tag, raw)[:32]
}

// Volatile timestamp patterns stripped ONLY from the synthetic fallback hash
// (never from the forwarded prompt) so clients that stamp current date/time
// into system prompts do not bust their own auto-generated conv-... key.
var (
	tcmaasISOTimeRe    = regexp.MustCompile(`\b20\d{2}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:?\d{2})?)?\b`)
	tcmaasCNDateTimeRe = regexp.MustCompile(`20\d{2}年\d{1,2}月\d{1,2}日(?:\s*\d{1,2}:\d{2}(?::\d{2})?)?`)
	tcmaasClockRe      = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
)

func normalizeVolatileTimestamps(s string) string {
	if s == "" {
		return ""
	}
	s = tcmaasISOTimeRe.ReplaceAllString(s, "<DATE>")
	s = tcmaasCNDateTimeRe.ReplaceAllString(s, "<DATE>")
	s = tcmaasClockRe.ReplaceAllString(s, "<TIME>")
	return s
}

// tcmaasStableConversation produces a deterministic conversation signature for
// headerless clients by reusing the zero-map-allocation streaming scanner and
// zero-regex timestamp normalizer from mistral_stable_conversation.go while
// keeping TokenHub's model scoping (so switching models never shares one conv-
// prompt_cache_key):
//   - Scans json.RawMessage directly (bounded to 12 leading items) and stops
//     immediately at the first assistant turn on real tasks.
//   - Collects all leading system/developer prompts and ALL pre-assistant user
//     messages (including bounded head+tail SHA-256 digests for >256B base64
//     images/documents so distinct screenshots with identical PNG headers never
//     collide).
//   - When the last leading user message is a generic low-entropy opener
//     ("hi", "你好", "继续", …), incorporates the clipped first assistant anchor
//     (content / tool_calls / reasoning->function_call) and first post-assistant
//     user turn, all streamed through volatile timestamp normalization.
func tcmaasStableConversation(body map[string]any) string {
	var acc mistralConvAcc
	acc.sysParts = acc.sysBuf[:0]
	acc.userParts = acc.userBuf[:0]

	if v, ok := body["system"]; ok {
		if t := contentText(v); t != "" {
			acc.sysParts = append(acc.sysParts, t)
		}
	}
	if v, ok := body["instructions"].(string); ok && v != "" {
		acc.sysParts = append(acc.sysParts, v)
	}
	if v, ok := body["systemInstruction"]; ok {
		if t := geminiPartsText(v); t != "" {
			acc.sysParts = append(acc.sysParts, t)
		}
	}

	switch msgs := body["messages"].(type) {
	case json.RawMessage:
		scanMistralRawItems(msgs, &acc)
	case []any:
		scanMistralDecodedItems(msgs, &acc)
	}

	switch in := body["input"].(type) {
	case json.RawMessage:
		raw := trimJSONSpace(in)
		if len(raw) > 0 && raw[0] == '"' {
			if len(acc.userParts) == 0 {
				if s := mistralFastString(raw); s != "" {
					acc.userParts = append(acc.userParts, s)
				}
			}
		} else if len(raw) > 0 && raw[0] == '[' {
			scanMistralRawItems(raw, &acc)
		}
	case string:
		if in != "" && len(acc.userParts) == 0 {
			acc.userParts = append(acc.userParts, in)
		}
	case []any:
		scanMistralDecodedItems(in, &acc)
	}

	if contents, ok := body["contents"].([]any); ok && len(acc.userParts) == 0 {
		scanMistralGeminiContents(contents, &acc)
	}

	if len(acc.sysParts) == 0 && len(acc.userParts) == 0 {
		return ""
	}

	var hw mistralNormHashWriter
	hw.h = sha256.New()
	hw.writeRaw("tcmaas-v2")
	hw.writeSepSection()
	hw.writeRaw("model")
	hw.writeSepPart()
	hw.writeEscapedRun(strings.TrimSpace(lookup(body, "model")))
	hw.writeSepSection()
	hw.writeRaw("sys")
	for _, p := range acc.sysParts {
		hw.writeSepPart()
		hw.writeNormalized(p)
	}
	hw.writeSepSection()
	hw.writeRaw("user")
	for _, p := range acc.userParts {
		hw.writeSepPart()
		hw.writeNormalized(p)
	}
	hw.writeSepSection()
	hw.writeRaw("follow")
	if acc.firstAssistant != "" || acc.postAssistantUser != "" {
		hw.writeSepPart()
		hw.writeNormalized(acc.firstAssistant)
		hw.writeSepPart()
		hw.writeNormalized(acc.postAssistantUser)
	}
	hw.flush()
	var sum [sha256.Size]byte
	hw.h.Sum(sum[:0])
	return hex.EncodeToString(sum[:])
}

// normalizeTencentCloudCacheAlias losslessly rewrites camelCase promptCacheKey
// (sent by Vercel AI SDK and several TS clients) into canonical
// prompt_cache_key on /v1/chat/completions and /v1/responses without
// re-marshaling any other field.
func normalizeTencentCloudCacheAlias(body []byte, path string) ([]byte, error) {
	if path != "/v1/chat/completions" && path != "/v1/responses" {
		return body, nil
	}
	o := scanMistralObject(body)
	if o == nil {
		return body, nil
	}
	alias := o.get("promptCacheKey")
	if alias == nil {
		return body, nil
	}
	if err := o.unique("promptCacheKey", "prompt_cache_key"); err != nil {
		return nil, err
	}
	decode := func(raw []byte) (*string, error) {
		var value *string
		if json.Unmarshal(raw, &value) != nil {
			return nil, errors.New("promptCacheKey must be a string or null")
		}
		return value, nil
	}
	value, err := decode(alias)
	if err != nil {
		return nil, err
	}
	if canonical := o.get("prompt_cache_key"); canonical != nil {
		other, err := decode(canonical)
		if err != nil {
			return nil, err
		}
		if (value == nil) != (other == nil) || (value != nil && *value != *other) {
			return nil, errors.New("promptCacheKey conflicts with prompt_cache_key")
		}
	} else if value != nil && strings.TrimSpace(*value) != "" {
		o.set("prompt_cache_key", bytes.Clone(alias))
	}
	o.set("promptCacheKey", nil)
	return o.render(), nil
}

// injectTencentCloudPromptCacheKey splices "prompt_cache_key" after the last
// top-level member of a validated JSON object without re-marshaling existing
// bytes. Every byte of messages/system/tools stays identical so upstream KV
// prompt caching is never invalidated by key reordering or whitespace drift.
func injectTencentCloudPromptCacheKey(body []byte, key string) []byte {
	key = strings.TrimSpace(key)
	if key == "" {
		return body
	}
	o := scanMistralObject(body)
	if o == nil || o.get("prompt_cache_key") != nil {
		return body
	}
	quoted, err := json.Marshal(key)
	if err != nil {
		return body
	}
	at := o.end
	field := `"prompt_cache_key":` + string(quoted)
	if n := len(o.fields); n > 0 {
		at = o.fields[n-1].end
		field = "," + field
	}
	out := make([]byte, 0, len(body)+len(field))
	out = append(out, body[:at]...)
	out = append(out, field...)
	return append(out, body[at:]...)
}
