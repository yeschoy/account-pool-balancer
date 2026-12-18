# Mistral Anthropic Messages adapter

## 1. Scope / Trigger
`POST /v1/messages` on the `mistral` and `mistral-vip` pools. Mistral has no Messages endpoint, so the gateway converts the request to Mistral Chat Completions before the normal Mistral pipeline and converts the answer back. `/v1/messages/count_tokens` and other Messages sub-paths stay 404. Other pools are unaffected.

## 2. Signatures
- `mistralMessagesToChat(body []byte) (chat []byte, metadata any, err error)` (`internal/server/mistral_messages.go`): strict request conversion; `err` is a local 400 `invalid_request` in the Anthropic error envelope, no account is leased.
- `mistralMessagesWriter` wraps the response writer (outside the detail capture writer, so details show what the client received). JSON answers are converted per complete JSON document; SSE is converted event by event; `end()` runs at the start of `finish()`.
- `handleProxy` rewrites the request path to `/v1/chat/completions` for the rest of the pipeline. `requestLog.Path`, `InboundProtocol=anthropic` and detail `Path` keep `/v1/messages`.

## 3. Contracts
- Request: `system` (string or text blocks) → one system message joined with blank lines. User text/image (base64 → data URL, url) → Chat chunks. `tool_result` → `tool` message (text joined with newlines); its images follow as user content in original order. Assistant text → content, `thinking` → `reasoning_content` (the existing pipeline turns it into native thinking chunks), `redacted_thinking` dropped, `tool_use` → `tool_calls` with compacted original input bytes. A trailing assistant turn becomes `prefix:true`. Tool ids that are not 9 ASCII letters/digits map to a stable 9-character SHA-256/base62 id, identically for call and result.
- `tools` (custom only) → function tools; Anthropic server tools are refused. `tool_choice` auto/any/none/tool map to auto/any/none/named function; `disable_parallel_tool_use` → `parallel_tool_calls:false`. `stop_sequences` → `stop`.
- `thinking` enabled/adaptive/disabled → Chat `thinking:{type}` and `output_config.effort` → `reasoning_effort`, only for `mistralReasoningModel` models; other models ignore them. `budget_tokens` is not carried.
- Ignored: `metadata` (never sent upstream; kept on the routing object so Claude `metadata.user_id` still drives identity and redaction), `cache_control` everywhere, `service_tier`, `context_management`. Refused: `top_k`, document/search-result blocks, unknown root fields, other `output_config` keys, missing `max_tokens`.
- Anthropic-Version/Beta headers are not forwarded upstream.
- Response: `reasoning_content` → `thinking` block (empty signature), content → `text`, tool calls → `tool_use` (input must be a JSON object). finish `stop` → `end_turn`, `length`/`model_length` → `max_tokens`, `tool_calls` → `tool_use`. Usage: `input_tokens = prompt − cached`, `cache_read_input_tokens = cached`, `cache_creation_input_tokens = 0`; the stream sends zeros in `message_start` and full usage in `message_delta`.
- Logs/pricing keep Chat usage semantics (prompt includes cached), like other Mistral requests.
- Stream end: `[DONE]` or a recorded finish reason closes with `message_delta` + `message_stop`. No finish reason → one `error` event, never an invented stop. Upstream/committed error frames → Anthropic `error` events. Non-2xx JSON → Anthropic error envelope (existing envelopes pass through). A stream request answered with JSON is replayed as a complete event sequence.

## 4. Tests
`mistral_messages_test.go`: Claude Code shaped conversion (system/cache_control/metadata/thinking/tool ids/tool images/large integers), prefill and non-reasoning models, refusals, JSON and SSE end-to-end through the real handler (thinking + text + two tool calls, usage, request log path/session/cache rate), stream endings (finish without DONE, truncated, committed error, length), error envelopes, count_tokens 404, stream over JSON.

## 5. Not verified
No live Mistral key was used: the 9-character tool id rule, `prefix:true` and system-string behavior on DeepSeek/GLM hosted models rest on Mistral's documented Chat schema, not on a live probe. Real Claude Code end-to-end acceptance is pending.
