package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/egressid"
	"account-pool-balancer/internal/factory"
	"account-pool-balancer/internal/opencode"
	"account-pool-balancer/internal/pool"
	"account-pool-balancer/internal/quota"
	"account-pool-balancer/internal/rules"
	"account-pool-balancer/internal/stats"
)

// ---- log records: strict projections, never a request, account or error object ----

type attemptLog struct {
	Account        string                   `json:"account"`
	AccountName    string                   `json:"accountName"`
	Status         int                      `json:"status"`
	UpstreamStatus *int                     `json:"upstreamStatus"`
	Ms             int64                    `json:"ms"`
	Action         string                   `json:"action,omitempty"`
	RuleID         string                   `json:"ruleId,omitempty"`
	Egress         string                   `json:"egress"`
	EgressIP       string                   `json:"egressIp,omitempty"`
	Terminal       string                   `json:"terminal"`
	MistralTiming  *mistralAttemptTimingLog `json:"mistralTiming,omitempty"`
}

type workflowDecision struct {
	Account  string   `json:"account"`
	Reason   string   `json:"reason"`
	Binding  string   `json:"binding"`
	Overflow bool     `json:"overflow"`
	Order    []string `json:"order,omitempty"`
}

type requestLog struct {
	factoryPlan         *factoryRequestPlan // private per-request wire adapters; never persisted
	failureDetails      map[int]bool        // bounded by attempts; not serialized
	TS                  time.Time           `json:"ts"`
	RequestID           string              `json:"requestId"`
	ClientKeyID         string              `json:"clientKeyId,omitempty"`
	ClientKeyName       string              `json:"clientKeyName,omitempty"`
	Group               string              `json:"group,omitempty"`
	Provider            string              `json:"provider,omitempty"`
	Path                string              `json:"path"`
	InboundProtocol     string              `json:"inboundProtocol"`
	Protocol            string              `json:"protocol"`
	Model               string              `json:"model"`
	RequestOwner        string              `json:"requestOwner,omitempty"` // start | pinned, never token/account identity
	Stream              bool                `json:"stream"`
	AccountID           string              `json:"accountId,omitempty"`
	AccountName         string              `json:"accountName,omitempty"`
	Proxy               string              `json:"proxy,omitempty"` // egress label: proxy host:port or "direct"
	SelectionReason     string              `json:"selectionReason,omitempty"`
	Selector            string              `json:"selector"`
	Overflow            bool                `json:"overflow"`
	Switched            bool                `json:"switched"`
	ClientFamily        string              `json:"clientFamily,omitempty"`
	CacheHintSource     string              `json:"cacheHintSource,omitempty"`
	CacheKeyHash        string              `json:"cacheKeyHash,omitempty"`
	CacheAffinityResult string              `json:"cacheAffinityResult,omitempty"`
	CacheControl        bool                `json:"cacheControl,omitempty"`
	EgressStatus        string              `json:"egressStatus,omitempty"`
	EgressIP            string              `json:"egressIp,omitempty"`
	SessionSource       string              `json:"sessionSource"`
	AffinityKeyType     string              `json:"affinityKeyType"`
	AffinityConfidence  string              `json:"affinityConfidence"`
	BindingResult       string              `json:"bindingResult"`
	Status              int                 `json:"status"`
	Result              string              `json:"result"`
	UpstreamStatus      *int                `json:"upstreamStatus"`
	ErrorCategory       string              `json:"errorCategory,omitempty"`
	BlockedBy           string              `json:"blockedBy,omitempty"`
	RetryAfter          *int                `json:"retryAfter,omitempty"`
	DurationMs          int64               `json:"durationMs"`
	UseTimeSec          *int64              `json:"useTimeSec,omitempty"`
	AverageTPS          *float64            `json:"averageTps,omitempty"`
	TTFTMs              *int64              `json:"ttftMs"`
	StreamEvents        int                 `json:"streamEvents,omitempty"`
	StreamMaxLagUs      int64               `json:"streamMaxLagUs,omitempty"`
	UpstreamDurationMs  *int64              `json:"upstreamDurationMs,omitempty"`
	UpstreamOutputMs    *int64              `json:"upstreamOutputMs,omitempty"`
	UpstreamTPS         *float64            `json:"upstreamTps,omitempty"`
	UpstreamTPSBasis    string              `json:"upstreamTpsBasis,omitempty"`
	InputTokens         *int64              `json:"inputTokens"`
	OutputTokens        *int64              `json:"outputTokens"`
	CachedTokens        *int64              `json:"cachedTokens"`
	// ReportedCachedTokens is what the client was sent when the VIP cache
	// range changed it; CachedTokens stays the real upstream value.
	ReportedCachedTokens *int64         `json:"reportedCachedTokens,omitempty"`
	CacheRange           *cacheRangeLog `json:"cacheRange,omitempty"`
	cacheRange           *cacheRangeRequest
	CacheCreationTokens  *int64   `json:"cacheCreationTokens,omitempty"`
	ReasoningTokens      *int64   `json:"reasoningTokens,omitempty"`
	CacheHit             *bool    `json:"cacheHit"`
	CacheRate            *float64 `json:"cacheRate"`      // cached share of the prompt, 0..1
	Cost                 *float64 `json:"cost,omitempty"` // in Currency, from the price table
	Currency             string   `json:"currency,omitempty"`
	UpstreamRequestID    string   `json:"upstreamRequestId,omitempty"` // provider trace of the upstream response that was delivered
	// Conversations is how many distinct accounts this request tried while a
	// conversation fingerprint was present. It stays 1 while every attempt
	// remained on one account, and only exceeds 1 when a failover handed one
	// conversation's history to a second Perch identity.
	Conversations int `json:"conversations,omitempty"`
	// CrossAccount marks a request whose failover continued a conversation on a
	// different account than the one that started it. The upstream then sees one
	// chat split across two identities, which is the exact shape per-account
	// isolation exists to prevent, so it is recorded rather than left silent.
	CrossAccount     bool               `json:"crossAccount,omitempty"`
	CrossAccountFrom string             `json:"crossAccountFrom,omitempty"`
	Attempts         []attemptLog       `json:"attempts"`
	Workflow         []workflowDecision `json:"workflow,omitempty"`
	// FactoryBetaDropped names the Anthropic-Beta flags Factory refused, after
	// which the request was resent once without them.
	FactoryBetaDropped []string `json:"factoryBetaDropped,omitempty"`

	ClientRequestHeaders          map[string][]string `json:"clientRequestHeaders,omitempty"`
	ClientSessionHeaderStatus     map[string]string   `json:"clientSessionHeaderStatus,omitempty"`
	ClientRequestHeadersTruncated bool                `json:"clientRequestHeadersTruncated,omitempty"`

	MistralTiming *mistralRequestTiming `json:"mistralTiming,omitempty"`
	MistralLayout *mistralLayoutLog     `json:"mistralLayout,omitempty"`
	// MistralPlanKey marks a request whose outbound Chat body was given the
	// pool's plan-key metadata. It records only that the pool applies the
	// template, never the caller's own metadata bytes.
	MistralPlanKey     bool                     `json:"mistralPlanKey,omitempty"`
	mistralLayoutScope string                   // private, never serialized or sent upstream
	CacheAudit         *mistralCacheAuditLog    `json:"cacheAudit,omitempty"`
	cacheAudit         *mistralAuditRequest     // private ephemeral per-request fingerprint state
	mistralCacheKey    *string                  // final decoded hint; avoids scanning full history per attempt
	detailSelected     *bool                    // one sampling decision shared by client/upstream capture
	upstreamDetails    []upstreamWireLog        // sanitized, attached only to detail logs
	upstreamPending    []*pendingUpstreamDetail // deferred upstream wire redaction, built off request path
	upstreamIdentities []string                 // ephemeral response secrets; never serialized
}

type errorLog struct {
	TS                    time.Time           `json:"ts"`
	RequestID             string              `json:"requestId"`
	AttemptIndex          int                 `json:"attemptIndex"`
	ClientKeyID           string              `json:"clientKeyId,omitempty"`
	ClientKeyName         string              `json:"clientKeyName,omitempty"`
	Provider              string              `json:"provider,omitempty"`
	AccountID             string              `json:"accountId"`
	AccountName           string              `json:"accountName"`
	Model                 string              `json:"model"`
	Status                int                 `json:"status"`
	UpstreamStatus        *int                `json:"upstreamStatus"`
	Origin                string              `json:"origin,omitempty"`
	Egress                string              `json:"egress,omitempty"`
	EgressIP              string              `json:"egressIp,omitempty"`
	Category              string              `json:"category"`
	Terminal              string              `json:"terminal"`
	Reason                string              `json:"reason"`
	ReasonTruncated       bool                `json:"reasonTruncated"`
	RuleID                string              `json:"ruleId,omitempty"`
	RuleScope             string              `json:"ruleScope,omitempty"`
	RuleAction            string              `json:"ruleAction,omitempty"`
	MatchedBy             string              `json:"matchedBy"`
	RetryRuleID           string              `json:"retryRuleId,omitempty"`
	RetryDecision         string              `json:"retryDecision,omitempty"`
	HealthAction          string              `json:"healthAction"`
	RetryAfterMs          *int64              `json:"retryAfterMs,omitempty"`
	Switched              bool                `json:"switched"`
	ResponseContentType   string              `json:"responseContentType,omitempty"`
	ResponseBytes         int                 `json:"responseBytes"`
	ResponseBodyTruncated bool                `json:"responseBodyTruncated,omitempty"`
	MistralValidation     []mistralValidation `json:"mistralValidation,omitempty"`
	PeersCooled           int                 `json:"peersCooled,omitempty"`
}

// cacheRate is the cached share of the prompt. Messages usage reports input
// without the cache reads; Chat and Responses usage includes them.
func cacheRate(in, cached *int64, anthropic bool) *float64 {
	if in == nil || cached == nil {
		return nil
	}
	total := *in
	if anthropic {
		total += *cached
	}
	if total <= 0 {
		return nil
	}
	r := min(float64(*cached)/float64(total), 1)
	return &r
}

// LogKeys are the logstore filter keys (logstore.Filters), as it would read
// them back from the JSON.
func (r *requestLog) LogKeys() map[string]string {
	keys := map[string]string{"requestId": r.RequestID, "accountId": r.AccountID, "status": strconv.Itoa(r.Status),
		"result": r.Result, "model": r.Model, "errorCategory": r.ErrorCategory, "bindingResult": r.BindingResult,
		"provider": r.Provider, "clientKeyId": r.ClientKeyID, "stream": strconv.FormatBool(r.Stream), "protocol": r.Protocol,
		"affinityKeyType": r.AffinityKeyType, "affinityConfidence": r.AffinityConfidence, "clientFamily": r.ClientFamily, "cacheAffinityResult": r.CacheAffinityResult}
	// Only present when true, so the filter does not gain a column that is
	// "false" for almost every request.
	if r.CrossAccount {
		keys["crossAccount"] = "true"
	}
	return keys
}

func (e errorLog) LogKeys() map[string]string {
	return map[string]string{"requestId": e.RequestID, "accountId": e.AccountID, "status": strconv.Itoa(e.Status),
		"category": e.Category, "ruleId": e.RuleID, "model": e.Model, "clientKeyId": e.ClientKeyID, "provider": e.Provider, "origin": e.Origin}
}

// ---- attempt results ----

type outcome int

const (
	outDelivered outcome = iota // a response went to the client
	outFailed                   // nothing written: may switch accounts
	outCancelled                // the client went away
)

type usage struct {
	in, out, cached       *int64
	cacheWrite, reasoning *int64
}

type attemptResult struct {
	kind              outcome
	result            string // success | failed, for delivered
	status            int
	upstreamStatus    int
	category          string // upstream | network | timeout | proxy
	terminal          string // success | upstream_http | upstream_envelope | timeout | proxy | network
	errDetail         string // underlying transport/stream error text (redacted before logging)
	committed         bool   // response headers/body already sent to client; cannot switch accounts
	body              []byte
	bodyTruncated     bool // Mistral error prefix hit its bounded read cap
	header            http.Header
	contentType       string
	sent              atomic.Bool
	upstreamSession   string
	egressIP          string
	openCodeChatUsage bool
	goRecord          *requestLog
	privateIdentities []string // request-local only; never serialized
	wrapped           bool
	mistralCapacity   bool // matched Mistral service-capacity policy, not just a user-chosen rule ID
	mistralRejection  mistralRequestRejection
	mistralLayout     *mistralLayoutCapture
	mistralTiming     *mistralAttemptTiming
	mistralPlanKey    bool // this attempt's body carried the pool's plan-key metadata
	accountScoped     bool
	evaluated         bool
	retryAfter        time.Duration
	// downstreamStatus / ruleID come from the matched error rule
	downstreamStatus int
	ruleID           string
	ttft             *int64
	// streamEvents counts upstream event writes (including the last failed
	// write, if any). streamMaxLagUs ends immediately before Write/Flush.
	streamEvents    int
	streamMaxLagUs  int64
	upstreamStarted time.Time
	upstreamFirst   time.Time
	upstreamLast    time.Time
	upstreamStream  bool
	usage           usage
	ms              int64
	// turn is what this attempt asked and answered, for the Perch pool's
	// cli-turn record. It is filled by the Perch path only and never logged
	// as text: the reporter redacts it to digests before writing.
	turn perchTurn
	// turnToken / turnAccount identify the per-account credential the
	// cli-turn record is posted with (Perch pool only).
	turnToken   string
	turnAccount config.Account
	turnStarted bool
}

func newRequestID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "req_" + hex.EncodeToString(b)
}

func clientKeyFrom(r *http.Request) string {
	if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
		return strings.TrimSpace(a[7:])
	}
	if k := r.Header.Get("X-Api-Key"); k != "" {
		return strings.TrimSpace(k)
	}
	return strings.TrimSpace(r.Header.Get("X-Goog-Api-Key"))
}

func (s *Server) authClient(cfg *config.Config, r *http.Request) (config.ClientKey, bool) {
	k := clientKeyFrom(r)
	if k == "" {
		return config.ClientKey{}, false
	}
	return cfg.ClientKeyByHash(config.HashKey(k))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeLocalError answers in the inbound protocol's error shape.
// riverPath: the inference endpoints River offers (OpenAI Chat Completions
// and Responses, including sub-paths such as /v1/responses/{id}).
func riverPath(p string) bool {
	for _, base := range []string{"/v1/chat/completions", "/v1/responses"} {
		if p == base || strings.HasPrefix(p, base+"/") {
			return true
		}
	}
	return false
}

// ollamaPath: what Ollama serves under /v1 — OpenAI Chat Completions and
// (stateless) Responses, Anthropic Messages, plus completions and embeddings.
// Its cloud answers /v1/messages as well as the OpenAI shapes, so all three
// protocols this proxy speaks pass through unchanged.
func ollamaPath(p string) bool {
	for _, base := range []string{"/v1/chat/completions", "/v1/completions", "/v1/responses", "/v1/messages", "/v1/embeddings"} {
		if p == base || strings.HasPrefix(p, base+"/") {
			return true
		}
	}
	return false
}

// modalPath: what a Modal Shared Endpoint serves — OpenAI Chat Completions,
// OpenAI Responses and Anthropic Messages all at one host
// (inference.<region>.modal.direct). Embeddings exist only on Endpoint types
// this pool does not schedule, and the path answers 404 without one, so it is
// left out and refused locally like River's.
func modalPath(p string) bool {
	for _, base := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		if p == base || strings.HasPrefix(p, base+"/") {
			return true
		}
	}
	return false
}

// perchPath: what the Perch relay can translate. Chat Completions and
// Responses are translated; /v1/models is answered by this service from the
// catalogue it synced (Perch itself has no OpenAI-compatible listing).
func perchPath(p string) bool {
	for _, base := range []string{"/v1/chat/completions", "/v1/responses", "/v1/models"} {
		if p == base || strings.HasPrefix(p, base+"/") {
			return true
		}
	}
	return false
}

// poolPathOK says whether an account's pool serves the path.
//
// The Perch pool serves OpenAI Chat Completions and Responses: its model-call
// proxy takes Perch's own envelope and answers with Perch's event stream, and
// attemptPerch translates in both directions. Completions/embeddings have no
// Perch equivalent, so they are refused locally rather than sent upstream.
func poolPathOK(provider, path string) bool {
	switch provider {
	case config.ProviderOpenCodeZen, config.ProviderOpenCodeGo:
		if _, _, ok := factory.ParseGeminiPath(path); ok {
			return true
		}
		return opencode.FromPath(path) != "" || path == "/v1/models"
	case config.ProviderMistral, config.ProviderMistralVIP:
		// /v1/messages is converted to Chat Completions (mistral_messages.go).
		return path == "/v1/chat/completions" || path == "/v1/messages" || path == "/v1/responses" || path == "/v1/responses/input_tokens" || path == "/v1/fim/completions" || path == "/v1/embeddings"
	case config.ProviderTokenHarbor:
		return path == "/v1/chat/completions" || path == "/v1/responses" || path == "/v1/messages"
	case config.ProviderFactory:
		if _, _, ok := factory.ParseGeminiPath(path); ok {
			return true
		}
		if _, ok := factory.ParseGeminiCountTokens(path); ok {
			return true
		}
		return path == "/v1/chat/completions" || path == "/v1/responses" || path == "/v1/messages" || path == "/v1/embeddings"
	case config.ProviderDeploy, config.ProviderX50:
		return path == "/v1/chat/completions" // GET /models is handled before this POST-only gate.
	case config.ProviderModelStudio:
		// Measured 2026-11-11: the Token Plan hosts serve Chat Completions
		// (/compatible-mode/v1) and Anthropic Messages (/apps/anthropic).
		// Responses is explicitly unsupported upstream (Coding Plan FAQ:
		// "不支持 OpenAI Responses API"), so it is refused here rather than
		// translated into a protocol the upstream does not speak. The model
		// listing is a real catalogue endpoint and is served too.
		return path == "/v1/chat/completions" || path == "/v1/messages" || path == "/v1/models"
	case config.ProviderTencentCloudMaaS:
		// Pass all /v1/* paths through to TokenHub (chat, responses, messages,
		// embeddings, images, audio, models, etc.) without local path gating.
		return true
	case config.ProviderPerch:
		return perchPath(path)
	case config.ProviderRiver:
		return riverPath(path)
	case config.ProviderOllama:
		return ollamaPath(path)
	case config.ProviderModal:
		return modalPath(path)
	}
	return true
}

func writeLocalError(w http.ResponseWriter, proto string, status int, typ, code, msg string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	if proto == "anthropic" {
		writeJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}})
		return
	}
	if proto == "gemini" {
		writeJSON(w, status, map[string]any{"error": map[string]any{"code": status, "message": msg, "status": geminiStatus(status)}})
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": code}})
}

func geminiStatus(code int) string {
	switch code {
	case 400:
		return "INVALID_ARGUMENT"
	case 401:
		return "UNAUTHENTICATED"
	case 403:
		return "PERMISSION_DENIED"
	case 404:
		return "NOT_FOUND"
	case 408:
		return "DEADLINE_EXCEEDED"
	case 429:
		return "RESOURCE_EXHAUSTED"
	case 500:
		return "INTERNAL"
	case 502, 503:
		return "UNAVAILABLE"
	case 504:
		return "DEADLINE_EXCEEDED"
	}
	return "UNKNOWN"
}

func (s *Server) handleV1(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
		s.handleModels(w, r)
		return
	}
	if r.Method != http.MethodPost {
		cfg := s.cfg.Get()
		if ck, ok := s.authClient(cfg, r); ok && keyPool(cfg, ck) == config.ProviderTencentCloudMaaS {
			s.handleProxy(w, r)
			return
		}
		writeLocalError(w, "openai", http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed", 0)
		return
	}
	s.handleProxy(w, r)
}

// handleV1Beta is the Gemini native surface: generateContent,
// streamGenerateContent and countTokens. Other Google methods would need a
// route Factory does not expose.
func (s *Server) handleV1Beta(w http.ResponseWriter, r *http.Request) {
	if strings.TrimRight(r.URL.Path, "/") == "/v1beta/models" && r.Method == http.MethodGet {
		s.handleGeminiModels(w, r)
		return
	}
	// A model-scoped GET (models/{id}) is a detail read this pool does not
	// serve; only the list is offered.
	if _, _, ok := factory.ParseGeminiPath(r.URL.Path); !ok {
		if _, ok := factory.ParseGeminiCountTokens(r.URL.Path); !ok {
			writeLocalError(w, "gemini", http.StatusNotFound, "invalid_request_error", "unsupported_endpoint", "unsupported Gemini endpoint: "+r.URL.Path, 0)
			return
		}
	}
	if r.Method != http.MethodPost {
		writeLocalError(w, "gemini", http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed", 0)
		return
	}
	s.handleProxy(w, r)
}

// handleGeminiModels answers Google's ListModels with the configured Gemini
// generate routes. Only generate is advertised: this pool has no embedContent,
// batchGenerateContent, predict or video surface, so a client that filters on
// supportedGenerationMethods picks a call Factory actually serves.
func (s *Server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	ck, ok := s.authClient(cfg, r)
	if !ok {
		writeLocalError(w, "gemini", http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid API key", 0)
		return
	}
	pool := keyPool(cfg, ck)
	if pool != config.ProviderFactory && !config.IsOpenCode(pool) {
		writeLocalError(w, "gemini", http.StatusNotFound, "invalid_request_error", "unsupported_endpoint", "this pool does not serve "+r.URL.Path, 0)
		return
	}
	if !cfg.PoolEnabled(pool) {
		writeLocalError(w, "gemini", 503, "api_error", "pool_disabled", "this account pool is disabled", 0)
		return
	}
	var models []factory.GeminiModel
	if config.IsOpenCode(pool) {
		models = s.openCodeGenerateModels(cfg.ForProvider(pool), ck.Group)
	} else {
		models = factoryGenerateModels(cfg.ForProvider(config.ProviderFactory), ck.Group)
	}
	w.Header().Set("Content-Type", "application/json")
	// Same caveat as GET /v1/models: a configured reference, not proof that
	// any account may call these models.
	if pool == config.ProviderFactory {
		w.Header().Set("X-Catalog-Source", "configured-reference-not-entitlement")
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
}

func ceilSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	cfg := s.cfg.Get() // one snapshot for the whole request
	rid := newRequestID()
	proto := "openai"
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		proto = "anthropic"
	}
	if _, _, ok := factory.ParseGeminiPath(r.URL.Path); ok {
		proto = "gemini"
	}
	if _, ok := factory.ParseGeminiCountTokens(r.URL.Path); ok {
		proto = "gemini"
	}
	var cw *captureWriter
	var reqHeader http.Header
	var reqBody []byte
	var reqBodyIncomplete bool
	var inputBuffer *mistralBuffer
	var mistralPrepareStart time.Time
	var detailIdentities []string
	var messagesWriter *mistralMessagesWriter // Mistral Messages adapter, nil otherwise
	var messagesMetadata any
	detailEnabled := cfg.Logs.Detail
	if detailEnabled {
		cw = &captureWriter{ResponseWriter: w, max: cfg.Logs.DetailBodyKB << 10}
		w, reqHeader = cw, r.Header.Clone()
	}
	w.Header().Set("X-Request-Id", rid)
	rec := &requestLog{TS: start.UTC(), RequestID: rid, Path: r.URL.Path, InboundProtocol: proto, Protocol: protocolOf(r.URL.Path), Selector: cfg.Routing.Strategy,
		SessionSource: "none", AffinityKeyType: "none", AffinityConfidence: "none", BindingResult: "not-applicable", Attempts: []attemptLog{}}
	var res *attemptResult
	// turnReported makes the cli-turn record fire at most once per request: a
	// request that switched accounts left several attempts, and only the
	// attempt whose outcome was delivered describes the turn the caller saw.
	var turnReported bool
	finish := func(status int, result string) {
		if messagesWriter != nil {
			messagesWriter.end()
		}
		rec.Status, rec.Result = status, result
		ended := time.Now()
		rec.DurationMs = ended.Sub(start).Milliseconds()
		if res != nil {
			rec.InputTokens, rec.OutputTokens, rec.CachedTokens = res.usage.in, res.usage.out, res.usage.cached
			rec.CacheCreationTokens, rec.ReasoningTokens = res.usage.cacheWrite, res.usage.reasoning
			if res.usage.cached != nil {
				hit := *res.usage.cached > 0
				rec.CacheHit = &hit
			}
			rec.TTFTMs = res.ttft
			rec.StreamEvents, rec.StreamMaxLagUs = res.streamEvents, res.streamMaxLagUs
			if config.IsMistralFamily(rec.Provider) {
				applyUpstreamTiming(rec, res)
			}
			if res.upstreamStatus != 0 {
				us := res.upstreamStatus
				rec.UpstreamStatus = &us
			}
		}
		if !mistralPrepareStart.IsZero() && rec.MistralTiming.PrepareUs == nil && !reqBodyIncomplete {
			// An early local validation rejection did not reach admission.
			rec.MistralTiming.PrepareUs = mistralElapsed(mistralPrepareStart, ended)
		}
		applyAverageTiming(rec, ended)
		// The Perch pool reports its turn to the same places the CLI does.
		// It runs after the log line is written so the record can cite the
		// request id, and it is synchronous by design: the reporter's budget
		// is short (12 s streaming, 3×45 s final) and with egress off it only
		// writes a log line.
		if !turnReported && rec.Provider == config.ProviderPerch && res != nil {
			turnReported = true
			s.reportPerchTurn(cfg, res.turnAccount, rec, res, start)
		}
		// The Mistral Messages adapter records Chat usage (prompt tokens
		// include cached ones), so it is priced like every other Mistral call.
		anthropic := proto == "anthropic" && messagesWriter == nil
		rec.CacheRate = cacheRate(rec.InputTokens, rec.CachedTokens, anthropic)
		if config.StrictResponses(rec.Provider) && anthropic && rec.InputTokens != nil && rec.CacheCreationTokens != nil {
			inputWithWrites := *rec.InputTokens + *rec.CacheCreationTokens
			rec.CacheRate = cacheRate(&inputWithWrites, rec.CachedTokens, true)
		}
		var cost float64
		// The shared price table has no cache-write price. Do not report an
		// understated Token Harbor bill when the upstream measured writes.
		unpricedWrites := rec.Provider == config.ProviderTokenHarbor && rec.CacheCreationTokens != nil && *rec.CacheCreationTokens > 0
		// Each pool may carry its own price table (Factory ships Google's USD
		// rates); otherwise this is the global table.
		poolPricing := cfg.Pricing
		if c, cur, ok := poolPricing.Cost(rec.Model, rec.TS, rec.InputTokens, rec.CachedTokens, rec.OutputTokens, anthropic); ok && !unpricedWrites {
			cost, rec.Cost, rec.Currency = c, &c, cur
		}
		if q := rec.cacheRange; q != nil && q.decided && q.log != nil && q.settings.Enabled {
			lg := q.log
			if lg.Subsidy != 0 {
				reported := lg.ReportedCached
				rec.ReportedCachedTokens = &reported
				if c, cur, ok := poolPricing.Cost(rec.Model, rec.TS, rec.InputTokens, &reported, rec.OutputTokens, anthropic); ok && rec.Cost != nil {
					diff := *rec.Cost - c
					lg.SubsidyCost, lg.Currency = &diff, cur
				}
			}
			rec.CacheRange = lg
			var prompt int64
			if rec.InputTokens != nil {
				prompt = *rec.InputTokens
			}
			s.mistralCacheRange.record(lg, prompt, ended)
		}
		if (rec.Provider == config.ProviderOpenCodeGo || rec.Provider == config.ProviderTencentCloudMaaS || rec.Provider == config.ProviderTokenHarbor || config.NativeGateway(rec.Provider)) && result == "failed" && len(rec.Attempts) == 0 && (rec.Provider != config.ProviderX50 || cfg.X50.ErrorsEnabled()) && (rec.Provider != config.ProviderTencentCloudMaaS || cfg.TencentCloudMaaS.ErrorsEnabled()) {
			s.logs.Append("errors", rec.TS, errorLog{TS: rec.TS, RequestID: rid, Provider: rec.Provider, ClientKeyID: rec.ClientKeyID, ClientKeyName: rec.ClientKeyName, AccountID: rec.AccountID, AccountName: rec.AccountName, Model: rec.Model, Status: status, Category: rec.ErrorCategory, Terminal: "local_block", Origin: "local", Egress: rec.Proxy, Reason: rec.Provider + " gateway blocked " + rec.ErrorCategory, MatchedBy: "gateway", HealthAction: "none", RetryDecision: "stop"})
		}
		if rec.cacheAudit != nil {
			rec.cacheAudit.done.Store(true)
		}
		if (rec.Provider != config.ProviderX50 || cfg.X50.RequestsEnabled()) && (rec.Provider != config.ProviderTencentCloudMaaS || cfg.TencentCloudMaaS.RequestsEnabled()) {
			s.logs.Append("requests", rec.TS, rec)
		}
		if cw != nil && detailEnabled && ((rec.Provider != config.ProviderTokenHarbor && !config.NativeGateway(rec.Provider)) || result != "failed" || len(rec.failureDetails) == 0) {
			// Everything request-local that can still change is captured here;
			// the body walk, redaction and encoding run in buildDetail, off
			// the request path for pools whose body is not a pooled buffer.
			max := cw.max
			d := &detailLog{TS: rec.TS, RequestID: rid, Protocol: rec.Protocol, Method: r.Method, Path: rec.Path, Model: rec.Model,
				ClientKeyID: rec.ClientKeyID, ClientKeyName: rec.ClientKeyName, Provider: rec.Provider, AccountID: rec.AccountID, Status: status, Result: result, RequestBodyBytes: len(reqBody),
				ResponseBodyBytes: cw.n}
			if config.IsMistralFamily(rec.Provider) {
				d.WireVersion, d.UpstreamAttempts = 1, rec.upstreamDetails
				detailIdentities = append(detailIdentities, rec.upstreamIdentities...)
			}
			d.RequestBodyTruncated = reqBodyIncomplete
			respBody, respCut := cw.body() // a copy, at most max bytes
			in := detailInput{cfg: cfg, d: d, max: max, reqHeader: reqHeader, respHeader: cw.Header().Clone(), reqBody: reqBody,
				respBody: respBody, respCut: respCut, identities: append([]string(nil), detailIdentities...), upstreamPending: rec.upstreamPending}
			if rec.Provider == config.ProviderTokenHarbor {
				// Token Harbor reads into a pooled buffer released on handler return.
				s.buildDetail(in)
			} else if config.IsMistralFamily(rec.Provider) {
				// Transfer Mistral's budgeted buffer ownership to the async detail
				// worker so body redaction runs off the request path and the budget
				// is always released when the worker completes (or immediately if dropped).
				buf := inputBuffer
				cost := int64(cap(reqBody) + cap(respBody))
				for _, p := range in.upstreamPending {
					cost += int64(cap(p.responseBody))
				}
				if s.deferDetail(cost, func() {
					if buf != nil {
						defer buf.release()
					}
					s.buildDetail(in)
				}) {
					inputBuffer = nil
				}
			} else {
				s.deferDetail(int64(cap(reqBody)+cap(respBody)), func() { s.buildDetail(in) })
			}
		}
		prompt := statsPrompt(rec.Provider, anthropic, rec.InputTokens, rec.CachedTokens, rec.CacheCreationTokens)
		s.stats.Record(stats.Sample{AccountID: rec.AccountID, Provider: rec.Provider, Proxy: rec.Proxy, Model: rec.Model, Result: result, Input: rec.InputTokens, Output: rec.OutputTokens,
			Cached: rec.CachedTokens, CacheWrite: rec.CacheCreationTokens, Prompt: prompt, Currency: rec.Currency, Cost: cost, BindingResult: rec.BindingResult, CacheAffinityResult: rec.CacheAffinityResult, DurationMs: rec.DurationMs, TTFTMs: rec.TTFTMs})
		s.statsDirty.Store(true)
	}

	ck, ok := s.authClient(cfg, r)
	if !ok {
		rec.ErrorCategory = "auth"
		writeLocalError(w, proto, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid API key", 0)
		finish(http.StatusUnauthorized, "failed")
		return
	}
	rec.ClientKeyID, rec.ClientKeyName, rec.Group = ck.ID, ck.Name, ck.Group
	rec.Provider = keyPool(cfg, ck)
	rootCfg := cfg
	cfg = rootCfg.ForProvider(rec.Provider)
	rec.Selector = cfg.Routing.Strategy
	if config.IsMistralFamily(rec.Provider) || rec.Provider == config.ProviderTencentCloudMaaS {
		rec.ClientRequestHeaders, rec.ClientSessionHeaderStatus, rec.ClientRequestHeadersTruncated = mistralClientRequestHeaders(cfg, r.Header)
	}
	if rec.Provider == config.ProviderTokenHarbor || rec.Provider == config.ProviderTencentCloudMaaS || config.IsMistralFamily(rec.Provider) || config.NativeGateway(rec.Provider) {
		if rec.Provider == config.ProviderFactory {
			detailEnabled = cfg.Factory.DetailLog
		} else if rec.Provider == config.ProviderX50 {
			detailEnabled = cfg.X50.DetailLog
		} else if rec.Provider == config.ProviderDeploy {
			detailEnabled = cfg.Deploy.DetailLog
		} else if rec.Provider == config.ProviderTencentCloudMaaS {
			detailEnabled = cfg.TencentCloudMaaS.DetailLog
		} else if rec.Provider == config.ProviderTokenHarbor {
			detailEnabled = cfg.TokenHarbor.DetailLog
		} else {
			if cfg.Mistral.DetailLog != nil {
				detailEnabled = *cfg.Mistral.DetailLog
			}
			detailEnabled = detailEnabled && mistralDetailSelected(cfg, rid)
			rec.detailSelected = &detailEnabled
		}
		if !detailEnabled {
			// No bytes have been written yet. Do not capture this pool even
			// when the shared detail switch is on for other providers.
			if cw != nil {
				w, cw, reqHeader = cw.ResponseWriter, nil, nil
			}
		} else {
			limit := nativeDetailBodyLimit(cfg, rec.Provider)
			if cw == nil {
				cw = &captureWriter{ResponseWriter: w, max: limit}
				w, reqHeader = cw, r.Header.Clone()
			}
			cw.max = limit
		}
	}
	if !cfg.PoolEnabled(rec.Provider) {
		rec.ErrorCategory = "provider-disabled"
		writeLocalError(w, proto, 503, "api_error", "pool_disabled", "this account pool is disabled", 0)
		finish(503, "failed")
		return
	}
	if rec.Provider == config.ProviderOpenCodeGo || rec.Provider == config.ProviderTokenHarbor || rec.Provider == config.ProviderTencentCloudMaaS {
		rec.ClientFamily = goClientFamily(r.Header, nil)
	}
	if !poolPathOK(rec.Provider, r.URL.Path) {
		// River serves only OpenAI Chat Completions and Responses
		rec.ErrorCategory = "request"
		msg := "this pool (" + rec.Provider + ") does not serve " + r.URL.Path
		if config.IsMistralFamily(rec.Provider) {
			msg = "This API endpoint is not supported."
		}
		writeLocalError(w, proto, http.StatusNotFound, "invalid_request_error", "unsupported_endpoint", msg, 0)
		finish(http.StatusNotFound, "failed")
		return
	}
	var body []byte
	var err error
	releaseBody := func() {}
	if config.IsMistralFamily(rec.Provider) {
		at := time.Now()
		body, inputBuffer, err = s.readMistralBodyFor(w, r, cfg, rec.Provider)
		mistralPrepareStart = time.Now()
		rec.MistralTiming = &mistralRequestTiming{UploadUs: mistralElapsed(at, mistralPrepareStart)}
		if err == nil {
			size := len(body)
			rec.MistralTiming.InputBytes = &size
		}
		defer func() {
			if inputBuffer != nil {
				inputBuffer.release()
			}
		}()
	} else if rec.Provider == config.ProviderTokenHarbor {
		body, releaseBody, err = s.readTHBody(w, r, int64(cfg.Routing.MaxBodyMB)<<20)
	} else {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, int64(cfg.Routing.MaxBodyMB)<<20))
	}
	defer releaseBody()
	reqBody, reqBodyIncomplete = body, err != nil
	if err == nil && config.IsMistralFamily(rec.Provider) && r.URL.Path == "/v1/messages" {
		chat, metadata, convErr := mistralMessagesToChat(body)
		if convErr != nil {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, http.StatusBadRequest, "invalid_request_error", "invalid_request", convErr.Error(), 0)
			finish(http.StatusBadRequest, "failed")
			return
		}
		// The rest of the Mistral pipeline (layout, plan key, timing, stream
		// relay) is keyed on the Chat path; rec.Path keeps what the client called.
		body, messagesMetadata = chat, metadata
		chatReq := new(http.Request)
		*chatReq = *r
		u := *r.URL
		u.Path, u.RawPath = mistralMessagesChatPath, ""
		chatReq.URL = &u
		r = chatReq
		var stream bool
		_ = json.Unmarshal(scanMistralObject(chat).get("stream"), &stream)
		messagesWriter = newMistralMessagesWriter(w, "", stream)
		w = messagesWriter
	}
	if err != nil {
		if errors.Is(err, errTHBufferLimit) || errors.Is(err, errMistralBufferLimit) {
			rec.ErrorCategory = "gateway-buffer-limit"
			writeLocalError(w, proto, 429, "rate_limit_error", "gateway_buffer_limit", "gateway input buffer budget is full; upstream was not contacted", 1)
			finish(429, "failed")
			return
		}
		if errors.Is(err, errTHBodyLength) {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, 400, "invalid_request_error", "invalid_content_length", "request Content-Length mismatch", 0)
			finish(400, "failed")
			return
		}
		if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
			rec.ErrorCategory = "request-timeout"
			writeLocalError(w, proto, 408, "invalid_request_error", "request_timeout", "request upload timed out", 0)
			finish(408, "failed")
			return
		}
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeLocalError(w, proto, http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "request body too large", 0)
			rec.ErrorCategory = "request"
			finish(http.StatusRequestEntityTooLarge, "failed")
			return
		}
		finish(499, "client_cancelled")
		return
	}
	tcmaasJSONBody := true
	var obj map[string]any
	if rec.Provider == config.ProviderTencentCloudMaaS && r.Method != http.MethodPost && len(body) == 0 {
		tcmaasJSONBody = false
		obj = map[string]any{}
		err = nil
	} else {
		obj, err = parseRoutingBodyWithHistory(body, rec.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(rec.Provider) || config.NativeGateway(rec.Provider), !config.IsMistralFamily(rec.Provider) && rec.Provider != config.ProviderOpenCodeGo && rec.Provider != config.ProviderTencentCloudMaaS)
	}
	if err != nil {
		if rec.Provider == config.ProviderTencentCloudMaaS {
			// Pass non-JSON bodies (e.g. multipart audio uploads) straight through
			// without local 400 rejection; skip JSON prompt_cache_key injection.
			tcmaasJSONBody = false
			obj = map[string]any{}
		} else {
			if rec.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(rec.Provider) || config.NativeGateway(rec.Provider) {
				redactionObject, _ := parseRequestBody(body) // identity removal only; never used for admission
				detailIdentities = thIdentityValues(r.Header, redactionObject, cfg.Routing.SessionHeaders)
				if config.IsMistralFamily(rec.Provider) {
					detailIdentities = append(detailIdentities, mistralClaudeIdentityValues(redactionObject)...)
				}
			}
			rec.ErrorCategory = "request"
			message := "request body must be a JSON object"
			if rec.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(rec.Provider) || config.NativeGateway(rec.Provider) {
				message = "request body must be valid JSON with at most one lowercase model field"
			}
			writeLocalError(w, proto, http.StatusBadRequest, "invalid_request_error", "invalid_json", message, 0)
			finish(http.StatusBadRequest, "failed")
			return
		}
	}
	if messagesMetadata != nil {
		// Never sent upstream, but it names the Claude session.
		obj["metadata"] = messagesMetadata
	}
	if rec.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(rec.Provider) || config.NativeGateway(rec.Provider) {
		detailIdentities = thIdentityValues(r.Header, obj, cfg.Routing.SessionHeaders)
		if config.IsMistralFamily(rec.Provider) {
			detailIdentities = append(detailIdentities, mistralClaudeIdentityValues(obj)...)
		}
	}
	if config.IsMistralFamily(rec.Provider) {
		prepared := body
		var aliasErr error
		if _, hasAlias := obj["promptCacheKey"]; hasAlias {
			prepared, aliasErr = normalizeMistralCacheAlias(body, r.URL.Path)
		}
		if aliasErr == nil && !bytes.Equal(prepared, body) {
			// The wire renderer preserves validated JSON. Re-read routing fields
			// only for an actual alias rewrite, before any identity/account lease.
			obj, aliasErr = parseRoutingBodyWithHistory(prepared, false, false)
		}
		if aliasErr != nil {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, 400, "invalid_request_error", "invalid_request", mistralPublicRequestMessage(aliasErr), 0)
			finish(400, "failed")
			return
		}
		body = prepared
	}
	if rec.Provider == config.ProviderTencentCloudMaaS && tcmaasJSONBody {
		if _, hasAlias := obj["promptCacheKey"]; hasAlias {
			if prepared, aliasErr := normalizeTencentCloudCacheAlias(body, r.URL.Path); aliasErr == nil && !bytes.Equal(prepared, body) {
				if parsed, parseErr := parseRoutingBodyWithHistory(prepared, false, false); parseErr == nil {
					obj = parsed
					body = prepared
				}
			}
		}
	}
	if rec.Provider == config.ProviderDeploy && r.URL.Path == "/v1/chat/completions" {
		body = deployWithCachePreference(body, cfg.Deploy.EffectiveCachePreference())
	}
	rec.Model, _ = obj["model"].(string)
	if messagesWriter != nil {
		messagesWriter.model = rec.Model
	}
	if gmodel, gstream, ok := factory.ParseGeminiPath(r.URL.Path); ok {
		// Google puts the model in the path, not the body. It is the routing
		// key before any account is leased; the body keeps its own fields.
		rec.Model, rec.Stream = gmodel, gstream
	}
	if rec.Provider == config.ProviderFactory {
		trusted := cfg.Factory.EffectiveAmpSkipPromptRewrite() && factory.IsAmpClient(r.Header)
		rec.factoryPlan, err = prepareFactoryFor(cfg, r.URL.Path, body, trusted)
		if err != nil {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, 400, "invalid_request_error", "factory_model_protocol", err.Error(), 0)
			finish(400, "failed")
			return
		}
		rec.factoryPlan.session, rec.factoryPlan.messageID, rec.factoryPlan.traceparent = s.factoryRequestIDs(cfg, r.Header, body)
		rec.Model = rec.factoryPlan.model
		if rec.factoryPlan.generate {
			rec.Stream = rec.factoryPlan.stream
			// Google answers :streamGenerateContent with a single JSON array
			// unless the caller adds alt=sse; keep that shape but stream it.
			if proto == "gemini" && rec.factoryPlan.stream {
				// Google answers without alt=sse with one JSON array. A client that
				// explicitly asked for event-stream (new-api forwards that header)
				// keeps the SSE shape it has always received here.
				accept := strings.ToLower(r.Header.Get("Accept"))
				rec.factoryPlan.arrayStream = !strings.EqualFold(r.URL.Query().Get("alt"), "sse") &&
					!strings.Contains(accept, "text/event-stream")
			}
		}
	}
	if rec.Provider == config.ProviderTokenHarbor && rec.Model == "" {
		rec.ErrorCategory = "request"
		writeLocalError(w, proto, 400, "invalid_request_error", "invalid_model", "TokenHarbor requires an explicit nonempty model for Pass enforcement", 0)
		finish(400, "failed")
		return
	}
	if config.IsMistralFamily(rec.Provider) {
		if rec.Model == "" {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, 400, "invalid_request_error", "invalid_model", "Provide a nonempty model.", 0)
			finish(400, "failed")
			return
		}
		// Mistral Responses is stateless: never silently drop server-side
		// continuation/storage fields or pick a different owner for them.
		if strings.HasPrefix(r.URL.Path, "/v1/responses") && (obj["previous_response_id"] != nil || obj["store"] != nil && obj["store"] != false) {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, 400, "invalid_request_error", "stateless_responses", "This Responses endpoint is stateless; send full history in input, omit previous_response_id and use store=false", 0)
			finish(400, "failed")
			return
		}
	}
	rec.Stream, _ = obj["stream"].(bool)
	if gmodel, gstream, ok := factory.ParseGeminiPath(r.URL.Path); ok {
		// The plan may have resolved a virtual model (auto); keep its concrete
		// routing key instead of putting the path token back.
		rec.Model, rec.Stream = gmodel, gstream
		if rec.factoryPlan != nil && rec.factoryPlan.model != "" {
			rec.Model = rec.factoryPlan.model
		}
	}
	if !config.IsOpenCode(rec.Provider) && rec.Provider != config.ProviderTokenHarbor && rec.Provider != config.ProviderTencentCloudMaaS && !config.IsMistralFamily(rec.Provider) && rec.Provider != config.ProviderOllama && !config.NativeGateway(rec.Provider) {
		s.quota.NoteModel(rec.Model)
	} // OpenCode must not feed OpenDesign preflight coverage
	identityScope := ck.Group
	if config.StrictResponses(rec.Provider) || config.IsMistralFamily(rec.Provider) || config.NativeGateway(rec.Provider) || rec.Provider == config.ProviderALTAPI {
		identityScope += "\x00" + ck.ID
	}
	var ident Identity
	cacheAffinity := ""
	tcmaasSessionTrackKey, tcmaasBaseSessionID := "", ""
	if rec.Provider == config.ProviderOpenCodeGo {
		ident, cacheAffinity, rec.CacheHintSource = s.goIdentity(cfg, identityScope, r.Header, obj)
		ident.UpstreamSession = s.goUpstreamSession(cfg, identityScope, r.Header, obj, ident)
		if ident.UpstreamSession == "" {
			if cacheAffinity != "" {
				ident.UpstreamSession = "apb-" + cacheAffinity
			} else {
				ident.UpstreamSession = "apb-" + s.fingerprint(identityScope, "go-req", rid)
			}
		}
		rec.ClientFamily = goClientFamily(r.Header, obj)
		rec.CacheControl = bytes.Contains(body, []byte(`"cache_control"`))
	} else if rec.Provider == config.ProviderTencentCloudMaaS {
		tcPlan := s.tencentCloudMaaSIdentity(cfg, identityScope, r.Header, obj, rid)
		ident, cacheAffinity, rec.CacheHintSource = tcPlan.ident, tcPlan.cacheAffinity, tcPlan.cacheHintSource
		if tcPlan.promptCacheKey != "" {
			rec.CacheKeyHash = s.fingerprint(identityScope, "tcmaas-cklog", tcPlan.promptCacheKey)[:12]
		}
		tcmaasSessionTrackKey, tcmaasBaseSessionID = tcPlan.sessionTrackKey, tcPlan.baseSessionID
		rec.ClientFamily = goClientFamily(r.Header, obj)
		rec.CacheControl = bytes.Contains(body, []byte(`"cache_control"`))
		if tcmaasJSONBody && cfg.TencentCloudMaaS.EffectiveInjectPromptCacheKey() && !tcPlan.hasBodyCacheKey && tcPlan.promptCacheKey != "" {
			if r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/responses" || (r.URL.Path == "/v1/messages" && cfg.TencentCloudMaaS.InjectPromptCacheKeyOnMessages) {
				body = injectTencentCloudPromptCacheKey(body, tcPlan.promptCacheKey)
			}
		}
	} else if rec.Provider == config.ProviderTokenHarbor || rec.Provider == config.ProviderFactory {
		rec.ClientFamily = goClientFamily(r.Header, obj)
		if rec.factoryPlan != nil && rec.factoryPlan.trustedPrompt {
			rec.ClientFamily = "amp" // prompt adapters skipped for this request
		}
		// Record which session headers the client actually sent: a request that
		// bound by conversation fingerprint should say so, and the console shows
		// these candidates in its request-header view.
		if states := sessionHeaderCandidates(cfg, r.Header); len(states) > 0 {
			rec.ClientSessionHeaderStatus = states
		}
		ident = s.tokenHarborIdentity(cfg, identityScope, r.Header, obj)
		// Gemini has no messages/input history for the shared fallback; use
		// its first system/user text so a conversation still sticks.
		if rec.Provider == config.ProviderFactory && rec.factoryPlan != nil && rec.factoryPlan.generate && ident.Fingerprint == "" {
			if stable := stableConversation(obj); stable != "" {
				ident = Identity{Source: "message_hmac", KeyType: "message_hmac", Confidence: "fallback", Fingerprint: s.fingerprint(identityScope, "gemini", stable)}
			}
		}
	} else if config.IsMistralFamily(rec.Provider) {
		ident = s.mistralIdentity(cfg, identityScope, r.Header, obj)
		rec.ClientFamily = goClientFamily(r.Header, obj)
	} else if rec.Provider == config.ProviderALTAPI {
		ident = s.sessionFirstIdentity(cfg, identityScope, r.Header, obj, []string{"X-Prompt-Cache-Key", "Prompt-Cache-Key"}, claudeUserSession)
	} else {
		ident = s.identity(cfg, identityScope, r.Header, obj)
	}
	stateful := config.StrictResponses(rec.Provider) && lookup(obj, "previous_response_id") != ""
	routeGroup := ck.Group
	fallbackGroup := cfg.OpenCode.FallbackGroup(rec.Provider)
	usedFallback := false
	if config.IsOpenCode(rec.Provider) && fallbackGroup != "" && ident.Fingerprint != "" {
		if id, ok := s.pool.BoundAccount(ident.Fingerprint); ok {
			if a, ok := rootCfg.Account(id); ok && (a.Group == ck.Group || a.Group == fallbackGroup) {
				routeGroup = a.Group
				usedFallback = routeGroup != ck.Group
				cfg = rootCfg.ForProvider(a.Provider)
			}
		}
	}
	rec.SessionSource, rec.AffinityKeyType, rec.AffinityConfidence = ident.Source, ident.KeyType, ident.Confidence
	rec.cacheRange = s.newCacheRangeRequest(cfg, rec.Provider, rec.Model, identityScope, ident, obj)
	if config.IsMistralFamily(rec.Provider) {
		cacheKey, cacheSource := mistralRequestCacheKey(cfg, r.Header, ident)
		rec.mistralLayoutScope = s.mistralLayouts.scope(cfg, ck, ident, rec.Model, r.URL.Path)
		if rec.mistralLayoutScope != "" {
			rec.MistralLayout = &mistralLayoutLog{}
		}
		// Prepared here, on the payload, so the plan-key marker belongs to the
		// body that audit/detail and every attempt see: a retry reuses the same
		// prepared bytes. In chat-key mode the account is not chosen yet, so the
		// attempt appends it instead (same append-only field, same bytes).
		planKey := planKeyTemplate(cfg)
		var generatedCacheKey string
		var planKeyInjected bool
		body, generatedCacheKey, planKeyInjected, err = prepareMistralRequestWithLayout(body, r.URL.Path, cacheKey, s.mistralLayouts, rec.mistralLayoutScope, rec.MistralLayout, planKey)
		if err == nil && rec.mistralLayoutScope != "" {
			w.Header().Set("X-Conversation-Layout", rec.MistralLayout.header())
		}
		if err != nil {
			rec.ErrorCategory = "request"
			writeLocalError(w, proto, 400, "invalid_request_error", "invalid_request", mistralPublicRequestMessage(err), 0)
			finish(400, "failed")
			return
		}
		if planKeyInjected {
			rec.MistralPlanKey = true
		}
		if generatedCacheKey != "" {
			detailIdentities = append(detailIdentities, generatedCacheKey)
			rec.CacheHintSource = cacheSource
		}
		finalKey := generatedCacheKey
		if raw, exists := obj["prompt_cache_key"]; exists {
			finalKey, _ = raw.(string)
		}
		finalKey = strings.TrimSpace(finalKey)
		rec.mistralCacheKey = &finalKey
		rec.cacheAudit = s.mistralAudit.begin(rec, ident, reqBody, body, time.Now())
		if len(body) > 0 && (len(reqBody) == 0 || &body[0] != &reqBody[0]) {
			if !inputBuffer.reserve(int64(cap(body))) {
				rec.ErrorCategory = "gateway-buffer-limit"
				writeLocalError(w, proto, 429, "rate_limit_error", "gateway_buffer_limit", "gateway prepared input buffer budget is full; upstream was not contacted", 1)
				finish(429, "failed")
				return
			}
		}
		rec.MistralTiming.PrepareUs = mistralElapsed(mistralPrepareStart, time.Now())
	}

	owner, ownerErr := s.readRequestOwner(cfg, ck, rec.Model, r.URL.Path, r.Header, time.Now())
	if ownerErr != nil {
		rec.ErrorCategory = "request-owner"
		writeLocalError(w, proto, 409, "invalid_request_error", "request_owner_unavailable", errRequestOwner.Error(), 0)
		finish(409, "failed")
		return
	}
	if owner.token != "" {
		detailIdentities = append(detailIdentities, owner.token)
	}
	pinnedAccount := ""
	if owner.enabled {
		rec.RequestOwner = "start"
		if owner.claims != nil {
			pinnedAccount = owner.claims.Account
			rec.RequestOwner = "pinned"
		}
	}
	excluded := map[string]bool{}
	if config.IsOpenCode(rec.Provider) {
		s.addUnhealthyOpenCodeProxies(cfg, ck.Group, fallbackGroup, excluded)
	}
	// triedAccounts and firstAccount track whether one conversation's history
	// was handed to a second account (see CrossAccount on requestLog).
	triedAccounts := map[string]bool{}
	firstAccount := ""
	var last *attemptResult
	strippedTools := 0
	tcmaasSessionRebuilds := 0
	maxAttempts := rootCfg.ForProvider(keyPool(rootCfg, ck)).Routing.MaxAccounts
	if owner.enabled {
		maxAttempts = 1
	} // Owner mode never sweeps accounts after failure.
	for i := 0; i < maxAttempts; i++ {
		if !s.cfg.Get().PoolEnabled(rec.Provider) {
			if last != nil {
				break
			}
			rec.ErrorCategory = "provider-disabled"
			writeLocalError(w, proto, 503, "api_error", "pool_disabled", "this account pool is disabled", 0)
			finish(503, "failed")
			return
		}
		wait := time.Duration(cfg.Routing.ConcurrencyWaitMs) * time.Millisecond
		maxWaiters := 0
		if config.IsMistralFamily(rec.Provider) {
			maxWaiters = cfg.Mistral.EffectivePerformance().MaxWaitingRequests
			if maxWaiters == 0 {
				wait = 0
			}
		}
		if i > 0 {
			wait = 0
		} // switches never queue behind the first attempt
		var admissionStart time.Time
		if rec.MistralTiming != nil {
			admissionStart = time.Now()
		}
		var maxBound int
		var deprioritized map[string]bool
		if rec.Provider == config.ProviderMistralVIP {
			maxBound = cfg.Mistral.EffectiveMaxSessionsPerAccount()
			if q := rec.cacheRange; q != nil && q.trackDrops {
				deprioritized = s.mistralCacheRange.deprioritized(time.Duration(max(q.settings.WindowMin, 1))*time.Minute, time.Now())
			}
		}
		lease, err := s.pool.Acquire(r.Context(), cfg, pool.Request{
			PinnedAccountID: pinnedAccount,
			Group:           routeGroup, Model: rec.Model, RequestID: rid,
			Affinity: ident.Fingerprint, CacheAffinity: cacheAffinity, Explicit: ident.Confidence == "explicit", ClientKeyID: ck.ID,
			Excluded: excluded, Wait: wait, MaxWaiters: maxWaiters,
			RequireBinding: stateful, PreserveBinding: config.StrictResponses(rec.Provider) && (rec.Provider != config.ProviderFactory || stateful),
			MaxBoundSessions: maxBound, Deprioritized: deprioritized,
		})
		if !admissionStart.IsZero() {
			us := time.Since(admissionStart).Microseconds()
			if rec.MistralTiming.AdmissionUs == nil {
				rec.MistralTiming.AdmissionUs = &us
			} else {
				*rec.MistralTiming.AdmissionUs += us
			}
		}
		if err != nil {
			if r.Context().Err() != nil {
				finish(499, "client_cancelled")
				return
			}
			var unavailable *pool.UnavailableError
			if !stateful && !usedFallback && fallbackGroup != "" && errors.As(err, &unavailable) {
				routeGroup = fallbackGroup
				usedFallback = true
				cfg = rootCfg.ForProvider(rootCfg.GroupPool(routeGroup))
				i-- // no account or RPM permit was acquired; still bounded by one fallback group
				continue
			}
			if last != nil {
				break // nobody else to switch to: answer with the last failure
			}
			var ce *pool.CapacityError
			var ue *pool.UnavailableError
			var be *pool.BindingError
			switch {
			case errors.As(err, &be):
				rec.ErrorCategory = "stateful_binding"
				writeLocalError(w, proto, http.StatusConflict, "invalid_request_error", "stateful_binding_unavailable", be.Error(), 0)
				finish(http.StatusConflict, "failed")
			case errors.As(err, &ce):
				ra := ceilSeconds(ce.RetryAfter)
				rec.ErrorCategory, rec.BlockedBy, rec.RetryAfter = "capacity", ce.BlockedBy, &ra
				writeLocalError(w, proto, http.StatusTooManyRequests, "rate_limit_error", "pool_capacity", "all upstream accounts are busy, retry later", ra)
				finish(http.StatusTooManyRequests, "failed")
			case errors.As(err, &ue) && ue.RetryAfter > 0:
				// every account is only cooling down or out of a spend window: a retryable 429, not a 503
				ra := ceilSeconds(ue.RetryAfter)
				rec.ErrorCategory, rec.BlockedBy, rec.RetryAfter = "unavailable", "cooldown", &ra
				if rec.Provider == config.ProviderOpenCodeGo && (ue.Reason == "policy-paused" || ue.Details["policy-paused"] == sumCounts(ue.Details)) {
					rec.ErrorCategory, rec.BlockedBy = "policy", "policy"
				}
				writeLocalError(w, proto, http.StatusTooManyRequests, "rate_limit_error", "pool_cooling_down", "all upstream accounts are cooling down or out of quota for this model, retry later", ra)
				finish(http.StatusTooManyRequests, "failed")
			case errors.As(err, &ue) && ue.Details["not-entitled"] > 0 && ue.Details["not-entitled"] == sumCounts(ue.Details):
				rec.ErrorCategory, rec.BlockedBy = "unavailable", "not-entitled"
				msg := "model " + rec.Model + " is not included in any upstream account's plan"
				if config.IsMistralFamily(rec.Provider) {
					msg = "The requested model is not included in any upstream account's plan."
				}
				writeLocalError(w, proto, http.StatusServiceUnavailable, "api_error", "model_not_entitled", msg, 0)
				finish(http.StatusServiceUnavailable, "failed")
			case errors.As(err, &ue):
				rec.ErrorCategory, rec.BlockedBy = "unavailable", "unavailable"
				writeLocalError(w, proto, http.StatusServiceUnavailable, "api_error", "pool_unavailable", "no upstream account is available ("+ue.Reason+")", 0)
				finish(http.StatusServiceUnavailable, "failed")
			default:
				writeLocalError(w, proto, http.StatusServiceUnavailable, "api_error", "pool_unavailable", "no upstream account is available", 0)
				finish(http.StatusServiceUnavailable, "failed")
			}
			return
		}
		d := lease.Decision
		acct := lease.Account
		if !s.cfg.Get().PoolEnabled(acct.Provider) {
			lease.Release()
			if last != nil {
				break
			}
			rec.ErrorCategory = "provider-disabled"
			writeLocalError(w, proto, 503, "api_error", "pool_disabled", "this account pool was disabled while waiting", 0)
			finish(503, "failed")
			return
		}
		if config.IsOpenCode(acct.Provider) {
			rec.Provider = acct.Provider
			rec.Selector = cfg.Routing.Strategy
		}
		if i == 0 {
			rec.BindingResult = d.BindingResult
			rec.CacheAffinityResult = d.CacheResult
		}
		// Conversation continuity: a request that names a conversation and then
		// switches accounts splits that one conversation across two Perch
		// identities. Track it per request so the log shows a pool that handed
		// a chat to a second account instead of only showing a switch count.
		if ident.Fingerprint != "" {
			if _, seenAccount := triedAccounts[acct.ID]; !seenAccount {
				triedAccounts[acct.ID] = true
				rec.Conversations = len(triedAccounts)
				if firstAccount == "" {
					firstAccount = acct.ID
				} else {
					rec.CrossAccount = true
					rec.CrossAccountFrom = firstAccount
				}
			}
		}
		if len(rec.Workflow) < 4 {
			order := d.Order
			if len(order) > 8 {
				order = order[:8]
			}
			rec.Workflow = append(rec.Workflow, workflowDecision{Account: acct.ID, Reason: d.Reason, Binding: d.BindingResult, Overflow: d.Overflow, Order: order})
		}
		rec.AccountID, rec.AccountName, rec.SelectionReason, rec.Overflow = acct.ID, acct.Name, d.Reason, d.Overflow
		rec.Proxy = egressLabel(acct.ProxyURL)
		if acct.Provider == config.ProviderFactory && acct.FactoryRefreshToken != "" {
			next, terr := s.factoryAccountToken(r.Context(), cfg, acct)
			if terr != nil {
				lease.Release()
				excluded[acct.ID] = true
				s.pool.Cooldown(acct.ID, "", time.Now().Add(time.Minute), 401, "factory-oauth-refresh", "factory-oauth-refresh")
				rec.Attempts = append(rec.Attempts, attemptLog{Account: acct.ID, AccountName: acct.Name, Status: 401, Egress: egressLabel(acct.ProxyURL), Terminal: "auth"})
				last = &attemptResult{kind: outFailed, status: 401, terminal: "auth", category: "auth", contentType: "application/json", body: []byte(`{"error":{"message":"Factory OAuth token refresh failed","type":"authentication_error"}}`)}
				if i+1 >= maxAttempts {
					break
				}
				continue
			}
			acct, lease.Account = next, next
		}

		if owner.enabled {
			token, ownerErr := s.ownerForLease(s.cfg.Get(), cfg, ck, rec.Model, acct, owner, time.Now())
			if ownerErr != nil {
				lease.Release()
				rec.ErrorCategory = "request-owner"
				writeLocalError(w, proto, 409, "invalid_request_error", "request_owner_unavailable", errRequestOwner.Error(), 0)
				finish(409, "failed")
				return
			}
			w.Header().Set(requestOwnerHeader, token)
		}
		if q := rec.cacheRange; q != nil {
			q.account, q.bindingHit = acct.ID, d.BindingResult == "hit"
		}
		res = s.attempt(w, r, cfg, lease, body, proto, rec, i+1, start, identityScope, ident, detailIdentities)
		res.privateIdentities = detailIdentities
		if config.IsMistralFamily(rec.Provider) && len(rec.upstreamIdentities) > 0 {
			res.privateIdentities = rec.upstreamIdentities
		}
		if (rec.Provider == config.ProviderTokenHarbor || config.NativeGateway(rec.Provider)) && (res.kind == outFailed || res.result == "failed") {
			s.thFailureDetail(cfg, rec, r, body, res, i)
		}
		lease.Release()
		if res.mistralTiming != nil && res.upstreamStream {
			res.mistralTiming.log.LastEventReadUs = mistralElapsed(start, res.upstreamLast)
		}
		att := attemptLog{Account: acct.ID, AccountName: acct.Name, Status: res.status, Ms: res.ms, Egress: "direct", EgressIP: res.egressIP, Terminal: res.terminal,
			MistralTiming: res.mistralTiming.snapshot()}
		if acct.ProxyURL != "" {
			att.Egress = "proxy"
		}
		if res.upstreamStatus != 0 {
			us := res.upstreamStatus
			att.UpstreamStatus = &us
		}
		switch res.kind {
		case outDelivered:
			rec.UpstreamRequestID = upstreamRequestID(res.header, acct.Provider)
			rec.Attempts = append(rec.Attempts, att)
			if res.result == "success" {
				if acct.Provider == config.ProviderOpenCodeGo || acct.Provider == config.ProviderTencentCloudMaaS {
					s.pool.RememberCache(cfg, cacheAffinity, acct.ID, rec.Model)
				}
				s.pool.Sample(acct.ID, true)
				s.pool.Succeeded(cfg, acct.ID, rec.Model)
			} else {
				if !res.evaluated {
					s.pool.Sample(acct.ID, false)
				}
				rec.ErrorCategory = res.category
			}
			var tok int64
			for _, p := range []*int64{res.usage.in, res.usage.out} {
				if p != nil {
					tok += *p
				}
			}
			s.pool.AddTokens(acct.ID, tok)
			finish(res.status, res.result)
			return
		case outCancelled:
			rec.Attempts = append(rec.Attempts, att)
			res.status = 499
			finish(499, "client_cancelled")
			return
		}
		ev := s.evaluate(cfg, acct, rec.Model, res, rid, i, rec.ClientKeyID, rec.ClientKeyName)
		att.Action, att.RuleID = ev.action, ev.ruleID
		rec.Attempts = append(rec.Attempts, att)
		last = res
		if !config.IsOpenCode(rec.Provider) && rec.Provider != config.ProviderTokenHarbor && rec.Provider != config.ProviderTencentCloudMaaS && !config.IsMistralFamily(rec.Provider) && !config.NativeGateway(rec.Provider) && res.status == http.StatusBadRequest && strippedTools < 3 {
			// the upstream refuses a hosted tool (e.g. web_search) on this route:
			// drop that tool type and ask the same account again
			if nb, ok := stripUnsupportedTool(body, res.body); ok {
				body = nb
				strippedTools++
				i--
				continue
			}
		}
		if acct.Provider == config.ProviderTencentCloudMaaS && cfg.TencentCloudMaaS.EffectiveInjectSessionHeader() && tcmaasSessionRebuilds < 1 && tcmaasSessionTrackKey != "" && tcmaasBaseSessionID != "" && isTencentCloudSessionExpired(res) {
			nextSess, _ := s.tcmaasSessions.rotate(tcmaasSessionTrackKey, tcmaasBaseSessionID, time.Now())
			ident.SessionHeader = nextSess
			tcmaasSessionRebuilds++
			i--
			continue
		}
		if stateful || !ev.switchAccount || i+1 >= maxAttempts {
			break
		}
		excluded[acct.ID] = true
		rec.Switched = true
	}
	res = last
	status := s.writeFailure(w, cfg, proto, rec.Provider, last, len(rec.Attempts))
	rec.ErrorCategory = last.category
	if status == http.StatusTooManyRequests {
		ra := ceilSeconds(last.retryAfter)
		rec.RetryAfter = &ra
	}
	finish(status, "failed")
}

var unsupportedToolRe = regexp.MustCompile(`unsupported_tool\][^"]*?unsupported \w+ tool type \\?"([A-Za-z0-9_.-]+)\\?"`)

// stripUnsupportedTool removes every tool of the type an upstream
// unsupported_tool 400 names from the request body. Clients such as Codex
// add hosted tools (web_search) that the chat route of non-OpenAI models
// rejects, while the rest of the request is fine.
func stripUnsupportedTool(body, errBody []byte) ([]byte, bool) {
	m := unsupportedToolRe.FindSubmatch(errBody)
	if m == nil {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return nil, false
	}
	var tools []json.RawMessage
	if json.Unmarshal(obj["tools"], &tools) != nil {
		return nil, false
	}
	kept := make([]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		var ty struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(t, &ty) == nil && ty.Type == string(m[1]) {
			continue
		}
		kept = append(kept, t)
	}
	if len(kept) == len(tools) {
		return nil, false
	}
	if len(kept) == 0 {
		delete(obj, "tools")
		delete(obj, "tool_choice")
		delete(obj, "parallel_tool_calls")
	} else {
		obj["tools"], _ = json.Marshal(kept)
	}
	nb, err := json.Marshal(obj)
	return nb, err == nil
}

// wrappedStatus finds a deterministic request error an upstream wrapped in
// a 5xx, so it is answered as the 400/422 it is and cools nothing down.
func wrappedStatus(lowerBody string) int {
	for _, m := range []string{"status code 422", `"status":422`, `"status": 422`, "unprocessable entity"} {
		if strings.Contains(lowerBody, m) {
			return 422
		}
	}
	for _, m := range []string{"invalid_request_error", "status code 400", `"status":400`, `"status": 400`, `"code":400`, "bad request", "invalid_argument"} {
		if strings.Contains(lowerBody, m) {
			return 400
		}
	}
	return 0
}

type evaluation struct {
	switchAccount bool
	action        string
	ruleID        string
}

// evaluate applies the error rules to a failed attempt that wrote nothing
// to the client, logs it, and says whether to switch accounts.
func (s *Server) evaluate(cfg *config.Config, acct config.Account, model string, res *attemptResult, rid string, idx int, keyID, keyName string) evaluation {
	now := time.Now()
	reason, truncated := res.mistralRejection.message, false
	if reason == "" {
		reasonBody := res.body
		if acct.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(acct.Provider) || config.NativeGateway(acct.Provider) {
			reasonBody, _ = thBodyPreview(reasonBody, res.privateIdentities, 16<<10)
		}
		reason, truncated = errorReason(cfg, reasonBody, res.contentType)
	}
	redacted := redactSecrets(cfg, clip(string(res.body), 16<<10))
	matchText := strings.ToLower(redacted)
	el := errorLog{TS: now.UTC(), RequestID: rid, AttemptIndex: idx, ClientKeyID: keyID, ClientKeyName: keyName, Provider: acct.Provider, AccountID: acct.ID, AccountName: acct.Name, Model: model,
		Status: res.status, Category: res.category, Terminal: res.terminal, Reason: reason, ReasonTruncated: truncated,
		MatchedBy: "default", HealthAction: "degrade", ResponseContentType: strings.SplitN(res.contentType, ";", 2)[0], ResponseBytes: len(res.body)}
	if config.IsMistralFamily(acct.Provider) {
		el.ResponseBodyTruncated = res.bodyTruncated
		el.MistralValidation = mistralValidationDetails(res.body)
	}
	if res.upstreamStatus != 0 {
		us := res.upstreamStatus
		el.UpstreamStatus = &us
	}
	if res.terminal != "upstream_http" && res.terminal != "upstream_envelope" {
		el.Reason = res.terminal + " error"
		if res.category == "proxy" {
			el.Reason = "proxy connection failed"
		}
		if detail := strings.TrimSpace(redactSecrets(cfg, clip(res.errDetail, 512))); detail != "" {
			el.Reason = el.Reason + ": " + detail
		}
	}
	if acct.Provider == config.ProviderOpenCodeGo {
		el.Egress = egressLabel(acct.ProxyURL)
		el.EgressIP = res.egressIP
		el.Origin = "transport"
		if res.upstreamStatus != 0 && (res.terminal == "upstream_http" || res.terminal == "upstream_envelope") {
			el.Origin = "upstream"
		}
		if res.terminal == "egress" || res.terminal == "policy_pause" || res.terminal == "compatibility" {
			el.Origin = "local"
		}
	}
	ev := evaluation{}
	sample := true
	switch res.terminal {
	case "upstream_http", "upstream_envelope":
		st := res.status
		if acct.Provider == config.ProviderFactory && factoryPolicyRefused(st, res.body, res.header) {
			res.downstreamStatus, res.ruleID, res.category = 403, "factory-policy", "policy"
			el.RuleID, el.RuleAction, el.HealthAction, el.MatchedBy, el.RetryDecision, el.Category = "factory-policy", rules.ActionIgnore, "none", "provider-policy", "stop", "policy"
			s.logs.Append("errors", el.TS, el)
			return ev
		}
		if acct.Provider == config.ProviderTokenHarbor && rules.IsTokenHarborSpendConfirmation(st, redacted) {
			res.ruleID, res.category = "tokenharbor-spend-confirmation", "spend-confirmation"
			el.RuleID, el.RuleAction, el.HealthAction, el.MatchedBy, el.RetryDecision, el.Category = res.ruleID, rules.ActionIgnore, "none", "provider-policy", "stop", res.category
			s.logs.Append("errors", el.TS, el)
			return ev
		}
		if config.IsOpenCode(acct.Provider) && (rules.IsOpenCodePolicyRefusal(st, redacted) || acct.Provider == config.ProviderOpenCodeGo && goPolicyRefusal(st, redacted)) {
			res.downstreamStatus, res.ruleID, res.category = 403, acct.Provider+"-policy-refusal", "policy"
			el.RuleID, el.RuleAction, el.HealthAction, el.MatchedBy, el.RetryDecision, el.Category = res.ruleID, rules.ActionIgnore, "none", "provider-policy", "stop", "policy"
			if acct.Provider == config.ProviderOpenCodeGo && cfg.OpenCode.GoPolicyCooldownSec > 0 {
				d := s.pauseGoPolicy(cfg, acct, redacted, res.ruleID)
				el.RuleAction = rules.ActionCooldown
				ms := d.Milliseconds()
				el.RetryAfterMs = &ms
			}
			s.logs.Append("errors", el.TS, el)
			return ev
		}
		if st >= 500 {
			if ws := wrappedStatus(matchText); ws != 0 {
				res.status, res.wrapped, res.category = ws, true, "request"
				el.Status, el.MatchedBy, el.HealthAction, el.Category = ws, "wrapped-request-error", "none", "request"
				if acct.Provider != config.ProviderX50 || cfg.X50.ErrorsEnabled() {
					s.logs.Append("errors", el.TS, el)
				}
				return ev
			}
		}
		errRules, retRules := cfg.RulesFor(acct.Provider)
		if acct.Provider == config.ProviderPerch {
			errRules = rules.PerchErrorRules(errRules)
		}
		ruleMatch, ruleText := matchText, redacted
		if config.IsMistralFamily(acct.Provider) {
			ruleMatch, ruleText = mistralRuleText(matchText), mistralRuleText(redacted)
		}
		retry := rules.MatchRetry(retRules, st, ruleMatch, res.header)
		if retry != nil {
			el.RetryRuleID, el.RetryDecision = retry.ID, retry.Decision
		}
		rule := rules.MatchError(errRules, st, ruleText, res.header)
		if acct.Provider != config.ProviderTencentCloudMaaS {
			if c, r := membershipLimits(matchText); c > 0 || r > 0 {
				s.pool.Learn(acct.ID, c, r)
			}
		}
		if rule == nil {
			if st >= 400 && st < 500 && st != 401 && st != 402 && st != 403 && st != 429 {
				sample, el.HealthAction = false, "none" // the request's fault, not the account's
				res.category = "request"
				el.Category = "request"
			}
		} else {
			el.MatchedBy, el.RuleID, el.RuleScope, el.RuleAction = "rule", rule.ID, rule.Scope, rule.Action
			ev.action, ev.ruleID = rule.Action, rule.ID
			res.downstreamStatus, res.ruleID = rule.DownstreamStatus, rule.ID
			res.mistralCapacity = config.IsMistralFamily(acct.Provider) && rule.ID == "mistral-backend-out-of-capacity" && rule.Scope == rules.ScopeModel && rule.Action == rules.ActionIgnore
			switch rule.Action {
			case rules.ActionIgnore:
				sample, el.HealthAction = false, "none"
			case rules.ActionSwitchAccount:
				sample, el.HealthAction = false, "none"
				ev.switchAccount = true
				res.accountScoped = rule.Scope == rules.ScopeAccount
			case rules.ActionCooldown:
				if config.IsMistralFamily(acct.Provider) && (rule.ID == "mistral-tier-not-allowed" || rule.ID == mistralKeyScopeRule) && rule.Scope == rules.ScopeModel {
					// A model's subscription qualification says nothing about
					// this key's health or eligibility for other models.
					sample, el.HealthAction = false, "none"
				}
				if acct.Provider == config.ProviderFactory && rule.ID == "factory-model-id-rejected" && rule.Scope == rules.ScopeModel {
					// Factory refuses a model its org tier does not carry with the
					// wording it uses for a typo. The account answers every other
					// model the tier has, so this is not a health signal.
					sample, el.HealthAction = false, "none"
				}
				// what the cooldown covers: the account, one model, or a funding class
				target, class := "account", ""
				switch {
				case rule.Scope == rules.ScopeFunding && model != "":
					class = s.pool.Class(cfg, model)
					switch class {
					case "plan":
						target = "account" // windows, 套餐模型额度 and wallet all empty
					case "package":
						target = "class"
					default:
						target = "model"
					}
				case rule.Scope == rules.ScopeModel && model != "":
					target = "model"
				}
				strikes := 1
				if rule.Reset != nil && rule.Reset.Escalate {
					key := "account"
					switch target {
					case "class":
						key = class
					case "model":
						key = "model:" + model
					default:
						if class == "plan" {
							key = "plan"
						}
					}
					strikes = s.pool.Strike(acct.ID, key)
				}
				var budget rules.ResetBudget
				if config.IsMistralFamily(acct.Provider) && rule.Reset != nil && rule.Reset.BudgetReset {
					// Cool to the workspace's own api_budget reset. Reading the
					// snapshot here costs nothing; a key that has never read a
					// budget leaves it zero and the rule's fallback applies.
					snapshot := s.quota.Get(acct.ID)
					if snapshot != nil && snapshot.Mistral != nil {
						budget.Reset = snapshot.Mistral.ApiBudgetReset()
					}
					// A 402/2303 comes from an empty window, which the last
					// read may predate: read again so the console shows the
					// full budget rather than the old percentage.
					s.quota.Refresh(acct.ID)
				}
				d := rules.CooldownFor(rule, res.header, redacted, now, strikes, budget)
				if acct.Provider == config.ProviderFactory && rule.ID == "factory-funding" {
					// A 402 is a window that is spent, not a transient limit: read
					// the reset Factory named and refresh the snapshot so the
					// console shows the full window instead of our guess.
					s.quota.Refresh(acct.ID)
					if until, ok := factoryQuotaReset(matchText, now); ok {
						if d = until.Sub(now); d < time.Second {
							d = time.Second
						}
					}
				}
				ms := d.Milliseconds()
				el.RetryAfterMs = &ms
				el.RuleScope = rule.Scope + ":" + target
				res.retryAfter = d
				switch target {
				case "model":
					s.pool.Cooldown(acct.ID, model, now.Add(d), st, rule.ID, rule.ID)
					if config.IsMistralFamily(acct.Provider) && rule.ID == mistralKeyScopeRule {
						el.PeersCooled = s.coolMistralKeyScopePeers(cfg, acct, model, now.Add(d), st, rule.ID)
					}
				case "class":
					s.pool.ClassCooldown(acct.ID, class, now.Add(d), st, rule.ID, rule.ID)
				default:
					s.pool.Cooldown(acct.ID, "", now.Add(d), st, rule.ID, rule.ID)
					res.accountScoped = true
				}
				ev.switchAccount = true
			case rules.ActionHardQuarantine:
				s.pool.Quarantine(acct.ID, st, rule.ID, rule.ID)
				if acct.Provider == config.ProviderPerch && rule.ID == "perch-banned" {
					if err := s.saveMetadata(true); err != nil {
						s.logf("failed to persist banned quarantine for %s: %v", acct.ID, err)
					}
				}
				res.accountScoped = true
				ev.switchAccount = true
			}
			if rule.RefreshQuota {
				if acct.Provider == config.ProviderX50 {
					s.quota.RefreshSession(acct.ID)
				} else {
					s.quota.Refresh(acct.ID)
				}
			}
		}
		if st == 401 {
			ev.switchAccount = true
			res.accountScoped = true
		}
		// Legacy pools let account cooldown/quarantine override a stop rule.
		// Native-chat pools and ALTAPI apply health actions but honor an
		// explicit stop: a rate limit/challenge must not trigger key rotation.
		//
		// Factory keeps that honor for account-scope refusals, but a MODEL-scope
		// cooldown there says "this account's org tier has no such model"
		// (measured 2026-11-24: a pro_plus org answers 400 "Invalid model ID in
		// request body" for gemini-4-*, a team org serves it). Another account
		// can serve the request, so that one refusal must not stop the switch.
		modelEntitlement := acct.Provider == config.ProviderFactory && rule != nil &&
			rule.Scope == rules.ScopeModel && rule.Action == rules.ActionCooldown
		if retry != nil && ((config.NativeGateway(acct.Provider) && !modelEntitlement) || acct.Provider == config.ProviderALTAPI || !(rule != nil && (rule.Action == rules.ActionCooldown || rule.Action == rules.ActionHardQuarantine))) {
			ev.switchAccount = false
		} else if retry != nil {
			el.RetryDecision = "overridden-by-error-rule"
		}
	case "compatibility", "egress", "policy_pause", "incomplete_stream", "resource_limit":
		sample, el.HealthAction = false, "none"
	case "timeout":
		if config.StrictResponses(acct.Provider) || config.IsMistralFamily(acct.Provider) || config.NativeGateway(acct.Provider) {
			ev.switchAccount = !res.sent.Load()
			sample, el.HealthAction = false, "none"
		}
	case "proxy", "network":
		// never sent: another account can take it without double billing
		ev.switchAccount = !res.sent.Load()
		if (config.StrictResponses(acct.Provider) || config.IsMistralFamily(acct.Provider) || config.NativeGateway(acct.Provider)) && res.category == "proxy" {
			sample, el.HealthAction = false, "none"
		}
	}
	if sample {
		s.pool.Sample(acct.ID, false)
	}
	if res.retryAfter == 0 && res.header != nil {
		if v := res.header.Get("Retry-After"); v != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				res.retryAfter = time.Duration(n) * time.Second
			}
		}
	}
	if res.committed {
		ev.switchAccount = false
	}
	el.Switched = ev.switchAccount
	if acct.Provider != config.ProviderX50 || cfg.X50.ErrorsEnabled() {
		s.logs.Append("errors", el.TS, el)
	}
	return ev
}

// writeFailure answers the client for a request whose last attempt failed
// before writing anything. Account problems never reach the client as
// 401/402/403: a relay such as new-api would disable the whole channel.
func (s *Server) writeFailure(w http.ResponseWriter, cfg *config.Config, proto, provider string, res *attemptResult, attempts int) int {
	w.Header().Set("X-Attempts", strconv.Itoa(attempts))
	if (res.ruleID == "mistral-service-unavailable" || res.mistralCapacity) && res.header != nil {
		if hint := res.header.Get("Retry-After"); hint != "" {
			w.Header().Set("Retry-After", hint)
		}
	}
	st := res.status
	switch {
	case res.ruleID == "tokenharbor-spend-confirmation":
		// The caller must see the actual approval prompt. Do not hide it behind
		// a generic account-unavailable error or rotate keys to avoid consent.
	case res.terminal == "timeout":
		writeLocalError(w, proto, http.StatusGatewayTimeout, "api_error", "upstream_timeout", "upstream timed out", 0)
		return http.StatusGatewayTimeout
	case res.terminal == "network" || res.terminal == "proxy":
		writeLocalError(w, proto, http.StatusBadGateway, "api_error", "upstream_connection_failed", "upstream connection failed", 0)
		return http.StatusBadGateway
	case provider == config.ProviderTencentCloudMaaS && (res.terminal == "upstream_http" || res.terminal == "upstream_envelope") && st > 0:
		// TokenHub acts as a direct passthrough proxy: preserve the exact
		// upstream status code, Retry-After header, and JSON error body.
		if res.header != nil {
			if hint := res.header.Get("Retry-After"); hint != "" {
				w.Header().Set("Retry-After", hint)
			}
		}
	case res.wrapped:
		// pass the deterministic request error through
	case res.downstreamStatus != 0:
		ds := res.downstreamStatus
		ra, typ, msg := 0, "api_error", "upstream account unavailable for this request"
		switch {
		case ds == http.StatusTooManyRequests:
			ra, typ, msg = ceilSeconds(res.retryAfter), "rate_limit_error", "upstream account limit reached, retry later"
		case ds == http.StatusBadGateway:
			msg = "upstream service unavailable"
		case ds == http.StatusForbidden && strings.Contains(res.ruleID, "policy-refusal"):
			typ, msg = "permission_error", "upstream policy refused this request; no account or egress replay was attempted"
		}
		code := strings.ReplaceAll(res.ruleID, "-", "_")
		if config.IsMistralFamily(provider) {
			code = strings.TrimPrefix(code, "mistral_")
			if code == "" || hasMistralErrorBrand([]byte(code)) {
				_, code, _ = mistralPublicUpstreamError(ds)
			}
		}
		writeLocalError(w, proto, ds, typ, code, msg, ra)
		return ds
	case st == 401 || st == 403:
		writeLocalError(w, proto, http.StatusBadGateway, "api_error", "upstream_account_auth_failed", "upstream account authentication failed", 0)
		return http.StatusBadGateway
	case st == 429:
		ra := ceilSeconds(res.retryAfter)
		code, msg := "upstream_rate_limited", "upstream is rate limited, retry later"
		if res.mistralCapacity {
			// Keep the original service hint, including HTTP dates, rather
			// than replacing a missing/unknown reset with an invented 1s.
			ra = 0
			code, msg = "upstream_backend_out_of_capacity", "upstream model backend is out of capacity, retry later"
		}
		writeLocalError(w, proto, http.StatusTooManyRequests, "rate_limit_error", code, msg, ra)
		return http.StatusTooManyRequests
	case st == 402 || (res.accountScoped && st >= 400 && st < 500):
		writeLocalError(w, proto, http.StatusServiceUnavailable, "api_error", "upstream_account_unavailable", "upstream account temporarily unavailable", 0)
		return http.StatusServiceUnavailable
	case res.mistralRejection.code != "":
		writeLocalError(w, proto, st, "invalid_request_error", res.mistralRejection.code, res.mistralRejection.message, 0)
		return st
	}
	if config.IsMistralFamily(provider) && hasMistralErrorBrand(res.body) {
		typ, code, msg := mistralPublicUpstreamError(st)
		writeLocalError(w, proto, st, typ, code, msg, 0)
		return st
	}
	ct := res.contentType
	if ct == "" || res.terminal == "upstream_envelope" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(st)
	_, _ = w.Write([]byte(redactSecrets(cfg, string(res.body))))
	return st
}

// ---- upstream attempt ----

var skipRequestHeaders = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true, "proxy-authorization": true, "proxy-connection": true,
	"te": true, "trailer": true, "transfer-encoding": true, "upgrade": true, "host": true, "content-length": true,
	"authorization": true, "x-api-key": true, "api-key": true, "x-goog-api-key": true, "cookie": true,
	"accept-encoding": true, "forwarded": true, "x-real-ip": true, "true-client-ip": true, "x-request-id": true,
	// Every other spelling a reverse proxy or CDN uses to describe the
	// downstream peer. The upstream must see our egress, never the client's
	// address, so these are dropped by name rather than by prefix.
	"x-client-ip": true, "client-ip": true, "x-originating-ip": true, "x-cluster-client-ip": true,
	"x-remote-ip": true, "x-remote-addr": true, "x-host": true, "via": true, "x-proxyuser-ip": true,
	"fastly-client-ip": true, "x-akamai-client-ip": true, "x-bluecoat-via": true, "x-hermes-client-ip": true,
	// More proxy/CDN spellings that carry the downstream peer address.
	"proxy-client-ip": true, "wl-proxy-client-ip": true, "http-client-ip": true,
	"x-true-ip": true, "x-envoy-external-address": true, "x-original-forwarded-for": true,
	"x-azure-clientip": true, "x-azure-socketip": true, "x-ms-client-ip": true,
}

func copyRequestHeaders(dst, src http.Header) {
	for k, vs := range src {
		lk := strings.ToLower(k)
		if lk == "x-apb-owner-token" || skipRequestHeaders[lk] || strings.HasPrefix(lk, "x-forwarded-") || strings.HasPrefix(lk, "cf-") ||
			strings.HasPrefix(lk, "x-original-") || strings.HasPrefix(lk, "x-envoy-") ||
			strings.HasPrefix(lk, "x-azure-") || strings.HasPrefix(lk, "x-ms-") ||
			strings.HasPrefix(lk, "x-proxy-") {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// completeBrowserHints fills in Sec-CH-UA, Accept-Language and the Sec-Fetch
// set when, and only when, the request already carries a browser User-Agent.
//
// Such a client contradicts itself otherwise: a Chrome User-Agent with no
// brand list, no language and no fetch metadata is not a browser sending an
// unusual header set, it is a program wearing a browser's name. Clients that
// identify themselves (Codex, Claude Code, OpenCode, the OpenAI and Anthropic
// SDKs) are left completely alone.
func completeBrowserHints(h http.Header) {
	ua := h.Get("User-Agent")
	if ua == "" || !strings.HasPrefix(ua, "Mozilla/") {
		return
	}
	if h.Get("Sec-Ch-Ua") != "" {
		// The caller already sent a coherent hint set; do not second-guess it.
		return
	}
	if egressid.ChromeMajor(ua) == "" {
		// A non-Chromium browser (Firefox, Safari) sends no client hints at
		// all, so adding them would be the contradiction. Only the fetch
		// metadata below applies to every browser.
		if h.Get("Sec-Fetch-Mode") == "" {
			h.Set("Sec-Fetch-Mode", "cors")
			h.Set("Sec-Fetch-Dest", "empty")
			h.Set("Sec-Fetch-Site", "cross-site")
		}
		return
	}
	if h.Get("Accept-Language") == "" {
		h.Set("Accept-Language", "en-US,en;q=0.9")
	}
	// An inference call is a fetch() from an application, never a navigation.
	if h.Get("Sec-Fetch-Mode") == "" {
		h.Set("Sec-Fetch-Mode", "cors")
		h.Set("Sec-Fetch-Dest", "empty")
		h.Set("Sec-Fetch-Site", "cross-site")
	}
	major := egressid.ChromeMajor(ua)
	brand := "Google Chrome"
	if strings.Contains(ua, "Edg/") {
		brand = "Microsoft Edge"
	}
	h.Set("Sec-Ch-Ua", egressid.BuildBrandList(ua, brand, major))
	if h.Get("Sec-Ch-Ua-Mobile") == "" {
		h.Set("Sec-Ch-Ua-Mobile", "?0")
	}
	if h.Get("Sec-Ch-Ua-Platform") == "" {
		switch {
		case strings.Contains(ua, "Windows NT"):
			h.Set("Sec-Ch-Ua-Platform", `"Windows"`)
		case strings.Contains(ua, "Macintosh"):
			h.Set("Sec-Ch-Ua-Platform", `"macOS"`)
		case strings.Contains(ua, "Linux"):
			h.Set("Sec-Ch-Ua-Platform", `"Linux"`)
		}
	}
}

func isProxyError(err error, proxyURL string) bool {
	if proxyURL == "" {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "proxyconnect" {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "proxyconnect") || strings.Contains(msg, "socks")
}

func (s *Server) attempt(w http.ResponseWriter, r *http.Request, cfg *config.Config, lease *pool.Lease, body []byte, proto string, rec *requestLog, attemptNo int, start time.Time, group string, ident Identity, privateIdentities []string) *attemptResult {
	acct := lease.Account
	res := &attemptResult{goRecord: rec, mistralLayout: s.mistralLayouts.capture(rec.mistralLayoutScope, rec.MistralLayout)}
	t0 := time.Now()
	defer func() { res.ms = time.Since(t0).Milliseconds() }()

	actx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var timedOut atomic.Bool
	limit := time.Duration(cfg.Routing.RequestSec) * time.Second
	if rec.Stream {
		limit = time.Duration(cfg.Routing.FirstEventSec) * time.Second
	}
	timer := time.AfterFunc(limit, func() { timedOut.Store(true); cancel() })
	defer timer.Stop()

	// Perch has no OpenAI-compatible endpoint: its one model-call proxy takes
	// Perch's own envelope and answers with Perch's own event stream. It is
	// served here, inside the same lease/retry/logging path every other pool
	// uses, so selection, cooldowns and the error rules all apply unchanged.
	if acct.Provider == config.ProviderPerch {
		return s.attemptPerch(w, r, cfg, lease, body, proto, rec, actx, res, &timedOut)
	}

	var ocFrom, ocTo opencode.Protocol
	if acct.Provider == config.ProviderTencentCloudMaaS {
		res.upstreamSession = ident.UpstreamSession
	}
	if acct.Provider == config.ProviderOpenCodeGo {
		res.upstreamSession = ident.UpstreamSession
		err := s.ensureGoEgress(actx, cfg, acct, false)
		eg := s.goEgressView(cfg, acct)
		rec.EgressStatus, rec.EgressIP, res.egressIP = eg.Status, eg.ObservedIP, eg.ObservedIP
		if err != nil {
			res.kind, res.status, res.terminal, res.category = outFailed, 503, "egress", "egress"
			if errors.Is(err, errGoPolicyPause) {
				res.status, res.terminal, res.category = 429, "policy_pause", "policy"
				res.retryAfter = time.Until(s.pool.PauseUntil(acct.ID, "opencode-go-policy-refusal"))
			}
			res.contentType = "application/json"
			res.body = []byte(`{"error":{"message":"fixed egress could not be verified; no direct fallback"}}`)
			if res.category == "policy" {
				res.body = []byte(`{"error":{"message":"Go policy pause active; no upstream was contacted"}}`)
			}
			return res
		}
	}
	if config.IsOpenCode(acct.Provider) {
		var err error
		ocFrom, ocTo, body, res.openCodeChatUsage, err = s.prepareOpenCode(cfg, acct, r.URL.Path, rec.Model, body)
		if err != nil {
			res.kind, res.status, res.terminal, res.category = outFailed, http.StatusBadRequest, "compatibility", "request"
			res.contentType = "application/json"
			res.body, _ = json.Marshal(map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "unsupported_compatibility", "message": err.Error()}})
			return res
		}
	}
	if acct.Provider == config.ProviderFactory && rec.factoryPlan != nil {
		ocFrom, ocTo, body = rec.factoryPlan.from, rec.factoryPlan.to, rec.factoryPlan.body
	}
	var sentOnce sync.Once
	markSent := func() { sentOnce.Do(func() { res.sent.Store(true); lease.MarkSent() }) }
	trace := &httptrace.ClientTrace{WroteHeaders: func() {
		// Partial body writes are uncertain too: once headers left the socket,
		// OpenCode must not replay a network failure on another account.
		if config.StrictResponses(acct.Provider) || config.IsMistralFamily(acct.Provider) || config.NativeGateway(acct.Provider) {
			markSent()
		}
	}, WroteRequest: func(i httptrace.WroteRequestInfo) {
		if i.Err == nil {
			markSent()
		}
	}}
	if config.IsMistralFamily(acct.Provider) {
		res.mistralTiming = newMistralAttemptTiming(start, r.URL.Path)
		res.mistralTiming.attach(trace)
		// Plan-key mode: a CHAT (Vibe) key needs the body-level call_source
		// that the first-party client sends, or the upstream bills the spent
		// developer API budget and answers 402 even with Vibe allowance left.
		// The decision is this attempt's account, so chat-key mode appends here,
		// after selection; all-keys mode already appended in prepare. An account
		// whose key type was never read is read once here rather than assumed.
		planKeyMode := planKeyTemplate(cfg)
		vibe := false
		if planKeyMode.Mode == config.MistralChatMetadataChatKey {
			vibe = s.mistralKeyIsVibe(actx, acct)
		}
		withPlanKey, applied := applyMistralPlanKey(body, r.URL.Path, planKeyMode, acct, vibe)
		body, res.mistralPlanKey = withPlanKey, applied
		if applied {
			rec.MistralPlanKey = true
		}
	}
	generate := rec.factoryPlan != nil && rec.factoryPlan.generate
	countTokens := rec.factoryPlan != nil && rec.factoryPlan.countTokens
	targetPath := strings.TrimPrefix(r.URL.Path, "/v1")
	if ocTo != "" {
		if config.IsOpenCode(acct.Provider) && ocTo == opencode.Gemini {
			upModel := s.quota.View(acct.ID).UpstreamModel(rec.Model)
			targetPath = opencode.GeminiPath(upModel, rec.Stream)
		} else {
			targetPath = opencode.Path(ocTo)
		}
	}
	// The protocol base is about the protocol the caller used. OpenCode's
	// protocol override re-points the request at a different endpoint of the
	// same family, but the pool's host only depends on what the client asked
	// for: a Model Studio Messages call must go to its Anthropic host, not to
	// the OpenAI-compatible one.
	protoForBase := proto
	if ocTo != "" {
		protoForBase = string(ocTo)
	}
	if generate {
		// Google's model/action path collapses to Factory's one generate
		// endpoint; the model travels in the body and alt=sse is a client
		// detail Factory does not take.
		targetPath, protoForBase = "/generate", "generate"
	}
	if countTokens {
		targetPath, protoForBase = "/countTokens", "generate"
	}
	target := cfg.InferenceBase(acct, protoForBase) + targetPath
	if r.URL.RawQuery != "" && !generate {
		target += "?" + r.URL.RawQuery
	}
	if acct.Provider == config.ProviderOpenCodeGo && ocTo == opencode.Messages {
		u, _ := url.Parse(target)
		q := u.Query()
		q.Set("beta", "true")
		u.RawQuery = q.Encode()
		target = u.String()
	}
	if config.IsOpenCode(acct.Provider) && ocTo == opencode.Gemini && ocFrom != opencode.Gemini && rec.Stream {
		u, _ := url.Parse(target)
		q := u.Query()
		q.Set("alt", "sse")
		u.RawQuery = q.Encode()
		target = u.String()
	}
	// the caller names a model by the pool's public name (a base model when
	// several accounts serve it under their own ids); this account may only
	// know it by one of its own, so translate before sending
	if acct.Provider != config.ProviderTokenHarbor && acct.Provider != config.ProviderTencentCloudMaaS && !config.IsMistralFamily(acct.Provider) && !config.NativeGateway(acct.Provider) && !config.IsOpenCode(acct.Provider) {
		body = s.upstreamBody(cfg, acct.ID, rec.Model, body)
	}
	method := http.MethodPost
	if acct.Provider == config.ProviderTencentCloudMaaS && r.Method != "" {
		method = r.Method
	}
	var reqBodyReader io.Reader
	if len(body) > 0 || (method != http.MethodGet && method != http.MethodDelete && method != http.MethodHead) {
		reqBodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(actx, trace), method, target, reqBodyReader)
	if err != nil {
		res.kind, res.status, res.terminal, res.category = outFailed, http.StatusBadGateway, "network", "network"
		return res
	}
	copyRequestHeaders(req.Header, r.Header)
	if config.IsMistralFamily(acct.Provider) && proto == "anthropic" {
		// The body is Chat by now; Anthropic protocol headers describe a
		// request Mistral never receives.
		for _, k := range []string{"Anthropic-Version", "Anthropic-Beta", "Anthropic-Dangerous-Direct-Browser-Access"} {
			req.Header.Del(k)
		}
	}
	// A downstream client that sends a browser User-Agent but no Sec-CH-UA
	// hints describes a browser to one header reader and a script to the next,
	// which is a stronger signal than an honest library name. Only a browser
	// User-Agent is completed this way: Codex, Claude Code and OpenCode send
	// their own product strings and must keep them untouched.
	if acct.Provider != config.ProviderOllama && acct.Provider != config.ProviderFactory && acct.Provider != config.ProviderTencentCloudMaaS {
		completeBrowserHints(req.Header)
	}
	if acct.Provider == config.ProviderTokenHarbor {
		req.Header.Set("User-Agent", gatewayUserAgent(req.Header.Get("User-Agent"), "account-pool-balancer/tokenharbor-gateway"))
	}
	if acct.Provider == config.ProviderOpenCodeGo {
		req.Header.Set("User-Agent", goUserAgent(req.Header.Get("User-Agent")))
		if ident.UpstreamSession != "" {
			req.Header.Set("X-Opencode-Session", ident.UpstreamSession)
		}
	}
	if acct.Provider == config.ProviderTencentCloudMaaS {
		if cfg.TencentCloudMaaS.EffectiveInjectSessionHeader() && ident.SessionHeader != "" {
			req.Header.Set("X-Session-ID", ident.SessionHeader)
		}
	}
	req.Header.Set("Authorization", "Bearer "+acct.RuntimeKey)
	switch acct.Provider {
	case config.ProviderOpenCodeZen, config.ProviderOpenCodeGo:
		if ocTo == opencode.Messages {
			req.Header.Del("Authorization")
			req.Header.Set("X-Api-Key", acct.RuntimeKey)
			if req.Header.Get("Anthropic-Version") == "" {
				req.Header.Set("Anthropic-Version", "2023-06-01")
			}
		} else if ocTo == opencode.Gemini {
			req.Header.Del("Authorization")
			req.Header.Del("X-Api-Key")
			req.Header.Set("X-Goog-Api-Key", acct.RuntimeKey)
		}
	case config.ProviderFactory:
		m, _ := cfg.Factory.Model(rec.Model)
		s.factoryHeaders(cfg, req.Header, acct, m, rec.factoryPlan)
		if ocTo == opencode.Messages {
			// droid's Anthropic client pins this version; a downstream
			// caller's other value is not what Factory saw from droid.
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
	case config.ProviderOllama, config.ProviderModal, config.ProviderTokenHarbor, config.ProviderMistral, config.ProviderMistralVIP, config.ProviderDeploy, config.ProviderX50:
		// Token Harbor accepts Bearer on all native protocols.
		// Ollama's /v1/messages explicitly refuses x-api-key on its own, and
		// Modal authenticates a proxy token in Authorization only: neither
		// wants the Anthropic header, so never send it
	case config.ProviderModelStudio, config.ProviderTencentCloudMaaS:
		// Anthropic-compatible /v1/messages authenticates with x-api-key.
		// Drop Authorization when switching to x-api-key so no foreign or
		// duplicate credential is sent.
		if proto == "anthropic" {
			req.Header.Del("Authorization")
			req.Header.Set("X-Api-Key", acct.RuntimeKey)
			if req.Header.Get("Anthropic-Version") == "" {
				req.Header.Set("Anthropic-Version", "2023-06-01")
			}
		}
	default:
		if proto == "anthropic" {
			req.Header.Set("X-Api-Key", acct.RuntimeKey)
		}
	}
	if (acct.Provider == config.ProviderOllama || acct.Provider == config.ProviderModal || acct.Provider == config.ProviderTokenHarbor) && proto == "anthropic" {
		// both Messages endpoints require the version header; clients behind
		// a relay sometimes drop it
		if req.Header.Get("Anthropic-Version") == "" {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
	}
	if acct.Provider == config.ProviderModal && ident.Fingerprint != "" {
		// Modal routes a Shared Endpoint's request to the container most
		// likely to hold its prompt prefix in cache: the routing key is what
		// keeps one conversation's requests together. Our own HMAC of the
		// session is exactly that key, and it never leaves as the raw value.
		req.Header.Set("Modal-Routing-Affinity-Key", ident.Fingerprint)
	}
	if config.IsMistralFamily(acct.Provider) {
		if rec.mistralCacheKey != nil {
			if req.Header.Get("X-Affinity") == "" && *rec.mistralCacheKey != "" {
				req.Header.Set("X-Affinity", *rec.mistralCacheKey)
			}
		} else {
			ensureMistralXAffinity(req.Header, body)
		}
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.ContentLength = int64(len(body))
	audit := rec.cacheAudit.attempt(req, trace, cfg, acct, body, attemptNo-1, privateIdentities)
	if audit != nil {
		defer audit.finish(res)
	}
	wireCapture := newMistralUpstreamDetail(cfg, req, rec, body, attemptNo, privateIdentities)
	if wireCapture != nil {
		wroteHeader := trace.WroteHeaderField
		trace.WroteHeaderField = func(name string, values []string) {
			wireCapture.recordHeader(name, values)
			if wroteHeader != nil {
				wroteHeader(name, values)
			}
		}
		defer func() {
			pending, secrets := wireCapture.snapshot(res)
			rec.upstreamPending = append(rec.upstreamPending, pending)
			rec.upstreamIdentities = append(rec.upstreamIdentities, secrets...)
		}()
	}

	var client *http.Client
	if acct.Provider == config.ProviderFactory {
		client = s.factoryHTTPClient(cfg, acct.ProxyURL)
	} else if config.IsMistralFamily(acct.Provider) {
		client = s.mistralHTTPClientFor(cfg, acct.Provider, acct.ProxyURL)
	} else if acct.Provider == config.ProviderX50 {
		client = s.x50HTTPClient(cfg, acct.ProxyURL)
	} else if acct.Provider == config.ProviderDeploy {
		client = s.deployHTTPClient(cfg, acct.ProxyURL)
	} else if acct.Provider == config.ProviderTencentCloudMaaS {
		client = s.tcmaasHTTPClient(cfg, acct.ProxyURL)
	} else if config.IsOpenCode(acct.Provider) {
		client = s.openCodeHTTPClient(cfg, acct.Provider, acct.ProxyURL)
	} else {
		client = s.httpClient(acct.ProxyURL)
	}
	if acct.Provider == config.ProviderOllama {
		client = egressid.OllamaClient(client)
	} else if !config.IsOpenCode(acct.Provider) && (config.StrictResponses(acct.Provider) || config.IsMistralFamily(acct.Provider)) {
		client = opencode.NoRedirect(client)
	}
	res.upstreamStarted = time.Now()
	res.mistralTiming.begin(res.upstreamStarted, len(body))
	resp, err := client.Do(req)
	if res.mistralTiming != nil && resp != nil {
		res.mistralTiming.headers(time.Now())
	}
	if config.IsOpenCode(acct.Provider) && r.Context().Err() == nil {
		if err == nil {
			s.observeOpenCodeProxy(acct.ProxyURL, resp.StatusCode == http.StatusProxyAuthRequired)
		} else if isProxyError(err, acct.ProxyURL) {
			s.observeOpenCodeProxy(acct.ProxyURL, true)
		}
	}
	if err != nil {
		res.kind = outFailed
		res.errDetail = err.Error()
		switch {
		case r.Context().Err() != nil:
			res.kind = outCancelled
		case timedOut.Load():
			res.status, res.terminal, res.category = http.StatusGatewayTimeout, "timeout", "timeout"
		case isProxyError(err, acct.ProxyURL):
			res.status, res.terminal, res.category = http.StatusBadGateway, "proxy", "proxy"
		default:
			res.status, res.terminal, res.category = http.StatusBadGateway, "network", "network"
		}
		return res
	}
	defer resp.Body.Close()
	markSent()
	if acct.Provider == config.ProviderFactory {
		// The transport sends droid's Accept-Encoding and Go does not decode
		// automatically, so every Factory body is decoded here before any
		// parser (JSON, SSE, Gemini aggregation) sees it.
		derr := decodeFactoryResponse(resp)
		if derr == nil && ocTo == opencode.Messages && resp.StatusCode == http.StatusBadRequest {
			if retried := s.factoryRetryRejectedBetas(client, req, body, resp, rec); retried != nil {
				defer retried.Body.Close()
				resp = retried
				derr = decodeFactoryResponse(resp)
			}
		}
		if derr != nil {
			res.kind, res.status, res.terminal, res.category = outFailed, http.StatusBadGateway, "upstream_encoding", "upstream"
			res.contentType = "application/json"
			res.body = []byte(`{"error":{"type":"api_error","code":"upstream_encoding","message":"Factory response used an unsupported content-encoding"}}`)
			return res
		}
	}
	res.upstreamStatus = resp.StatusCode
	res.header = resp.Header
	audit.response(resp)
	if wireCapture != nil {
		wireCapture.attach(resp)
	}
	ct := resp.Header.Get("Content-Type")
	res.contentType = ct
	if config.IsOpenCode(acct.Provider) && acct.ProxyURL != "" && resp.StatusCode == http.StatusProxyAuthRequired {
		res.kind, res.status, res.terminal, res.category = outFailed, 502, "proxy", "proxy"
		return res
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		limit := int64(64 << 10)
		if config.IsMistralFamily(acct.Provider) {
			limit++ // distinguish a complete64KiB error from a truncated prefix
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
		if config.IsMistralFamily(acct.Provider) && len(b) > 64<<10 {
			res.bodyTruncated = true
			b = b[:64<<10]
		}
		if r.Context().Err() != nil {
			res.kind = outCancelled
			return res
		}
		res.kind, res.status, res.body, res.terminal, res.category = outFailed, resp.StatusCode, b, "upstream_http", "upstream"
		if config.IsMistralFamily(acct.Provider) && resp.StatusCode == http.StatusBadRequest {
			res.mistralRejection = mistralBadRequest(b, res.bodyTruncated)
		}
		return res
	}
	if acct.Provider == config.ProviderFactory && rec.factoryPlan != nil && len(rec.factoryPlan.tools) > 0 {
		resp.Header.Del("Content-Length")
		resp.Header.Del("Content-Encoding")
		if strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
			resp.Body = factory.UnwrapStream(resp.Body, rec.factoryPlan.tools)
		} else if strings.Contains(strings.ToLower(ct), "json") {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
			if readErr != nil || len(raw) > 16<<20 {
				return factoryAdaptationFailure(res)
			}
			adapted, adaptErr := factory.UnwrapReply(raw, rec.factoryPlan.tools)
			if adaptErr != nil {
				return factoryAdaptationFailure(res)
			}
			resp.Body = io.NopCloser(bytes.NewReader(adapted))
		} else {
			return factoryAdaptationFailure(res)
		}
	}
	if acct.Provider == config.ProviderFactory && rec.factoryPlan != nil && ocTo != opencode.Gemini && len(rec.factoryPlan.toolAliases) > 0 {
		// The request declared tool names Factory refuses under aliases; the
		// caller must see its own names back in the calls the model returns.
		resp.Header.Del("Content-Length")
		if strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
			resp.Body = factory.RestoreToolNamesStream(resp.Body, rec.factoryPlan.toolAliases)
		} else if strings.Contains(strings.ToLower(ct), "json") {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
			if readErr == nil && len(raw) <= 16<<20 {
				if restored, changed := factory.RestoreToolNames(raw, rec.factoryPlan.toolAliases); changed {
					raw = restored
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(raw))
		}
	}
	if rec.factoryPlan != nil && rec.factoryPlan.generate && ocTo != opencode.Gemini && !rec.factoryPlan.stream && strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
		// Factory's one /generate endpoint is a stream; a non-streaming
		// :generateContent caller gets the merged GenerateContentResponse.
		merged, aggErr := aggregateGeminiSSE(resp.Body, 512<<20)
		if aggErr != nil {
			res.kind, res.status, res.terminal, res.category = outFailed, 502, "compatibility", "compatibility"
			res.contentType = "application/json"
			res.body = []byte(`{"error":{"message":"Factory Gemini stream could not be aggregated; the request was not replayed"}}`)
			return res
		}
		resp.Body = io.NopCloser(bytes.NewReader(merged))
		ct = "application/json"
		res.contentType = ct
	}
	if ocTo != "" && ocFrom != ocTo {
		timer.Reset(time.Duration(cfg.Routing.RequestSec) * time.Second)
		// Conversion buffers the whole reply, so a gateway that accepts and then
		// stalls would otherwise hold the caller until RequestSec. Watch the read
		// and treat a stalled stream as a timeout so another account can serve it.
		guarded, stop := guardCompatibilityRead(resp.Body,
			time.Duration(cfg.Routing.FirstEventSec)*time.Second,
			time.Duration(cfg.Routing.IdleSec)*time.Second,
			func() { timedOut.Store(true); cancel() })
		defer stop()
		resp.Body = guarded
		// Gemini -> Chat is converted frame by frame so the client sees the
		// upstream's first token instead of waiting for the whole answer.
		if ocFrom == opencode.Gemini && ocTo == opencode.Chat && rec.Stream && rec.factoryPlan != nil {
			return s.geminiToChatStream(w, r, resp, res, attemptNo, start)
		}
		return s.openCodeCompatibility(w, r, cfg, resp, res, ocTo, ocFrom, rec.Stream, attemptNo, start)
	}
	isResponses := strings.HasPrefix(r.URL.Path, "/v1/responses") && !config.IsMistralFamily(acct.Provider)
	if strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
		// A :streamGenerateContent caller without alt=sse asked for the JSON
		// array shape; stream that array instead of relaying raw SSE frames.
		if rec.factoryPlan != nil && rec.factoryPlan.generate && rec.factoryPlan.arrayStream {
			timer.Reset(time.Duration(cfg.Routing.RequestSec) * time.Second)
			return s.relayGeminiArray(w, r, cfg, resp, res, cancel, &timedOut, attemptNo, start)
		}
		return s.relayStream(w, r, cfg, lease, resp, res, cancel, timer, &timedOut, attemptNo, start, isResponses, group, body, privateIdentities, audit)
	}

	var b []byte
	if config.IsMistralFamily(acct.Provider) {
		var release func()
		b, release, err = s.readMistralResponseFor(resp.Body, cfg, acct.Provider)
		defer release()
		if errors.Is(err, errMistralBufferLimit) || errors.Is(err, errEventTooLarge) {
			return mistralResourceFailure(res)
		}
	} else {
		b, err = io.ReadAll(io.LimitReader(resp.Body, 512<<20))
	}
	res.upstreamLast = time.Now()
	if err != nil {
		res.kind = outFailed
		res.errDetail = err.Error()
		switch {
		case r.Context().Err() != nil:
			res.kind = outCancelled
		case timedOut.Load():
			res.status, res.terminal, res.category = http.StatusGatewayTimeout, "timeout", "timeout"
		default:
			res.status, res.terminal, res.category = http.StatusBadGateway, "network", "network"
		}
		return res
	}
	var m map[string]any
	if acct.Provider == config.ProviderFactory && !factoryCompletionValid(b, r.URL.Path) {
		res.kind, res.status, res.body, res.terminal, res.category = outFailed, 502, []byte(`{"error":{"message":"Factory returned an invalid or incomplete native response"}}`), "compatibility", "compatibility"
		return res
	}
	if json.Unmarshal(b, &m) == nil && m != nil {
		if isEnvelopeError(m) {
			res.kind, res.status, res.body, res.terminal, res.category = outFailed, errorStatus(m, b), b, "upstream_envelope", "upstream"
			return res
		}
		audit.captureUsage(b)
		scanUsage(m, &res.usage)
		if isResponses {
			if id, _ := m["id"].(string); id != "" {
				s.pool.BindWithSession(cfg, s.responseFingerprint(group, id), acct.ID, res.upstreamSession)
			}
		}
	}
	if config.IsMistralFamily(acct.Provider) && r.URL.Path == "/v1/chat/completions" {
		native := b
		b, err = mistralChatResponse(b, false)
		if err != nil {
			return mistralResponseFailure(res)
		}
		res.mistralLayout.observe(native, false)
	}
	if rec.cacheRange != nil {
		b = s.applyCacheRange(rec.cacheRange, res.usage, b, false)
	}
	h := w.Header()
	if rec.factoryPlan != nil && rec.factoryPlan.generate && rec.factoryPlan.stream && !strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
		// A streaming Gemini caller asked for SSE; wrap a JSON answer rather
		// than making it parse a content type it did not request.
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		h.Set("X-Attempts", strconv.Itoa(attemptNo))
		setUpstreamRequestID(h, resp.Header, acct.Provider)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(append(append([]byte("data: "), b...), '\n', '\n'))
		res.kind, res.result, res.status, res.terminal = outDelivered, "success", http.StatusOK, "success"
		return res
	}
	h.Set("Content-Type", ct)
	h.Set("X-Attempts", strconv.Itoa(attemptNo))
	setUpstreamRequestID(h, resp.Header, acct.Provider)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)
	res.kind, res.result, res.status, res.terminal = outDelivered, "success", resp.StatusCode, "success"
	return res
}

func isEnvelopeError(m map[string]any) bool {
	if m["error"] == nil {
		return m["type"] == "error"
	}
	return m["choices"] == nil && m["output"] == nil && m["content"] == nil
}

// errorStatus reads a status out of an error envelope or SSE error event.
func errorStatus(m map[string]any, raw []byte) int {
	num := func(v any) int {
		switch x := v.(type) {
		case float64:
			if x >= 400 && x <= 599 {
				return int(x)
			}
		case string:
			if n, err := strconv.Atoi(x); err == nil && n >= 400 && n <= 599 {
				return n
			}
		}
		return 0
	}
	if n := num(m["status"]); n != 0 {
		return n
	}
	if n := num(m["status_code"]); n != 0 {
		return n
	}
	for _, k := range []string{"error", "response"} {
		if e, ok := m[k].(map[string]any); ok {
			for _, f := range []string{"status", "status_code", "code"} {
				if n := num(e[f]); n != 0 {
					return n
				}
			}
			if inner, ok := e["error"].(map[string]any); ok {
				if n := num(inner["code"]); n != 0 {
					return n
				}
			}
		}
	}
	lower := strings.ToLower(string(raw))
	switch {
	case strings.Contains(lower, "insufficient_balance"):
		return 402
	case strings.Contains(lower, "invalid credentials"), strings.Contains(lower, "unauthorized"),
		strings.Contains(lower, "invalid proxy auth"):
		// Ollama answers {"error":"invalid credentials"}; Modal's proxy
		// answers {"error":"invalid proxy auth credentials"}
		return 401
	case strings.Contains(lower, "account suspended"), strings.Contains(lower, "suspended"):
		return 403
	case strings.Contains(lower, "model_limit_exceeded"), strings.Contains(lower, "rate_limit"), strings.Contains(lower, "too many requests"):
		return 429
	case strings.Contains(lower, "invalid_api_key"), strings.Contains(lower, "authentication_error"):
		return 401
	// altapi / new-api answer HTTP 200 with this envelope for a rejected key
	// (measured 2026-11-15: {"error":{"message":"Invalid token (request id: …)",
	// "type":"new_api_error"}}). Without a status the error rules would see 0
	// and never match, so the request would look like a success.
	case strings.Contains(lower, "invalid token"), strings.Contains(lower, "new_api_error"):
		return 401
	case strings.Contains(lower, "tier_model_not_entitled"), strings.Contains(lower, "permission"):
		return 403
	case strings.Contains(lower, "unknown inference model"):
		// Modal: the model field names no Endpoint this token can see
		return 404
	case strings.Contains(lower, "invalid_request"), strings.Contains(lower, "invalid_model"):
		return 400
	}
	return 502
}

func intField(m map[string]any, k string) *int64 {
	if f, ok := m[k].(float64); ok {
		v := int64(f)
		return &v
	}
	return nil
}

// scanUsage reads OpenAI Chat, Responses and Anthropic usage shapes; a
// later event overrides only the fields it carries.
// setIfPresent keeps the earlier value when the field is absent.
func setIfPresent(dst **int64, v *int64) {
	if v != nil {
		*dst = v
	}
}

func scanUsage(m map[string]any, u *usage) {
	// Gemini reports usage in a top-level usageMetadata and carries no
	// "usage" object at all, so it is read before the OpenAI/Anthropic shapes
	// decide whether the event has usage.
	if gm, ok := m["usageMetadata"].(map[string]any); ok {
		setIfPresent(&u.in, intField(gm, "promptTokenCount"))
		setIfPresent(&u.out, intField(gm, "candidatesTokenCount"))
		setIfPresent(&u.reasoning, intField(gm, "thoughtsTokenCount"))
		// Gemini reports cachedContentTokenCount only on a cache hit; a request
		// that missed must still count as measured with zero cached tokens,
		// otherwise the hit rate is computed over hits alone.
		if cached := intField(gm, "cachedContentTokenCount"); cached != nil {
			u.cached = cached
		} else if u.in != nil {
			var zero int64
			u.cached = &zero
		}
	}
	var us map[string]any
	if x, ok := m["usage"].(map[string]any); ok {
		us = x
	} else if r, ok := m["response"].(map[string]any); ok {
		us, _ = r["usage"].(map[string]any)
	} else if msg, ok := m["message"].(map[string]any); ok {
		us, _ = msg["usage"].(map[string]any)
	}
	if us == nil {
		return
	}
	set := func(dst **int64, v *int64) {
		if v != nil {
			*dst = v
		}
	}
	set(&u.in, intField(us, "prompt_tokens"))
	set(&u.in, intField(us, "input_tokens"))
	set(&u.out, intField(us, "completion_tokens"))
	set(&u.out, intField(us, "output_tokens"))
	set(&u.cached, intField(us, "cache_read_input_tokens"))
	set(&u.cached, intField(us, "cache_read_tokens"))
	set(&u.cacheWrite, intField(us, "cache_creation_input_tokens"))
	set(&u.cacheWrite, intField(us, "cache_write_tokens"))
	for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d, ok := us[k].(map[string]any); ok {
			set(&u.cached, intField(d, "cached_tokens"))
			set(&u.cacheWrite, intField(d, "cache_creation_tokens"))
		}
	}
	for _, k := range []string{"completion_tokens_details", "output_tokens_details"} {
		if d, ok := us[k].(map[string]any); ok {
			set(&u.reasoning, intField(d, "reasoning_tokens"))
		}
	}
}

// ---- SSE ----

const maxEventBytes = 32 << 20

var errEventTooLarge = errors.New("SSE event too large")

// readEvent reads one SSE event: lines up to a blank line, raw.
func readEvent(rd *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		line, err := rd.ReadSlice('\n')
		buf = append(buf, line...)
		if len(buf) > maxEventBytes {
			return nil, errEventTooLarge
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return buf, err
		}
		if len(line) == 1 || (len(line) == 2 && line[0] == '\r') {
			if len(buf) == len(line) {
				buf = buf[:0] // a stray blank line
				continue
			}
			return buf, nil
		}
	}
}

func sseFields(ev []byte) (event string, data []byte, real bool) {
	// A single native data line is the common token frame. Borrow its bytes;
	// comments, named events and multiline payloads retain the general parser.
	if bytes.HasPrefix(ev, []byte("data:")) {
		end := bytes.IndexByte(ev, '\n')
		if end < 0 {
			end = len(ev)
		}
		tail := ev[end:]
		if len(tail) == 0 || bytes.Equal(tail, []byte("\n\n")) || bytes.Equal(tail, []byte("\n\r\n")) || bytes.Equal(tail, []byte("\n")) {
			line := bytes.TrimRight(ev[:end], "\r")
			start := 5
			if len(line) > start && line[start] == ' ' {
				start++
			}
			return "", line[start:], true
		}
	}
	for _, line := range bytes.Split(ev, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		switch {
		case bytes.HasPrefix(line, []byte("event:")):
			event = strings.TrimSpace(string(line[6:]))
			real = true
		case bytes.HasPrefix(line, []byte("data:")):
			d := line[5:]
			if len(d) > 0 && d[0] == ' ' {
				d = d[1:]
			}
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, d...)
			real = true
		case len(line) > 0 && line[0] != ':':
			real = true
		}
	}
	return
}

// sseError says whether an event (its sseFields) is an error event, with
// its status and JSON payload. Only an event that names an error is decoded.
func sseError(event string, data []byte) (bool, int, []byte) {
	isErr := event == "error" || event == "response.failed"
	if !isErr && !bytes.Contains(data, []byte(`"error"`)) && !bytes.Contains(data, []byte("response.failed")) {
		return false, 0, nil
	}
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	if m != nil {
		if m["error"] != nil && m["choices"] == nil {
			isErr = true
		}
		if t, _ := m["type"].(string); t == "error" || t == "response.failed" {
			isErr = true
		}
	}
	if !isErr {
		return false, 0, nil
	}
	return true, errorStatus(m, data), data
}

// hasUsage says whether data has a "usage" member that isn't null: OpenAI
// chunks streamed with include_usage carry "usage":null until the last one.
// geminiTerminal says whether a Gemini SSE chunk ends the answer. Google has
// no [DONE] frame: the last chunk carries a candidate finishReason (or a
// promptFeedback for a blocked prompt).
func geminiTerminal(data []byte) bool {
	if bytes.Contains(data, []byte(`"finishReason"`)) && !bytes.Contains(data, []byte(`"finishReason":null`)) && !bytes.Contains(data, []byte(`"finishReason": null`)) {
		return true
	}
	return bytes.Contains(data, []byte(`"promptFeedback"`))
}

func hasUsage(data []byte) bool {
	key := []byte(`"usage"`)
	for rest := data; ; {
		i := bytes.Index(rest, key)
		if i < 0 {
			return false
		}
		rest = rest[i+len(key):]
		v := bytes.TrimLeft(rest, " \t\r\n")
		if len(v) == 0 || v[0] != ':' {
			continue
		}
		if !bytes.HasPrefix(bytes.TrimLeft(v[1:], " \t\r\n"), []byte("null")) {
			return true
		}
	}
}

// isTerminalEvent says whether an SSE event ends a stream: OpenAI's
// [DONE], Anthropic's message_stop, the Responses API's response.completed.
func isTerminalEvent(event string, data []byte) bool {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return true
	}
	return event == "message_stop" || event == "response.completed" || event == "response.incomplete"
}

type evMsg struct {
	ev      []byte
	err     error
	at      time.Time // upstream read completion, before downstream parsing/flush
	release func()    // budget owned by this event until consumed/discarded
}

func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, cfg *config.Config, lease *pool.Lease, resp *http.Response, res *attemptResult,
	cancel context.CancelFunc, timer *time.Timer, timedOut *atomic.Bool, attemptNo int, start time.Time, isResponses bool, group string, body []byte, privateIdentities []string, audit *cacheAuditAttempt) *attemptResult {
	mistralResponses := (config.IsMistralFamily(lease.Account.Provider) || lease.Account.Provider == config.ProviderFactory) && r.URL.Path == "/v1/responses"
	_, ocGeminiStream, ocGeminiPath := factory.ParseGeminiPath(r.URL.Path)
	geminiStream := (lease.Account.Provider == config.ProviderFactory && res.goRecord != nil && res.goRecord.factoryPlan != nil && res.goRecord.factoryPlan.generate) || (config.IsOpenCode(lease.Account.Provider) && ocGeminiPath && ocGeminiStream)
	rd := bufio.NewReaderSize(resp.Body, 64<<10)
	events := make(chan evMsg, 16)
	done := make(chan struct{})
	readerDone := make(chan struct{})
	mistral := config.IsMistralFamily(lease.Account.Provider)
	defer func() {
		close(done)
		cancel()
		_ = resp.Body.Close()
		<-readerDone
		for len(events) > 0 {
			m := <-events
			if m.release != nil {
				m.release()
			}
		}
	}()
	go func() {
		defer close(readerDone)
		for {
			var ev []byte
			var err error
			var release func()
			if mistral {
				ev, release, err = s.readMistralEventFor(rd, cfg, lease.Account.Provider)
			} else {
				ev, err = readEvent(rd)
			}
			select {
			case events <- evMsg{ev: ev, err: err, at: time.Now(), release: release}:
			case <-done:
				if release != nil {
					release()
				}
				return
			}
			if err != nil {
				return
			}
		}
	}()
	readFailure := func(err error) *attemptResult {
		if lease.Account.Provider == config.ProviderFactory && errors.Is(err, factory.ErrToolAdaptation) {
			return factoryAdaptationFailure(res)
		}
		if mistral && (errors.Is(err, errMistralBufferLimit) || errors.Is(err, errEventTooLarge)) {
			return mistralResourceFailure(res)
		}
		if err == io.EOF && r.Context().Err() == nil && !timedOut.Load() && mistralResponses {
			if lease.Account.Provider == config.ProviderFactory {
				return factoryResponsesTruncated(res)
			}
			return mistralResponsesTruncated(res)
		}
		res.kind = outFailed
		switch {
		case r.Context().Err() != nil:
			res.kind = outCancelled
		case timedOut.Load():
			res.status, res.terminal, res.category = http.StatusGatewayTimeout, "timeout", "timeout"
		default:
			res.status, res.terminal, res.category = http.StatusBadGateway, "network", "network"
		}
		return res
	}

	// hold everything until the first complete event proves not to be an error
	var first, firstData []byte
	var firstEvent string
	var firstErr error
	var held func()
	defer func() {
		if held != nil {
			held()
		}
	}()
	for first == nil {
		m := <-events
		if held != nil {
			held()
		}
		held = m.release
		if event, data, real := sseFields(m.ev); real && (m.err == nil || m.err == io.EOF) {
			first, firstEvent, firstData, firstErr = m.ev, event, data, m.err
			res.upstreamStream, res.upstreamFirst, res.upstreamLast = true, m.at, m.at
			break
		}
		if m.err != nil {
			return readFailure(m.err)
		}
	}
	timing := res.mistralTiming
	if timing != nil {
		timing.log.FirstEventReadUs = mistralElapsed(start, res.upstreamFirst)
	}
	timer.Stop()
	if isErr, st, payload := sseError(firstEvent, firstData); isErr {
		res.kind, res.status, res.body, res.terminal, res.category = outFailed, st, payload, "upstream_envelope", "upstream"
		res.contentType = "application/json"
		return res
	}
	mistralChat := config.IsMistralFamily(lease.Account.Provider) && r.URL.Path == "/v1/chat/completions"
	firstNative := first
	if mistralChat {
		var err error
		first, err = mistralChatEvent(first)
		if err != nil {
			return mistralResponseFailure(res)
		}
		res.mistralLayout.observe(firstData, true)
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Attempts", strconv.Itoa(attemptNo))
	setUpstreamRequestID(h, resp.Header, lease.Account.Provider)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	ttft := time.Since(start).Milliseconds()
	res.ttft = &ttft
	res.kind, res.status, res.result, res.terminal = outDelivered, http.StatusOK, "success", "success"

	clientGone := func() *attemptResult {
		cancel()
		res.kind, res.status, res.result = outCancelled, 499, "client_cancelled"
		return res
	}
	scan := func(event string, data []byte, parsed map[string]any) {
		audit.captureUsage(data)
		if parsed == nil && !hasUsage(data) && !bytes.Contains(data, []byte(`"usageMetadata"`)) && !(isResponses && (event == "response.created" || event == "response.completed")) && !bytes.Contains(data, []byte(`"response.created"`)) {
			return
		}
		m := parsed
		if m == nil {
			if json.Unmarshal(data, &m) != nil {
				return
			}
		}
		scanUsage(m, &res.usage)
		if isResponses {
			t, _ := m["type"].(string)
			bind := t == "response.created" || event == "response.created"
			if lease.Account.Provider == config.ProviderFactory {
				bind = t == "response.completed" || event == "response.completed"
			}
			if bind {
				if rr, ok := m["response"].(map[string]any); ok {
					if id, _ := rr["id"].(string); id != "" {
						s.pool.BindWithSession(cfg, s.responseFingerprint(group, id), lease.Account.ID, res.upstreamSession)
					}
				}
			}
		}
	}
	if mistral {
		defer rc.SetWriteDeadline(time.Time{})
	}
	var mistralWriteTimeout time.Duration
	var mistralLastDeadline time.Time
	if mistral {
		mistralWriteTimeout = time.Duration(cfg.Mistral.EffectivePerformance().WriteTimeoutSec) * time.Second
	}
	write := func(b []byte) bool {
		if mistral {
			now := time.Now()
			if mistralLastDeadline.IsZero() || mistralWriteTimeout <= 2*time.Second || now.Sub(mistralLastDeadline) >= time.Second {
				_ = rc.SetWriteDeadline(now.Add(mistralWriteTimeout))
				mistralLastDeadline = now
			}
		}
		if _, err := w.Write(b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	// Only observe the original write; no extra write, flush, or read.
	writeUpstreamEvent := func(original, outgoing []byte, event string, data []byte, real, terminal, isErr bool) bool {
		if timing == nil {
			return write(outgoing)
		}
		at := time.Now()
		ok := write(outgoing)
		end := time.Now()
		timing.recordWrite(at, end)
		if ok && real {
			timing.flushed(end, event, data, original, outgoing, r.URL.Path, terminal, isErr)
		}
		return ok
	}
	// Keep HTTP200 after commitment, but never turn a missing Responses
	// terminal into success or synthesize completed/DONE. No account replay.
	truncatedResponses := func() *attemptResult {
		if r.Context().Err() != nil {
			return clientGone()
		}
		failure := mistralResponsesTruncated(&attemptResult{})
		if lease.Account.Provider == config.ProviderFactory {
			failure = factoryResponsesTruncated(&attemptResult{})
		}
		if !write(append(append([]byte("\n\nevent: error\ndata: "), failure.body...), '\n', '\n')) {
			return clientGone()
		}
		res.result, res.terminal, res.category = "failed", failure.terminal, failure.category
		if timedOut.Load() {
			res.terminal, res.category = "timeout", "timeout"
		}
		res.evaluated = true // transport incompleteness is not a bad credential
		return res
	}
	deployStream := config.NativeGateway(lease.Account.Provider) && !mistralResponses && !geminiStream
	incompleteDeploy := func() *attemptResult {
		res.result, res.terminal, res.category = "failed", "incomplete_stream", "incomplete_stream"
		if !res.evaluated && res.goRecord != nil {
			rc := res.goRecord
			s.evaluate(cfg, lease.Account, rc.Model, res, rc.RequestID, attemptNo-1, rc.ClientKeyID, rc.ClientKeyName)
			res.evaluated = true
		}
		return res // Preserve received bytes; never synthesize DONE or replay.
	}
	firstDone := mistralResponses && mistralResponsesTerminal(firstEvent, firstData) || deployStream && isTerminalEvent(firstEvent, firstData) || geminiStream && geminiTerminal(firstData)
	if lag := time.Since(res.upstreamFirst).Microseconds(); lag >= 0 {
		res.streamEvents++
		if lag > res.streamMaxLagUs {
			res.streamMaxLagUs = lag
		}
	}
	var parsedFirstRange map[string]any
	first, parsedFirstRange = s.cacheRangeEventParsed(res, first, firstData)
	if !writeUpstreamEvent(firstNative, first, firstEvent, firstData, true, mistralResponses && firstDone, false) {
		if firstDone {
			return res
		}
		return clientGone()
	}
	scan(firstEvent, firstData, parsedFirstRange)
	if held != nil {
		held()
		held = nil
	}
	if firstDone {
		return res
	}
	if firstErr == io.EOF {
		if mistralResponses {
			return truncatedResponses()
		}
		if deployStream {
			return incompleteDeploy()
		}
		return res // legacy native streams may finish with one event
	}

	idleDur := time.Duration(cfg.Routing.IdleSec) * time.Second
	idle := time.NewTimer(idleDur)
	defer idle.Stop()
	hb := time.NewTicker(time.Duration(cfg.Routing.HeartbeatSec) * time.Second)
	defer hb.Stop()
	for {
		select {
		case m := <-events:
			if held != nil {
				held()
			}
			held = m.release
			if len(m.ev) > 0 {
				res.upstreamLast = m.at
				event, data, real := sseFields(m.ev)
				done := isTerminalEvent(event, data) || geminiStream && geminiTerminal(data)
				if mistralResponses {
					done = mistralResponsesTerminal(event, data)
				}
				isErr, st, payload := sseError(event, data)
				outEvent := m.ev
				if mistralChat {
					var err error
					outEvent, err = mistralChatEvent(outEvent)
					if err != nil {
						failure := mistralResponseFailure(&attemptResult{})
						if !write(append(append([]byte("data: "), failure.body...), '\n', '\n')) {
							return clientGone()
						}
						res.result, res.terminal, res.category = "failed", "compatibility", "compatibility"
						res.evaluated = true // incompatible output is not a bad account
						return res           // already committed: never replay or fabricate [DONE]
					}
					if !isErr && res.result != "failed" {
						res.mistralLayout.observe(data, true)
					}
				}
				if isErr {
					if mistral && hasMistralErrorBrand(m.ev) {
						outEvent = mistralPublicErrorEvent(st)
					} else {
						outEvent = []byte(redactSecrets(cfg, string(m.ev)))
					}
				}
				if lag := time.Since(m.at).Microseconds(); lag >= 0 {
					res.streamEvents++
					if lag > res.streamMaxLagUs {
						res.streamMaxLagUs = lag
					}
				}
				var parsedRange map[string]any
				if !isErr {
					outEvent, parsedRange = s.cacheRangeEventParsed(res, outEvent, data)
				}
				if !writeUpstreamEvent(m.ev, outEvent, event, data, real, mistralResponses && done, isErr) {
					if done {
						return res // the client had what it needs and hung up first
					}
					return clientGone()
				}
				scan(event, data, parsedRange)
				if isErr {
					res.result, res.category = "failed", "upstream"
					if mistralResponses {
						res.terminal, res.evaluated = "upstream_envelope", true
						return res // a failed terminal must not wait for EOF either
					}
					if (lease.Account.Provider == config.ProviderOpenCodeGo || deployStream) && !res.evaluated && res.goRecord != nil {
						failure := &attemptResult{privateIdentities: privateIdentities, status: st, upstreamStatus: resp.StatusCode, egressIP: res.egressIP, body: payload, contentType: "application/json", header: resp.Header, terminal: "upstream_envelope", category: "upstream", committed: true}
						rc := res.goRecord
						if lease.Account.Provider == config.ProviderTokenHarbor || deployStream {
							s.thFailureDetail(cfg, rc, r, body, failure, attemptNo-1)
						}
						s.evaluate(cfg, lease.Account, rc.Model, failure, rc.RequestID, attemptNo-1, rc.ClientKeyID, rc.ClientKeyName)
						res.evaluated = true
						res.category = failure.category
					}
				}
				if done {
					// Clients close as soon as they see the last event; don't wait
					// for the upstream EOF, or that close reads as a cancellation.
					return res
				}
				idle.Reset(idleDur)
			}
			if m.err == io.EOF {
				if mistralResponses {
					return truncatedResponses()
				}
				if deployStream && res.result != "failed" {
					return incompleteDeploy()
				}
				return res
			}
			if m.err != nil {
				if lease.Account.Provider == config.ProviderFactory && errors.Is(m.err, factory.ErrToolAdaptation) {
					failure := factoryAdaptationFailure(&attemptResult{})
					if !write(append(append([]byte("\n\nevent: error\ndata: "), failure.body...), '\n', '\n')) {
						return clientGone()
					}
					res.result, res.terminal, res.category, res.evaluated = "failed", "compatibility", "compatibility", true
					return res // committed output: never replay or report a completed tool
				}
				if mistral && (errors.Is(m.err, errMistralBufferLimit) || errors.Is(m.err, errEventTooLarge)) {
					failure := mistralResourceFailure(&attemptResult{})
					if !write(append(append([]byte("\n\nevent: error\ndata: "), failure.body...), '\n', '\n')) {
						return clientGone()
					}
					res.result, res.terminal, res.category, res.evaluated = "failed", failure.terminal, failure.category, true
					return res
				}
				if r.Context().Err() != nil {
					return clientGone()
				}
				if mistralResponses {
					return truncatedResponses()
				}
				res.result, res.terminal = "failed", "network"
				res.category = "network"
				if timedOut.Load() {
					res.terminal, res.category = "timeout", "timeout"
				}
				if (lease.Account.Provider == config.ProviderOpenCodeGo || deployStream) && !res.evaluated && res.goRecord != nil {
					st := http.StatusBadGateway
					if res.terminal == "timeout" {
						st = http.StatusGatewayTimeout
					}
					failure := &attemptResult{
						privateIdentities: privateIdentities,
						status:            st,
						upstreamStatus:    resp.StatusCode,
						egressIP:          res.egressIP,
						header:            resp.Header,
						terminal:          res.terminal,
						category:          res.category,
						errDetail:         m.err.Error(),
						committed:         true,
					}
					rc := res.goRecord
					s.evaluate(cfg, lease.Account, rc.Model, failure, rc.RequestID, attemptNo-1, rc.ClientKeyID, rc.ClientKeyName)
					res.evaluated = true
				}
				return res
			}
		case <-hb.C:
			if !write([]byte(": PING\n\n")) {
				return clientGone()
			}
		case <-idle.C:
			timedOut.Store(true)
			cancel()
		case <-r.Context().Done():
			return clientGone()
		}
	}
}

// ---- /v1/models ----

func sumCounts(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// handleModels lists the upstream catalogue, narrowed to the models some
// account of the caller's group may call (each key's own catalogue), so a
// relay such as new-api only offers what this pool can serve.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	ck, ok := s.authClient(cfg, r)
	if !ok {
		writeLocalError(w, "openai", http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid API key", 0)
		return
	}
	if !cfg.PoolEnabled(keyPool(cfg, ck)) {
		writeLocalError(w, "openai", 503, "api_error", "pool_disabled", "this account pool is disabled", 0)
		return
	}
	cfg = cfg.ForProvider(keyPool(cfg, ck))
	body := s.publishedModels(r.Context(), cfg, ck.Group)
	if body == nil {
		writeLocalError(w, "openai", http.StatusBadGateway, "api_error", "models_unavailable", "could not list upstream models", 0)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// filterModels narrows a cached upstream union once, not on every request.
// Its result must expire when any contributing account catalogue expires.
func (s *Server) filterModels(cfg *config.Config, group string, entry modelsEntry) modelsEntry {
	body := entry.body
	// An Ollama key's /v1/models is the public cloud catalogue (it answers
	// 200 even for a refused key), so it can't narrow what this pool serves.
	allowed, known := map[string]bool{}, false
	if provider := cfg.GroupPool(group); !cfg.Routing.IgnoreCatalog && provider != config.ProviderOllama && !config.IsOpenCode(provider) {
		now := time.Now()
		for _, a := range cfg.Accounts {
			if a.Group != group || !a.Enabled {
				continue
			}
			// PublicModels, not Models: an id that is an alias of another
			// (a Modal Shared Endpoint hostname) is published under the base
			// model, so accounts running the same model share one name
			snap := s.quota.View(a.ID)
			if provider == config.ProviderX50 && (snap == nil || snap.CatalogSource != quota.ResponseBindingSource(cfg, a) || snap.CatalogError != "" || !snap.FreshCatalog(now, time.Duration(cfg.X50.EffectiveQuota().StaleSec)*time.Second)) {
				continue
			}
			if provider == config.ProviderDeploy && (snap == nil || snap.CatalogSource != quota.ResponseBindingSource(cfg, a) || !snap.DeployDiagnosis(now, time.Duration(cfg.Deploy.EffectiveQuota().StaleSec)*time.Second).CatalogFresh) {
				continue
			}
			if provider == config.ProviderTencentCloudMaaS && (snap == nil || snap.CatalogSource != quota.ResponseBindingSource(cfg, a) || !snap.TencentCloudMaaSDiagnosis(now, time.Duration(cfg.TencentCloudMaaS.EffectiveQuota().StaleSec)*time.Second).CatalogFresh) {
				continue
			}
			if ms := snap.PublicModels(now); ms != nil {
				entry.expiresAt = minModelsExpiry(entry.expiresAt, snap.CatalogAt.Add(24*time.Hour))
				if provider == config.ProviderX50 {
					entry.expiresAt = minModelsExpiry(entry.expiresAt, snap.CatalogAt.Add(time.Duration(cfg.X50.EffectiveQuota().StaleSec)*time.Second))
				}
				if provider == config.ProviderDeploy {
					entry.expiresAt = minModelsExpiry(entry.expiresAt, snap.CatalogAt.Add(time.Duration(cfg.Deploy.EffectiveQuota().StaleSec)*time.Second))
				}
				if provider == config.ProviderTencentCloudMaaS {
					entry.expiresAt = minModelsExpiry(entry.expiresAt, snap.CatalogAt.Add(time.Duration(cfg.TencentCloudMaaS.EffectiveQuota().StaleSec)*time.Second))
				}
				known = true
				for _, m := range ms {
					allowed[m] = true
				}
			}
		}
	}
	if known {
		var doc map[string]any
		if json.Unmarshal(body, &doc) == nil {
			if data, ok := doc["data"].([]any); ok {
				kept := make([]any, 0, len(data))
				for _, it := range data {
					if m, ok := it.(map[string]any); ok {
						if id, _ := m["id"].(string); allowed[id] {
							kept = append(kept, it)
						}
					}
				}
				doc["data"] = kept
				if b, err := json.Marshal(doc); err == nil {
					body = b
				}
			}
		}
	}
	entry.body = body
	return entry
}

// fetchModels is the pool's model list: the union of what every enabled
// account of group can serve. Accounts differ (each Modal proxy token
// reaches its own set of Endpoints, each OpenDesign key its own plan), so
// asking a single account would publish a fraction of the pool and hide
// models another account can take — a relay such as new-api never offers
// what it can't see. Which account actually serves a model is decided per
// request by the pool's own per-account catalogue, not here.
func (s *Server) fetchModels(ctx context.Context, cfg *config.Config, group string) []byte {
	if !s.cfg.Get().PoolEnabled(cfg.GroupPool(group)) {
		return nil
	}
	if cfg.GroupPool(group) == config.ProviderFactory {
		return factoryModels(cfg, group)
	}
	if cfg.GroupPool(group) == config.ProviderTokenHarbor {
		return s.thModels(cfg, group)
	}
	if config.IsOpenCode(cfg.GroupPool(group)) {
		if !cfg.OpenCode.Enabled {
			return nil
		}
		data := s.openCodeModels(cfg, group)
		if len(data) == 0 {
			return nil
		}
		b, _ := json.Marshal(map[string]any{"object": "list", "data": data})
		return b
	}
	seen := map[string]bool{}
	var data []any
	var object any = "list"
	failed, read := false, 0
	// every enabled account, servable this second or not: a cooling-down
	// account's models are still models this pool offers once it is back
	for _, a := range cfg.Accounts {
		if ctx.Err() != nil {
			return nil
		}
		if a.Group != group || !a.Enabled {
			continue
		}
		// Perch has no OpenAI-compatible /models: RuntimeBase is the app host,
		// where /models is a 307 to the web app. Its models come from the
		// catalogue the quota poller already read (/api/perchai/models), so
		// publish those instead of asking the host.
		if a.Provider == config.ProviderPerch {
			if ms := s.quota.View(a.ID).PublicModels(time.Now()); ms != nil {
				read++
				for _, id := range ms {
					if id == "" || seen[id] {
						continue
					}
					seen[id] = true
					data = append(data, map[string]any{"id": id, "object": "model", "owned_by": "perch"})
				}
			} else {
				failed = true
			}
			continue
		}
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, _ := http.NewRequestWithContext(c, http.MethodGet, cfg.RuntimeBase(a)+"/models", nil)
		egressid.Apply(req.Header, egressid.For(a.ID))
		req.Header.Set("Authorization", "Bearer "+a.RuntimeKey)
		req.Header.Set("Accept", "application/json")
		client := s.httpClient(a.ProxyURL)
		if a.Provider == config.ProviderX50 {
			client = s.x50HTTPClient(cfg, a.ProxyURL)
		} else if a.Provider == config.ProviderDeploy {
			client = s.deployHTTPClient(cfg, a.ProxyURL)
		} else if a.Provider == config.ProviderTencentCloudMaaS {
			client = s.tcmaasHTTPClient(cfg, a.ProxyURL)
		}
		if a.Provider == config.ProviderOllama {
			client = egressid.OllamaClient(client)
		} else if a.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(a.Provider) {
			client = opencode.NoRedirect(client)
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			failed = true
			continue
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		cancel()
		if err != nil || resp.StatusCode != http.StatusOK {
			failed = true
			continue
		}
		var doc struct {
			Object string `json:"object"`
			Data   []any  `json:"data"`
		}
		if json.Unmarshal(b, &doc) != nil {
			failed = true
			continue
		}
		read++
		if doc.Object != "" {
			object = doc.Object
		}
		for _, it := range doc.Data {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			mid, _ := m["id"].(string)
			if mid == "" {
				continue
			}
			// an id this account disables still counts if another enables it
			if enabled, ok := m["enabled"].(bool); ok && !enabled {
				continue
			}
			// publish the base model an alias stands for: each Modal proxy
			// token has its own hostname for the same model, so without this
			// three accounts running DeepSeek offer three different names
			base, _ := m["base_model_id"].(string)
			id := quota.PublicModelID(mid, base)
			if config.IsMistralFamily(a.Provider) || config.NativeChatOnly(a.Provider) {
				id = mid // base_model_id is ancestry, not an alias (e.g. fine-tunes).
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			entry := map[string]any{"id": id, "object": "model"}
			for _, k := range []string{"created", "owned_by", "context_length", "input_modalities",
				"max_output_length", "output_modalities", "supported_features", "supported_sampling_parameters"} {
				if v, ok := m[k]; ok {
					entry[k] = v
				}
			}
			if name, _ := m["name"].(string); name != "" {
				entry["name"] = name
			}
			// keep the upstream id visible without making it a second model:
			// a caller can still name it to target one account
			if id != mid {
				entry["upstream_ids"] = appendUpstream(entry["upstream_ids"], mid)
			}
			data = append(data, entry)
		}
	}
	if read == 0 || (failed && len(data) == 0) {
		// nobody could be read: fail, don't answer an empty catalogue
		return nil
	}
	out, err := json.Marshal(map[string]any{"object": object, "data": data})
	if err != nil {
		return nil
	}
	return out
}

var (
	concLimitRe = regexp.MustCompile(`concurrency limit exceeded\s*(\d+)\s*/\s*(\d+)`)
	rpmLimitRe  = regexp.MustCompile(`\brpm(?: limit exceeded)?\s*:?\s*(\d+)\s*/\s*(\d+)`)
	// factoryResetRe reads the window Factory names in its 402 body:
	// "You've reached your 5-hour standard usage limit (resets in 0h 52min)."
	factoryResetRe = regexp.MustCompile(`resets in\s*(?:(\d+)\s*h)?\s*(?:(\d+)\s*m)`)
)

// factoryQuotaReset is when the usage window Factory refused in a 402 comes
// back. Factory states the remaining time in the refusal itself, and the window
// is a fixed upstream measurement: retrying before it resets can only be
// refused again. A fixed short cooldown would therefore spend one rejected
// attempt per retry and keep telling the client "retry later" with a wait that
// is not the real one. Rewriting this as a per-request deadline needs a
// cooldown, so the answer is here rather than in the rule's fallback.
func factoryQuotaReset(lower string, now time.Time) (time.Time, bool) {
	m := factoryResetRe.FindStringSubmatch(lower)
	if m == nil {
		return time.Time{}, false
	}
	hours, _ := strconv.Atoi(m[1])
	minutes, _ := strconv.Atoi(m[2])
	if hours == 0 && minutes == 0 {
		return time.Time{}, false
	}
	d := time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute
	if d > 7*24*time.Hour {
		d = 7 * 24 * time.Hour
	}
	return now.Add(d), true
}

// membershipLimits reads the limits a tier_limit_exceeded refusal names:
// "membership concurrency limit exceeded 6/5" → concurrency 5, "rpm 61/60"
// → 60. lower is the lowercased body.
func membershipLimits(lower string) (conc, rpm int) {
	if !strings.Contains(lower, "tier_limit_exceeded") && !strings.Contains(lower, "limit exceeded") {
		return 0, 0
	}
	if m := concLimitRe.FindStringSubmatch(lower); m != nil {
		conc, _ = strconv.Atoi(m[2])
	}
	if m := rpmLimitRe.FindStringSubmatch(lower); m != nil {
		rpm, _ = strconv.Atoi(m[2])
	}
	return conc, rpm
}

// egressLabel names an account's outbound path without its credentials.
func egressLabel(proxyURL string) string {
	if proxyURL == "" {
		return "direct"
	}
	if u, err := url.Parse(proxyURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "proxy"
}

// appendUpstream adds an upstream id to a model entry's upstream_ids list.
func appendUpstream(v any, id string) []string {
	cur, _ := v.([]string)
	for _, x := range cur {
		if x == id {
			return cur
		}
	}
	return append(cur, id)
}

// upstreamBody rewrites a request's "model" to the id this account serves it
// by, leaving the bytes untouched when no translation is needed (the
// account's own catalogue already names the model).
func (s *Server) upstreamBody(cfg *config.Config, accountID, model string, body []byte) []byte {
	if model == "" || len(body) == 0 {
		return body
	}
	up := s.quota.View(accountID).UpstreamModel(model)
	if up == model {
		return body
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return body
	}
	obj["model"] = up
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}
