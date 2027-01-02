package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"account-pool-balancer/internal/config"
)

// mistralWireObject is a view over already validated JSON. Replacement values
// are raw JSON; nil removes a field. Never decode unrelated numbers or collapse
// duplicate keys through a map. Each retained field owns its preceding comma,
// so consecutive removals cannot overlap (including at the end of an object).
type mistralWireField struct {
	key            string
	start, vs, end int
	value          []byte
	splice         func(*bytes.Buffer)
	spliceSize     int
	changed        bool
}

type mistralWireObject struct {
	body      []byte
	fields    []mistralWireField
	inline    [6]mistralWireField
	additions [][]byte
	end       int
}

func mistralInternKey(b []byte) string {
	switch string(b) {
	case "role":
		return "role"
	case "content":
		return "content"
	case "type":
		return "type"
	case "text":
		return "text"
	case "thinking":
		return "thinking"
	case "reasoning_content":
		return "reasoning_content"
	case "reasoning":
		return "reasoning"
	case "closed":
		return "closed"
	case "signature":
		return "signature"
	case "messages":
		return "messages"
	case "model":
		return "model"
	case "stream":
		return "stream"
	case "tools":
		return "tools"
	case "tool_calls":
		return "tool_calls"
	case "tool_call_id":
		return "tool_call_id"
	case "choices":
		return "choices"
	case "delta":
		return "delta"
	case "message":
		return "message"
	case "index":
		return "index"
	case "finish_reason":
		return "finish_reason"
	case "usage":
		return "usage"
	case "prompt_cache_key":
		return "prompt_cache_key"
	case "metadata":
		return "metadata"
	case "input":
		return "input"
	case "response":
		return "response"
	case "store":
		return "store"
	case "reasoning_effort":
		return "reasoning_effort"
	case "annotations":
		return "annotations"
	case "cache_control":
		return "cache_control"
	case "image_url":
		return "image_url"
	case "url":
		return "url"
	case "MimeType":
		return "MimeType"
	case "id":
		return "id"
	case "name":
		return "name"
	case "arguments":
		return "arguments"
	case "function":
		return "function"
	case "call_id":
		return "call_id"
	case "output":
		return "output"
	case "summary":
		return "summary"
	case "encrypted_content":
		return "encrypted_content"
	case "cached_tokens":
		return "cached_tokens"
	case "prompt_tokens_details":
		return "prompt_tokens_details"
	case "input_tokens_details":
		return "input_tokens_details"
	}
	return string(b)
}

func mistralUnquoteKey(raw []byte) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			return mistralInternKey(inner)
		}
	}
	var key string
	_ = json.Unmarshal(raw, &key)
	return key
}

func mistralUnquoteString(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		for i := 0; i < len(inner); i++ {
			if inner[i] < 0x20 || inner[i] == '"' {
				var s string
				err := json.Unmarshal(raw, &s)
				return s, err == nil
			}
		}
		return string(inner), true
	}
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err == nil
}

// mistralJSONStringCanonical reports whether a validated JSON string literal
// is already byte-identical to encoding/json.Marshal of its decoded value.
func hasByteSWAR(w, mask uint64) uint64 {
	x := w ^ mask
	return (x - 0x0101010101010101) &^ x & 0x8080808080808080
}

func mistralJSONStringCanonical(raw []byte) bool {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return false
	}
	inner := raw[1 : len(raw)-1]
	hasHigh := false
	i, n := 0, len(inner)
	for i < n {
		for i+8 <= n {
			w := binary.LittleEndian.Uint64(inner[i:])
			if w&0x8080808080808080 != 0 {
				break
			}
			bad := ((w - 0x2020202020202020) & 0x8080808080808080) |
				hasByteSWAR(w, 0x2222222222222222) | // '"'
				hasByteSWAR(w, 0x5c5c5c5c5c5c5c5c) | // '\\'
				hasByteSWAR(w, 0x3c3c3c3c3c3c3c3c) | // '<'
				hasByteSWAR(w, 0x3e3e3e3e3e3e3e3e) | // '>'
				hasByteSWAR(w, 0x2626262626262626) // '&'
			if bad != 0 {
				return false
			}
			i += 8
		}
		if i >= n {
			break
		}
		c := inner[i]
		if c < 0x20 || c == '\\' || c == '"' || c == '<' || c == '>' || c == '&' {
			return false
		}
		if c >= utf8.RuneSelf {
			hasHigh = true
			if c == 0xe2 && i+2 < n && inner[i+1] == 0x80 && (inner[i+2] == 0xa8 || inner[i+2] == 0xa9) {
				return false
			}
		}
		i++
	}
	return !hasHigh || utf8.Valid(inner)
}

const jsonHexDigits = "0123456789abcdef"

// appendJSONString writes s encoded identically to encoding/json.Marshal
// (escapeHTML=true) directly into out, avoiding intermediate slice allocations.
func appendJSONString(out *bytes.Buffer, s string) {
	out.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				out.WriteString(s[start:i])
			}
			switch b {
			case '\\', '"':
				out.WriteByte('\\')
				out.WriteByte(b)
			case '\b':
				out.WriteString(`\b`)
			case '\f':
				out.WriteString(`\f`)
			case '\n':
				out.WriteString(`\n`)
			case '\r':
				out.WriteString(`\r`)
			case '\t':
				out.WriteString(`\t`)
			default:
				out.WriteString(`\u00`)
				out.WriteByte(jsonHexDigits[b>>4])
				out.WriteByte(jsonHexDigits[b&0xf])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				out.WriteString(s[start:i])
			}
			out.WriteString(`\ufffd`)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				out.WriteString(s[start:i])
			}
			out.WriteString(`\u202`)
			out.WriteByte(jsonHexDigits[c&0xf])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		out.WriteString(s[start:])
	}
	out.WriteByte('"')
}

func scanMistralObject(body []byte) *mistralWireObject {
	open := skipSpace(body, 0)
	if open >= len(body) || body[open] != '{' {
		return nil
	}
	o := &mistralWireObject{body: body}
	o.fields = o.inline[:0]
	i := skipSpace(body, open+1)
	for i < len(body) && body[i] != '}' {
		ke := skipString(body, i)
		if ke < 0 {
			return nil
		}
		key := mistralUnquoteKey(body[i:ke])
		colon := skipSpace(body, ke)
		if colon >= len(body) || body[colon] != ':' {
			return nil
		}
		vs := skipSpace(body, colon+1)
		ve := skipValue(body, vs)
		if ve < 0 {
			return nil
		}
		o.fields = append(o.fields, mistralWireField{key: key, start: i, vs: vs, end: ve, value: body[vs:ve]})
		i = skipSpace(body, ve)
		if i < len(body) && body[i] == ',' {
			i = skipSpace(body, i+1)
		}
	}
	if i >= len(body) || body[i] != '}' {
		return nil
	}
	o.end = i
	return o
}

// field returns the last occurrence of key with its byte offsets, matching get().
func (o *mistralWireObject) field(key string) (mistralWireField, bool) {
	for i := len(o.fields) - 1; i >= 0; i-- {
		if o.fields[i].key == key {
			return o.fields[i], true
		}
	}
	return mistralWireField{}, false
}

// countMistralField reports how many occurrences of key the object carries.
func countMistralField(o *mistralWireObject, key string) int {
	n := 0
	for _, f := range o.fields {
		if f.key == key {
			n++
		}
	}
	return n
}

func (o *mistralWireObject) get(key string) []byte {
	for i := len(o.fields) - 1; i >= 0; i-- {
		if o.fields[i].key == key {
			return o.fields[i].value
		}
	}
	return nil
}

func (o *mistralWireObject) unique(keys ...string) error {
	for _, key := range keys {
		seen := false
		for _, f := range o.fields {
			if f.key == key {
				if seen {
					return fmt.Errorf("Mistral Chat duplicate %s is ambiguous; provide it once", key)
				}
				seen = true
			}
		}
	}
	return nil
}

func (o *mistralWireObject) set(key string, value []byte) {
	found := false
	for i := range o.fields {
		if o.fields[i].key == key {
			o.fields[i].value, o.fields[i].changed = value, true
			o.fields[i].splice, o.fields[i].spliceSize = nil, 0
			found = true
		}
	}
	if !found && value != nil {
		name, _ := json.Marshal(key)
		o.additions = append(o.additions, append(append(name, ':'), value...))
	}
}

func (o *mistralWireObject) changed() bool {
	if len(o.additions) != 0 {
		return true
	}
	for _, f := range o.fields {
		if f.changed {
			return true
		}
	}
	return false
}

func (o *mistralWireObject) spliceLen() int {
	prefix, tail := o.end, o.end
	if len(o.fields) > 0 {
		prefix, tail = o.fields[0].start, o.fields[len(o.fields)-1].end
	}
	n := prefix + (len(o.body) - tail)
	kept := false
	for i, f := range o.fields {
		if f.changed && f.value == nil && f.splice == nil {
			continue
		}
		if kept {
			n += f.start - o.fields[i-1].end
		}
		n += f.vs - f.start
		if f.splice != nil {
			n += f.spliceSize
		} else {
			n += len(f.value)
		}
		kept = true
	}
	for _, field := range o.additions {
		if kept {
			n++
		}
		n += len(field)
		kept = true
	}
	return n
}

func (o *mistralWireObject) render() []byte {
	if !o.changed() {
		return o.body
	}
	var out bytes.Buffer
	out.Grow(o.spliceLen())
	o.writeSplice(&out)
	return out.Bytes()
}

func (o *mistralWireObject) writeSplice(out *bytes.Buffer) {
	prefix, tail := o.end, o.end
	if len(o.fields) > 0 {
		prefix, tail = o.fields[0].start, o.fields[len(o.fields)-1].end
	}
	out.Write(o.body[:prefix])
	kept := false
	for i, f := range o.fields {
		if f.changed && f.value == nil && f.splice == nil {
			continue
		}
		if kept {
			// The separator before this field contains no other field bytes.
			out.Write(o.body[o.fields[i-1].end:f.start])
		}
		out.Write(o.body[f.start:f.vs])
		if f.splice != nil {
			f.splice(out)
		} else {
			out.Write(f.value)
		}
		kept = true
	}
	for _, field := range o.additions {
		if kept {
			out.WriteByte(',')
		}
		out.Write(field)
		kept = true
	}
	out.Write(o.body[tail:])
}

// Preserve the deployed cache-shard affinity behavior when updating master.
// A supplied X-Affinity wins; otherwise reuse the final private cache key.
func ensureMistralXAffinity(h http.Header, body []byte) {
	if h.Get("X-Affinity") != "" {
		return
	}
	if key := mistralFinalPromptCacheKey(body); key != "" {
		h.Set("X-Affinity", key)
	}
}

func mistralFinalPromptCacheKey(body []byte) string {
	o := scanMistralObject(body)
	if o == nil {
		return ""
	}
	raw := o.get("prompt_cache_key")
	if raw == nil || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// mistralRequestCacheKey keeps explicit downstream cache/session headers intact
// on the wire. Account affinity still uses the caller-scoped identity HMAC.
func mistralRequestCacheKey(cfg *config.Config, h http.Header, ident Identity) (string, string) {
	for _, name := range []string{"X-Prompt-Cache-Key", "Prompt-Cache-Key"} {
		if value, ok := validValue(headerValue(h, name)); ok {
			return value, "cache_header"
		}
	}
	for _, names := range [][]string{cfg.Routing.SessionHeaders, parentHeaders} {
		for _, name := range names {
			if value, ok := validValue(headerValue(h, name)); ok {
				return value, "session_header"
			}
		}
	}
	for _, sh := range sessionHeaders {
		if value, ok := validValue(headerValue(h, sh.name)); ok {
			return value, "session_header"
		}
	}
	if ident.Fingerprint != "" {
		return "apb-mistral-" + ident.Fingerprint, "session_hmac"
	}
	return "", ""
}

// prepareMistralRequest runs after strict JSON/model validation and original
// identity selection, but before account/RPM acquisition. Three exact models
// share reasoning controls; unrelated DeepSeek parameters stay Chat-only.
func prepareMistralRequest(body []byte, path, cacheKey string) ([]byte, string, error) {
	out, generated, _, err := prepareMistralRequestWithLayout(body, path, cacheKey, nil, "", nil, config.MistralChatMetadata{Mode: config.MistralChatMetadataOff})
	return out, generated, err
}

// prepareMistralRequestWithLayout fuses preparation, saved layout restoration,
// and all-keys plan metadata injection into one pass over messages and one
// root splice, avoiding redundant full-body copies and double thought encoding.
func prepareMistralRequestWithLayout(body []byte, path, cacheKey string, layouts *mistralLayouts, layoutScope string, layoutLog *mistralLayoutLog, planKey config.MistralChatMetadata) ([]byte, string, bool, error) {
	if path != "/v1/chat/completions" && path != "/v1/responses" {
		return body, "", false, nil
	}
	o := scanMistralObject(body)
	if o == nil {
		return body, "", false, nil
	}
	model := mistralString(o.get("model"))
	reasoningModel := mistralReasoningModel(model)
	if path == "/v1/chat/completions" && reasoningModel {
		if err := adaptMistralChatStore(o); err != nil {
			return nil, "", false, err
		}
	}
	deepSeek := path == "/v1/chat/completions" && model == "deepseek-v4-1-flash-1017"
	if deepSeek {
		if err := adaptMistralDeepSeekParameters(o); err != nil {
			return nil, "", false, err
		}
	}
	if reasoningModel {
		if err := adaptMistralReasoningParameters(o, path == "/v1/responses", model == "deepseek-v4-1-flash-1017"); err != nil {
			return nil, "", false, err
		}
	}
	for i := range o.fields {
		if key := o.fields[i].key; key == "messages" && path == "/v1/chat/completions" || key == "input" && path == "/v1/responses" {
			if still, changed := mistralStillImages(o.fields[i].value); changed {
				o.fields[i].value, o.fields[i].changed = still, true
			}
		}
	}
	if path == "/v1/chat/completions" {
		restoreScope := ""
		if layouts != nil && layoutScope != "" && layoutLog != nil && countMistralField(o, "messages") == 1 {
			restoreScope = layoutScope
		}
		for i := range o.fields {
			if o.fields[i].key != "messages" {
				continue
			}
			sp, changed, err := mistralChatMessagesSplice(o.fields[i].value, deepSeek, reasoningModel, layouts, restoreScope, layoutLog)
			if err != nil {
				return nil, "", false, err
			}
			if changed {
				// Defer writing the rewritten messages array directly into o.render()
				// so multi-MB histories are allocated and copied once instead of twice.
				o.fields[i].splice, o.fields[i].spliceSize, o.fields[i].changed = sp.write, sp.size, true
			}
		}
	}
	if path == "/v1/responses" {
		for i := range o.fields {
			if o.fields[i].key != "input" {
				continue
			}
			sp, changed, err := mistralResponsesInputSplice(o.fields[i].value)
			if err != nil {
				return nil, "", false, err
			}
			if changed {
				if err := o.unique("input"); err != nil {
					return nil, "", false, err
				}
				o.fields[i].splice, o.fields[i].spliceSize, o.fields[i].changed = sp.write, sp.size, true
			}
		}
	}
	generated := ""
	if o.get("prompt_cache_key") == nil && cacheKey != "" {
		generated = cacheKey
		key, _ := json.Marshal(generated)
		o.set("prompt_cache_key", key)
	}
	planKeyInjected := false
	if planKey.Mode == config.MistralChatMetadataAllKeys && mistralPlanKeyPath(path) && o.get("metadata") == nil {
		o.set("metadata", mistralPlanKeyTemplate(planKey))
		planKeyInjected = true
	}
	return o.render(), generated, planKeyInjected, nil
}

// planKeyTemplate is the validated Chat metadata template the pool may inject,
// or "off" when the pool has no plan-key mode. It never invents a template: an
// unconfigured pool keeps the caller's bytes exactly.
func planKeyTemplate(cfg *config.Config) config.MistralChatMetadata {
	if v, ok := cfg.Mistral.EffectiveChatMetadata(); ok {
		return v
	}
	return config.MistralChatMetadata{Mode: config.MistralChatMetadataOff}
}

// applyMistralPlanKey appends the plan-key client markers to one upstream body.
// Measured on 2026-11-27 with the three kevin-11.26 Vibe keys: a Chat request
// without metadata.call_source is always answered 402 billing_api_budget_exhausted
// (code 2303) — the workspace's $30 api_budget is spent while $300 vibe_budget
// is untouched — and the same request with call_source returns 200 and debits
// vibe_budget. The first-party client always sends it, which is why the official
// product works through the same endpoint.
//
// The rewrite is an append-only byte splice: every original byte, including a
// caller's own metadata object, keeps its position. Only an absent root
// metadata field is added; a present object (or explicit null) is the caller's
// own billing decision and stays untouched. The upstream ignores client_name
// alone, a root-level call_source and an empty metadata object (measured
// 402), so an injection must carry call_source to mean anything.
//
// Scope is Chat and Responses: measured 200/402/200 on Chat, Responses and
// Embeddings for the same three keys, while token counting and FIM are not
// verified and stay untouched.
//
// With mode chat-key the decision belongs to the sending account, so this runs
// in the attempt after selection and uses the workspace's read key type rather
// than the key string: an unread key is unknown and is not assumed to be Vibe.
func applyMistralPlanKey(body []byte, path string, t config.MistralChatMetadata, acct config.Account, vibe bool) ([]byte, bool) {
	if !mistralPlanKeyPath(path) {
		return body, false
	}
	switch t.Mode {
	case config.MistralChatMetadataAllKeys:
	case config.MistralChatMetadataChatKey:
		if !vibe {
			return body, false
		}
	default:
		return body, false
	}
	return appendMistralPlanKeyMetadata(body, t)
}

// mistralKeyIsVibe reports whether this account's key was read as a CHAT
// (Vibe) key, resolving an unknown type on demand. A key the pool has never
// read is not evidence of a Studio key: guessing "not Vibe" would silently keep
// sending the 402 the mode exists to fix, and guessing "Vibe" would attach a
// billing marker to a key that may not have that allowance. So an unknown type
// is read once (bounded, single-flight per account) and the answer comes from
// the workspace's own whoami — the only field that separates the two, as both
// key kinds are the same length and shape.
func (s *Server) mistralKeyIsVibe(ctx context.Context, acct config.Account) bool {
	if acct.Provider != "" && !config.IsMistralFamily(acct.Provider) {
		return false
	}
	if snap := s.quota.View(acct.ID); snap != nil && snap.Mistral != nil && snap.Mistral.KeyType != "" {
		return snap.Mistral.KeyType == "CHAT"
	}
	rctx, cancel := context.WithTimeout(ctx, mistralKeyTypeReadTimeout)
	defer cancel()
	leader, done := s.mistralTypeRead.enter(acct.ID)
	if !leader {
		// Wait for the in-flight single-flight read instead of guessing "not Vibe".
		select {
		case <-done:
		case <-rctx.Done():
			return false
		}
		snap := s.quota.View(acct.ID)
		return snap != nil && snap.Mistral != nil && snap.Mistral.KeyType == "CHAT"
	}
	defer s.mistralTypeRead.leave(acct.ID)
	if err := s.quota.RefreshNow(rctx, acct); err != nil {
		return false
	}
	snap := s.quota.View(acct.ID)
	return snap != nil && snap.Mistral != nil && snap.Mistral.KeyType == "CHAT"
}

const mistralKeyScopeRule = "mistral-key-scope-not-allowed"

// coolMistralKeyScopePeers extends a 403/1912 model cooldown to every other
// Mistral key read as the same type. The refusal names the key scope
// ("APIKeyScope.vibe"), not the workspace, so each Vibe key would otherwise
// cost one failed client request before the pool learned to skip it. A key
// whose type was never read is not assumed to share the scope.
func (s *Server) coolMistralKeyScopePeers(cfg *config.Config, acct config.Account, model string, until time.Time, status int, ruleID string) int {
	kind := s.mistralKeyType(acct.ID)
	if kind == "" || model == "" {
		return 0
	}
	n := 0
	for _, a := range cfg.Accounts {
		if a.ID == acct.ID || a.Provider != acct.Provider || s.mistralKeyType(a.ID) != kind {
			continue
		}
		s.pool.Cooldown(a.ID, model, until, status, ruleID, ruleID)
		n++
	}
	return n
}

func (s *Server) mistralKeyType(id string) string {
	if snap := s.quota.View(id); snap != nil && snap.Mistral != nil {
		return snap.Mistral.KeyType
	}
	return ""
}

// mistralKeyTypeReadTimeout bounds the one-off read that decides the plan-key
// scope. A slow or unreachable egress must not hold the request that triggered
// it: the pool retries the read on the next request instead.
const mistralKeyTypeReadTimeout = 20 * time.Second

// flightSet serializes one on-demand key-type read per account and lets
// concurrent callers share its result.
type flightSet struct {
	mu sync.Mutex
	on map[string]chan struct{}
}

func (f *flightSet) enter(id string) (leader bool, done <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.on == nil {
		f.on = map[string]chan struct{}{}
	}
	if ch, ok := f.on[id]; ok {
		return false, ch
	}
	ch := make(chan struct{})
	f.on[id] = ch
	return true, ch
}

func (f *flightSet) leave(id string) {
	f.mu.Lock()
	ch := f.on[id]
	delete(f.on, id)
	f.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// mistralPlanKeyPath lists the generation endpoints where the measured
// call_source routing applies. Token counting and FIM returned no evidence and
// therefore keep the caller's bytes exactly.
func mistralPlanKeyPath(path string) bool {
	return path == "/v1/chat/completions" || path == "/v1/responses"
}

// appendMistralPlanKeyMetadata performs the append-only splice. A body that
// already has a root metadata field is returned unchanged.
func appendMistralPlanKeyMetadata(body []byte, t config.MistralChatMetadata) ([]byte, bool) {
	open := skipSpace(body, 0)
	if open >= len(body) || body[open] != '{' {
		return body, false
	}
	o := scanMistralObject(body)
	if o == nil || o.get("metadata") != nil {
		return body, false
	}
	field := append([]byte(`"metadata":`), mistralPlanKeyTemplate(t)...)
	out := make([]byte, 0, len(body)+len(field)+1)
	out = append(out, o.body[:o.end]...)
	if len(o.fields) > 0 {
		out = append(out, ',')
	}
	out = append(out, field...)
	out = append(out, o.body[o.end:]...)
	return out, true
}

// mistralPlanKeyTemplate renders the constrained template as a JSON object.
// Values were validated at configuration time, so only known literals appear.
func mistralPlanKeyTemplate(t config.MistralChatMetadata) []byte {
	var b bytes.Buffer
	b.WriteString(`{"call_source":`)
	source, _ := json.Marshal(t.CallSource)
	b.Write(source)
	if t.ClientName != "" {
		name, _ := json.Marshal(t.ClientName)
		b.WriteString(`,"client_name":`)
		b.Write(name)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func mistralString(raw []byte) string {
	s, ok := mistralUnquoteString(raw)
	if !ok {
		return ""
	}
	return s
}

// Native Chat rejects even store:false for the three exact reasoning models.
// Only omit values that don't request persistence; leave metadata and history untouched.
func adaptMistralChatStore(o *mistralWireObject) error {
	if err := o.unique("store"); err != nil {
		return errors.New("Mistral Chat is stateless: duplicate store is not supported")
	}
	if store := o.get("store"); store != nil {
		if !bytes.Equal(store, []byte("false")) && !bytes.Equal(store, []byte("null")) {
			return errors.New("Mistral Chat is stateless: omit store or use false/null; store=true is not supported")
		}
		o.set("store", nil)
	}
	return nil
}

func adaptMistralDeepSeekParameters(o *mistralWireObject) error {
	// Observed DeepSeek Chat schema: temperature=1.62 is rejected with
	// less_than_equal/ctx.le=1.5. Validate before admission, never silently
	// clamp sampling intent or apply this bound to unverified models/paths.
	if err := o.unique("temperature"); err != nil {
		return err
	}
	if raw := o.get("temperature"); raw != nil && !bytes.Equal(raw, []byte("null")) {
		var temperature float64
		if json.Unmarshal(raw, &temperature) != nil || temperature > 1.5 {
			return errors.New("Mistral DeepSeek Chat temperature must be a number no greater than 1.5 or null; lower temperature or omit it; sampling was not changed")
		}
	}
	if err := o.unique("messages", "seed", "random_seed", "logit_bias", "verbosity", "user", "safety_identifier", "prompt_cache_retention", "prompt_cache_key", "metadata"); err != nil {
		return err
	}
	if seed := o.get("seed"); seed != nil {
		if !bytes.Equal(seed, []byte("null")) {
			n, valid := mistralSeed(seed)
			if !valid {
				return errors.New("Mistral Chat seed must be an integer or null; reproducibility cannot be silently discarded")
			}
			if native := o.get("random_seed"); native != nil {
				other, ok := mistralSeed(native)
				if !ok || n.Cmp(other) != 0 {
					return errors.New("Mistral Chat seed conflicts with explicit random_seed; neither value was overwritten")
				}
			} else {
				o.set("random_seed", seed)
			}
		}
		o.set("seed", nil)
	}
	if bias := o.get("logit_bias"); bias != nil {
		empty := bytes.Equal(bias, []byte("null"))
		if obj := scanMistralObject(bias); obj != nil && len(obj.fields) == 0 {
			empty = true
		}
		if !empty {
			return errors.New("Mistral DeepSeek Chat does not support nonempty logit_bias; requested token bias was not discarded")
		}
		o.set("logit_bias", nil)
	}
	if v := o.get("verbosity"); v != nil {
		if !bytes.Equal(v, []byte("null")) && mistralString(v) != "medium" {
			return errors.New("Mistral DeepSeek Chat does not support explicit verbosity; only null/default medium may be omitted")
		}
		o.set("verbosity", nil)
	}
	for _, key := range []string{"user", "safety_identifier"} {
		if v := o.get(key); v != nil {
			if !bytes.Equal(v, []byte("null")) && v[0] != '"' {
				return fmt.Errorf("Mistral Chat %s must be a string or null; it is only a compatibility label, not an upstream tracking/safety feature", key)
			}
			o.set(key, nil)
		}
	}
	if v := o.get("prompt_cache_retention"); v != nil {
		// OpenAI clients send these as cache-performance hints. Native Chat
		// has no retention field: keep its normal best-effort caching and
		// existing cache key, without promising a TTL or data-storage policy.
		var retention *string
		if err := json.Unmarshal(v, &retention); err != nil || retention != nil && *retention != "" && *retention != "in_memory" && *retention != "24h" {
			return errors.New("Mistral DeepSeek Chat prompt_cache_retention must be in_memory, 24h, empty or null; cache retention is best-effort")
		}
		o.set("prompt_cache_retention", nil)
	}
	return nil
}

func mistralReasoningModel(model string) bool {
	switch model {
	case "deepseek-v4-1-flash-1017", "zai-glm-5-3", "zai-glm-5-3-flash", "zai-glm-5-4":
		return true
	default:
		return false
	}
}

// Only shared reasoning controls belong here. Keep Chat store compatibility
// separate, and don't apply unrelated DeepSeek fields or rewrite Responses input.
//
// allowNone is for models whose upstream accepts effort "none". Measured
// 2026-12-11 on api.mistral.ai: deepseek-v4-1-flash-1017 answers none with zero
// reasoning tokens, while both GLM 5.3 models reject it (400, code 3051).
// For those models an unset effort (missing, null, "") means no thinking,
// unless the client explicitly switched thinking on.
func adaptMistralReasoningParameters(o *mistralWireObject, responses, allowNone bool) error {
	if err := o.unique("reasoning_effort", "reasoning", "prompt_cache_key", "metadata"); err != nil {
		return err
	}
	thinkingOn := false
	if !responses {
		if err := o.unique("messages", "thinking", "enable_thinking", "chat_template_kwargs"); err != nil {
			return err
		}
		if raw := o.get("thinking"); raw != nil {
			thinking := scanMistralObject(raw)
			if thinking == nil || len(thinking.fields) != 1 || thinking.fields[0].key != "type" {
				return errors.New("Mistral Chat thinking requires only type=enabled/disabled; budgets and unknown structures cannot be preserved")
			}
			kind := mistralString(thinking.get("type"))
			if kind != "enabled" && kind != "disabled" {
				return errors.New("Mistral Chat thinking.type must be enabled or disabled")
			}
			thinkingOn = thinkingOn || kind == "enabled"
			o.set("thinking", nil)
		}
		if raw := o.get("enable_thinking"); raw != nil {
			if !bytes.Equal(raw, []byte("true")) && !bytes.Equal(raw, []byte("false")) {
				return errors.New("Mistral Chat enable_thinking must be boolean")
			}
			thinkingOn = thinkingOn || bytes.Equal(raw, []byte("true"))
			o.set("enable_thinking", nil)
		}
		if raw := o.get("chat_template_kwargs"); raw != nil {
			// vLLM/SGLang clients pass thinking/template switches inside
			// chat_template_kwargs; Mistral Chat rejects the root field with
			// 422 code 3051 (extra_forbidden). Preserve boolean/typed thinking
			// intent into unset effort before dropping the unsupported wrapper.
			if !bytes.Equal(raw, []byte("null")) {
				kwargs := scanMistralObject(raw)
				if kwargs == nil {
					return errors.New("Mistral Chat chat_template_kwargs must be an object or null")
				}
				if err := kwargs.unique("enable_thinking", "thinking"); err != nil {
					return err
				}
				if v := kwargs.get("enable_thinking"); v != nil && !bytes.Equal(v, []byte("null")) {
					if !bytes.Equal(v, []byte("true")) && !bytes.Equal(v, []byte("false")) {
						return errors.New("Mistral Chat chat_template_kwargs.enable_thinking must be boolean or null")
					}
					thinkingOn = thinkingOn || bytes.Equal(v, []byte("true"))
				}
				if v := kwargs.get("thinking"); v != nil && !bytes.Equal(v, []byte("null")) {
					switch {
					case bytes.Equal(v, []byte("true")):
						thinkingOn = true
					case bytes.Equal(v, []byte("false")):
					default:
						nested := scanMistralObject(v)
						if nested == nil || len(nested.fields) != 1 || nested.fields[0].key != "type" {
							return errors.New("Mistral Chat chat_template_kwargs.thinking must be boolean, null, or {type:enabled|disabled}")
						}
						kind := mistralString(nested.get("type"))
						if kind != "enabled" && kind != "disabled" {
							return errors.New("Mistral Chat chat_template_kwargs.thinking.type must be enabled or disabled")
						}
						thinkingOn = thinkingOn || kind == "enabled"
					}
				}
			}
			o.set("chat_template_kwargs", nil)
		}
	}
	unset := []byte(`"high"`)
	if allowNone && !thinkingOn {
		unset = []byte(`"none"`)
	}
	normalize := func(raw []byte) []byte { return mistralReasoningEffort(raw, allowNone, unset) }

	flat := o.get("reasoning_effort")
	effort := normalize(flat)
	raw := o.get("reasoning")
	var reasoning *mistralWireObject
	if raw != nil && !(responses && bytes.Equal(raw, []byte("null"))) {
		reasoning = scanMistralObject(raw)
		if reasoning == nil {
			return errors.New("Mistral reasoning requires only effort for Chat, or a native reasoning object/null for Responses")
		}
		if err := reasoning.unique("effort"); err != nil {
			return err
		}
		if !responses && (len(reasoning.fields) != 1 || reasoning.fields[0].key != "effort") {
			return errors.New("Mistral Chat reasoning requires only effort; unknown structures and additional fields cannot be preserved")
		}
		if nested := reasoning.get("effort"); nested != nil {
			alias := normalize(nested)
			switch {
			case flat == nil || allowNone && mistralEffortUnset(flat):
				effort = alias
			case allowNone && mistralEffortUnset(nested):
			case mistralString(effort) != mistralString(alias):
				return errors.New("Mistral reasoning.effort conflicts with explicit reasoning_effort")
			}
		}
	}
	if responses {
		if reasoning == nil {
			o.set("reasoning", append(append([]byte(`{"effort":`), effort...), '}'))
		} else if !bytes.Equal(reasoning.get("effort"), effort) {
			reasoning.set("effort", effort)
			o.set("reasoning", reasoning.render()) // preserve summary and all other native fields
		}
		if flat != nil {
			o.set("reasoning_effort", nil)
		}
	} else {
		if !bytes.Equal(flat, effort) {
			o.set("reasoning_effort", effort)
		}
		if raw != nil {
			o.set("reasoning", nil)
		}
	}
	return nil
}

func mistralReasoningEffort(raw []byte, allowNone bool, unset []byte) []byte {
	if allowNone && mistralEffortUnset(raw) {
		return unset
	}
	switch mistralString(raw) {
	case "low", "high", "max":
		return raw
	case "none":
		if allowNone {
			return raw
		}
	}
	return []byte(`"high"`)
}

func mistralEffortUnset(raw []byte) bool {
	return raw == nil || bytes.Equal(raw, []byte("null")) || len(raw) > 0 && raw[0] == '"' && mistralString(raw) == ""
}

func mistralSeed(raw []byte) (*big.Int, bool) {
	// JSON was validated already. Do not round through float64 or accept a
	// fractional/exponential representation that would require rewriting it.
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) || bytes.ContainsAny(raw, ".eE") {
		return nil, false
	}
	return new(big.Int).SetString(string(raw), 10)
}

func mistralChatMessages(raw []byte, deepSeek, reasoningAlias bool) ([]byte, bool, error) {
	return mistralChatMessagesWithLayout(raw, deepSeek, reasoningAlias, nil, "", nil)
}

type mistralMessageEdit struct {
	start, end int
	msg        *mistralWireObject
}

type mistralMessagesSplice struct {
	write func(*bytes.Buffer)
	size  int
}

func mistralChatMessagesWithLayout(raw []byte, deepSeek, reasoningAlias bool, layouts *mistralLayouts, layoutScope string, layoutLog *mistralLayoutLog) ([]byte, bool, error) {
	sp, changed, err := mistralChatMessagesSplice(raw, deepSeek, reasoningAlias, layouts, layoutScope, layoutLog)
	if err != nil || !changed {
		return raw, changed, err
	}
	var out bytes.Buffer
	out.Grow(sp.size)
	sp.write(&out)
	return out.Bytes(), true, nil
}

func mistralChatMessagesSplice(raw []byte, deepSeek, reasoningAlias bool, layouts *mistralLayouts, layoutScope string, layoutLog *mistralLayoutLog) (*mistralMessagesSplice, bool, error) {
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false, nil // native validation owns unrelated malformed messages
	}
	var edits []mistralMessageEdit
	for i := skipSpace(raw, 1); raw[i] != ']'; {
		end := skipValue(raw, i)
		message := scanMistralObject(raw[i:end])
		if message != nil {
			role := mistralString(message.get("role"))
			var origContent []byte
			if layoutScope != "" && role == "assistant" {
				origContent = message.get("content")
			}
			if deepSeek || reasoningAlias || message.get("reasoning_content") != nil {
				if err := message.unique("role"); err != nil {
					return nil, false, err
				}
			}
			// GLM also rejects the developer role. Share only this instruction
			// alias; its other native parameters/content stay outside DeepSeek cleanup.
			if (deepSeek || reasoningAlias) && role == "developer" {
				message.set("role", []byte(`"system"`))
			}
			if deepSeek {
				shapeRole := role
				if role == "developer" {
					shapeRole = "system" // already renamed on the wire just above
				}
				if err := mistralDeepSeekContentShape(message, shapeRole); err != nil {
					return nil, false, err
				}
			}
			if deepSeek && role == "user" {
				if err := mistralUserImages(message); err != nil {
					return nil, false, err
				}
			}
			if role == "assistant" {
				if err := mistralAssistantEmptyAnnotations(message); err != nil {
					return nil, false, err
				}
			}
			if deepSeek && (role == "user" || role == "assistant" || role == "tool") {
				if err := mistralDeepSeekTextChunks(message, role); err != nil {
					return nil, false, err
				}
			}
			if role == "assistant" {
				if deepSeek {
					if err := mistralDeepSeekToolCalls(message); err != nil {
						return nil, false, err
					}
				}
				// Every Mistral model rejects the OpenAI/Anthropic history
				// extensions as extra_forbidden (measured 2026-11-28: the same
				// 422 for reasoning_content, reasoning and thinking on
				// mistral-small-latest), and all of them accept the native
				// thinking chunk that carries the same thought. So the extra
				// field is consumed for every model, not only the three exact
				// reasoning models: dropping it would turn a 422 into a silent
				// loss of the model's own reasoning on the next turn.
				reasoning, err := mistralLegacyThoughtFields(message)
				if err != nil {
					return nil, false, err
				}
				// All three reasoning models use Mistral's native typed chunks.
				// Preserve legacy assistant reasoning via the same representation.
				if alias := message.get("reasoning"); reasoningAlias && alias != nil && reasoning == nil {
					if err := message.unique("reasoning", "reasoning_content", "content"); err != nil {
						return nil, false, err
					}
					var aliased, canonical *string
					if json.Unmarshal(alias, &aliased) != nil {
						return nil, false, errors.New("Mistral assistant reasoning must be a string or null")
					}
					if reasoning != nil && json.Unmarshal(reasoning, &canonical) != nil {
						return nil, false, errors.New("Mistral assistant reasoning_content must be a string or null")
					}
					// Some relays replay a space-only canonical placeholder next to
					// the full alias. Compare meaningful thoughts, but never trim
					// the selected original text or prefer one real conflict.
					aliasHasThought := aliased != nil && strings.TrimSpace(*aliased) != ""
					canonicalHasThought := canonical != nil && strings.TrimSpace(*canonical) != ""
					if aliasHasThought && canonicalHasThought && *aliased != *canonical {
						return nil, false, errors.New("Mistral assistant reasoning conflicts with reasoning_content; neither thought was discarded")
					}
					if reasoning == nil || canonical == nil || !canonicalHasThought {
						reasoning = alias
					}
					message.set("reasoning", nil)
				}
				applyLayout := func(answer, thought string) (bool, error) {
					r, found, lerr := layouts.get(layouts.textKey(layoutScope, answer, thought))
					var rendered []byte
					if found && lerr == nil {
						rendered, lerr = r.render(answer, thought)
					}
					switch {
					case errors.Is(lerr, errMistralLayout):
						layoutLog.Fallback++
						return false, nil
					case lerr != nil:
						return false, lerr
					case !found:
						layoutLog.Unknown++
						if r.State == "unavailable" {
							layoutLog.Unrecovered++
						}
						if thought != "" || r.State == "unavailable" {
							layoutLog.Fallback++
						}
						return false, nil
					default:
						layouts.refresh(r)
						message.set("content", rendered)
						message.set("reasoning_content", nil)
						layoutLog.Restored++
						return true, nil
					}
				}
				restored, layoutChecked, hasNative := false, false, false
				if layoutScope != "" {
					if err := message.unique("content"); err != nil {
						return nil, false, err
					}
					hasNative = mistralHasNativeThinking(origContent)
					if hasNative {
						layoutLog.Native++
						layoutChecked = true
					} else {
						if reasoning != nil {
							if err := message.unique("content", "reasoning_content"); err != nil {
								return nil, false, err
							}
						}
						curContent := message.get("content")
						isScalarOrEmpty := len(curContent) == 0 || curContent[0] == '"' || bytes.Equal(curContent, []byte("null"))
						if isScalarOrEmpty {
							var thought string
							if reasoning != nil {
								var ok bool
								if thought, ok = mistralUnquoteString(reasoning); !ok {
									return nil, false, errors.New("Mistral assistant reasoning_content must be a string or null")
								}
							}
							var answer string
							if len(curContent) > 0 && curContent[0] == '"' {
								var ok bool
								if answer, ok = mistralUnquoteString(curContent); !ok {
									return nil, false, errors.New("Mistral assistant content must be text, chunks or null to preserve reasoning")
								}
							}
							var lerr error
							restored, lerr = applyLayout(answer, thought)
							if lerr != nil {
								return nil, false, lerr
							}
							layoutChecked = true
						}
					}
				}
				if !restored && reasoning != nil {
					if err := message.unique("content", "reasoning_content"); err != nil {
						return nil, false, err
					}
					// Dedupe against native thought for every model: the chunk
					// form is what all of them accept, so the same-thought case
					// must not be prepended twice.
					if err := mistralAssistantReasoning(message, reasoning, true); err != nil {
						return nil, false, err
					}
				}
				if !layoutChecked && layoutScope != "" && !hasNative {
					if answer, thought, ok := mistralLayoutPlain(message.get("content")); ok {
						if _, lerr := applyLayout(answer, thought); lerr != nil {
							return nil, false, lerr
						}
					} else {
						layoutLog.Unknown++
					}
				}
			}
			if message.changed() {
				edits = append(edits, mistralMessageEdit{start: i, end: end, msg: message})
			}
		}
		i = skipSpace(raw, end)
		if raw[i] == ',' {
			i = skipSpace(raw, i+1)
		}
	}
	if len(edits) == 0 {
		return nil, false, nil
	}
	size := len(raw)
	for _, e := range edits {
		size += e.msg.spliceLen() - (e.end - e.start)
	}
	return &mistralMessagesSplice{
		size: size,
		write: func(out *bytes.Buffer) {
			last := 0
			for _, e := range edits {
				out.Write(raw[last:e.start])
				e.msg.writeSplice(out)
				last = e.end
			}
			out.Write(raw[last:])
		},
	}, true, nil
}

// Mistral's native vision form accepts a string URL. Remove only empty
// NewAPI MimeType metadata, then unwrap URL-only objects; retain real options.
func mistralUserImages(message *mistralWireObject) error {
	content := message.get("content")
	if len(content) == 0 || content[0] != '[' {
		return nil
	}
	if err := message.unique("content"); err != nil {
		return err
	}
	if !bytes.Contains(content, []byte(`"image_url"`)) && !bytes.Contains(content, []byte(`\u`)) {
		return nil // pure-text content arrays need no image decoding or copies
	}
	var chunks []json.RawMessage
	_ = json.Unmarshal(content, &chunks)
	changed := false
	for i, raw := range chunks {
		chunk := scanMistralObject(raw)
		if chunk == nil || mistralString(chunk.get("type")) != "image_url" {
			continue
		}
		if err := chunk.unique("type", "image_url"); err != nil {
			return err
		}
		image := scanMistralObject(chunk.get("image_url"))
		if image == nil {
			continue // already native or unrelated malformed input: retain upstream validation
		}
		if err := image.unique("url", "MimeType"); err != nil {
			return err
		}
		fields := len(image.fields)
		mime := image.get("MimeType")
		if bytes.Equal(mime, []byte(`""`)) || bytes.Equal(mime, []byte("null")) {
			// NewAPI may leak this empty internal field; Mistral rejects it.
			image.set("MimeType", nil)
			fields--
			chunk.set("image_url", image.render())
			chunks[i], changed = chunk.render(), true
		}
		if fields != 1 || image.get("url") == nil {
			continue // never drop detail or any other requested option
		}
		url := image.get("url")
		if len(url) == 0 || url[0] != '"' {
			return errors.New("Mistral DeepSeek user image_url.url must be a string")
		}
		chunk.set("image_url", url)
		chunks[i], changed = chunk.render(), true
	}
	if changed {
		content, _ = json.Marshal(chunks)
		message.set("content", content)
	}
	return nil
}

// Compare decoded text exactly, without trimming or rebuilding native chunks.
// Equal legacy/native representations describe one thought, not two. Preserve
// the native order, text-part boundaries, closed flags and original JSON bytes.
func mistralNativeThoughtMatches(chunks []json.RawMessage, text string) bool {
	found, offset := false, 0
	for _, raw := range chunks {
		view := scanMistralObject(raw)
		if view == nil {
			return false
		}
		if mistralString(view.get("type")) != "thinking" {
			continue
		}
		if view.unique("type", "thinking", "closed", "signature") != nil {
			return false
		}
		var rawParts []json.RawMessage
		if json.Unmarshal(view.get("thinking"), &rawParts) != nil {
			return false
		}
		for _, part := range rawParts {
			p := scanMistralObject(part)
			if p == nil || p.unique("type", "text") != nil {
				return false
			}
		}
		var chunk map[string]json.RawMessage
		if json.Unmarshal(raw, &chunk) != nil {
			return false
		}
		parts, err := mistralThinkingTextParts(chunk)
		if err != nil {
			return false
		}
		for _, part := range parts {
			if !strings.HasPrefix(text[offset:], part) {
				return false
			}
			offset += len(part)
		}
		found = true
	}
	return found && offset == len(text)
}

// mistralLegacyThoughtFields removes the thinking aliases a Chat history may
// carry and returns the thought they hold, as the raw JSON string the alias
// used. Every Mistral model rejects these fields as extra_forbidden (measured
// 2026-11-28: reasoning_content, reasoning and thinking all 422 on
// mistral-small-latest), while all of them accept the native thinking chunk —
// so the value is kept, not dropped, and the caller rewrites it.
//
// The aliases are folded in a fixed order (reasoning, then thinking) because
// which one a client sends depends on the source model. Only a blank value
// loses to a real thought; two different real thoughts cannot be merged without
// inventing one, so they are refused locally instead of forwarded.
func isJSONHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func mistralValidJSONString(raw []byte) bool {
	end, ok := validJSONString(raw, 0)
	return ok && end == len(raw)
}

func mistralLegacyThoughtFields(message *mistralWireObject) ([]byte, error) {
	chosen := message.get("reasoning_content")
	rawReasoning := message.get("reasoning")
	rawThinking := message.get("thinking")
	if chosen == nil && rawReasoning == nil && rawThinking == nil {
		return nil, nil
	}
	if err := message.unique("reasoning_content", "reasoning", "thinking"); err != nil {
		return nil, err
	}
	// When no competing alias is present, validate reasoning_content in place
	// without allocating a decoded string copy of the full thought text.
	if rawReasoning == nil && rawThinking == nil {
		if bytes.Equal(chosen, []byte("null")) {
			message.set("reasoning_content", nil)
			return nil, nil
		}
		if !mistralValidJSONString(chosen) {
			return nil, errors.New("Mistral assistant reasoning_content must be a string or null")
		}
		message.set("reasoning_content", nil)
		return chosen, nil
	}
	var chosenText *string
	if chosen != nil {
		if json.Unmarshal(chosen, &chosenText) != nil {
			return nil, errors.New("Mistral assistant reasoning_content must be a string or null")
		}
	}
	// An explicit null canonical field is no thought at all.
	if chosenText == nil {
		chosen = nil
	}
	for _, entry := range [2]struct {
		key string
		raw []byte
	}{{"reasoning", rawReasoning}, {"thinking", rawThinking}} {
		if entry.raw == nil {
			continue
		}
		var text *string
		if json.Unmarshal(entry.raw, &text) != nil {
			return nil, errors.New("Mistral assistant " + entry.key + " must be a string or null")
		}
		if text != nil && strings.TrimSpace(*text) != "" {
			if chosenText != nil && strings.TrimSpace(*chosenText) != "" && *chosenText != *text {
				return nil, errors.New("Mistral assistant " + entry.key + " conflicts with reasoning_content; neither thought was discarded")
			}
			chosen, chosenText = entry.raw, text
		}
		message.set(entry.key, nil)
	}
	// The canonical field is removed here too; the caller re-adds the thought
	// as a native chunk through mistralAssistantReasoning.
	message.set("reasoning_content", nil)
	return chosen, nil
}

func mistralAssistantReasoning(message *mistralWireObject, reasoning []byte, preserveNative bool) error {
	var text string
	reasoningCanonical := mistralJSONStringCanonical(reasoning)
	if reasoningCanonical {
		if len(reasoning) > 2 {
			text = "nonempty"
		}
	} else {
		var ok bool
		if text, ok = mistralUnquoteString(reasoning); !ok {
			return errors.New("Mistral assistant reasoning_content must be a string or null")
		}
	}
	if text != "" {
		var answerRaw []byte
		var answerText string
		hasAnswer := false
		var existing []json.RawMessage
		content := message.get("content")
		isArray := len(content) != 0 && content[0] == '['
		switch {
		case len(content) == 0 || bytes.Equal(content, []byte("null")):
		case content[0] == '"':
			hasAnswer = true
			if mistralJSONStringCanonical(content) {
				answerRaw = content
			} else {
				answerText = mistralString(content)
			}
		case isArray:
			if reasoningCanonical {
				text = string(reasoning[1 : len(reasoning)-1])
			}
			_ = json.Unmarshal(content, &existing)
			if preserveNative && mistralNativeThoughtMatches(existing, text) {
				message.set("reasoning_content", nil)
				return nil
			}
		default:
			return errors.New("Mistral assistant content must be text, chunks or null to preserve reasoning")
		}

		// Match encoding/json's historical sorted keys and escaping. Write the
		// scalar case into one array instead of allocating the two chunks first.
		const thinkingStart, thinkingEnd = `{"thinking":[{"text":`, `,"type":"text"}],"type":"thinking"}`
		const answerStart, answerEnd = `,{"text":`, `,"type":"text"}`
		size := 2 + len(thinkingStart) + len(reasoning) + 16 + len(thinkingEnd)
		if hasAnswer {
			size += len(answerStart) + len(content) + 16 + len(answerEnd)
		}
		var buf bytes.Buffer
		buf.Grow(size)
		buf.WriteByte('[')
		buf.WriteString(thinkingStart)
		if reasoningCanonical {
			buf.Write(reasoning)
		} else {
			appendJSONString(&buf, text)
		}
		buf.WriteString(thinkingEnd)
		var joined []byte
		if isArray {
			// The established array encoder compacts the existing chunks too.
			joined, _ = json.Marshal(append([]json.RawMessage{buf.Bytes()[1:]}, existing...))
		} else {
			if hasAnswer {
				buf.WriteString(answerStart)
				if answerRaw != nil {
					buf.Write(answerRaw)
				} else {
					appendJSONString(&buf, answerText)
				}
				buf.WriteString(answerEnd)
			}
			buf.WriteByte(']')
			joined = buf.Bytes()
		}
		message.set("content", joined)
	}
	message.set("reasoning_content", nil)
	return nil
}
