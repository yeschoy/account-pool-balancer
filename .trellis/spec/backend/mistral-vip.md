# Mistral VIP pool and session cache range

The VIP pool (`provider=mistral-vip`, group `mistral-vip`) is an independent
Mistral-family pool for one high-volume client. It reuses every Mistral
adapter (Chat/Responses conversion, cache hints, layout replay, quota reads,
transports) but owns its accounts, group, downstream keys, settings block
(`Config.MistralVIP`, JSON `mistralVip`), error/retry rules, routing, quota
polling budget, binding LRU and statistics.

## Family boundary

- `config.IsMistralFamily(p)` is the check for shared adapter behavior;
  `p == ProviderMistral` stays only where the behavior is Mistral-only:
  registration machine, error brand, the cache-audit upstream id helper.
- `cfg.ForProvider(ProviderMistralVIP)` swaps `out.Mistral = c.MistralVIP`, so
  adapter code reading `cfg.Mistral` sees the VIP block. A VIP-scoped config
  must never serve an original Mistral account (and vice versa).
- `ResolveProvider` only selects the VIP pool when declared explicitly; a bare
  `mstrl_` key still resolves to the original pool. Accounts cannot cross groups.
- Unsaved VIP routing: sticky, `wait-overflow`, 30000 ms wait, explicit TTL
  3600 s, fallback TTL 1800 s. Rules default to copies of the Mistral lists.
- Quota workspace reuse requires the same provider; the poller gives VIP its own
  concurrency budget.

## Real-cache improvements (VIP only)

- `maxSessionsPerAccount` (0 = unlimited, ≤100000): a new session prefers
  accounts below the bound-session cap; when all are full the cap is ignored.
  Existing bindings are never moved.
- `deprioritizeDropping` (default on): an account whose bound session dropped a
  warm cache (same account, binding hit, previous rate ≥50 %, now <10 %,
  prompt ≥4096) at least 3 times inside the window sorts behind others for new
  sessions. The view is rebuilt at most every 10 s with `TryLock`; the hot path
  loads one pointer.
- Both only reorder (`pool.demoteLocked`, stable tiers); admission still walks
  the whole order, so no request is refused because of them.

## Session cache range ("reported cache")

`mistralVip.cacheRange = {enabled, windowMin, minRequests, realRounds,
lowPercent, highPercent, lowerAbove, maxRoundPercent}`; unsaved
default is disabled 30/5/2/80/85/false/98; a legacy `includeFallback` is
accepted and ignored; a saved `maxRoundPercent: 0`
(older configs) means 98 (`RoundCap()`), otherwise it must be low–100. Validation: windowMin 1–1440, minRequests 0–1000,
realRounds 0–100, `0 < low ≤ high < 100`. Only the VIP save branch writes it.

Per request (`internal/server/mistral_cache_range.go`):

1. `newCacheRangeRequest` returns nil unless provider is VIP and the range
   or drop tracking is on. Without a routing fingerprint it keys the session
   by the message HMAC of the first system/user text (range only; routing
   identity is unchanged; `cacheRange.sessionInferred` in the request log),
   so a header-less client still gets rounds. That hash (~50 µs for 12 KB of
   first messages) is computed only when the range is enabled: drop tracking
   needs a bound account, which a header-less request never has. Disabled
   range on a header-less request: ~13 ns, 0 alloc. Every other pool
   pays one nil check per stream event (~4 ns, 0 alloc).
2. The decision is taken once, on the first frame with final usage and
   `prompt > 0`; Responses streams only on `response.completed` /
   `response.incomplete`. Order: disabled → warmup (`seen < realRounds`) →
   ramp (`seen+1 ≤ target`, unless `lowerAbove` applies) → `cacheRangeTarget`.
   The target round is `max(minRequests, realRounds+1)`; `remaining =
   target − seen` (≥ 1).
   Ramp (`cacheRangeRamp`): the per-round rate steps from the previous round's
   reported rate (`session.lastRep`, 0 for round 1, clamped to `low`) by
   `(low − prev) / remaining`, so round `target` reports `low` of its prompt;
   `want = ceil64(rate·prompt)` capped at `floor64(high·(sumP+prompt) − sumRep)`
   and `floor64(roundCap·prompt)`, never below `real`. The session total is not
   required to be in range during the ramp. Rates are the session total `Σreported / Σprompt`,
   never a per-round average. A session idle ≥ `windowMin` minutes restarts
   at round 1 (checked on plan and commit).
3. `cacheRangeTarget(sumP, sumRep, prompt, real, low, high, roundCap, lowerAbove, remaining)`
   (raising only after the target round, so `remaining = 1`; lowering also during the ramp)
   projects the remaining rounds as copies of this one
   (`projP = sumP + remaining·prompt`, `projRep = sumRep + remaining·real`):
   - session total including this request below `low`: extra
     `= ceil((low·projP − projRep) / remaining)`, `want = ceil64(real + extra)`
     capped at `floor64(high·(sumP+prompt) − sumRep)` and `floor64(roundCap·prompt)`,
     never below `real` (`ramping` before the target round, `subsidized` at or
     after it);
   - `lowerAbove` and above `high`: cut `= ceil((projRep − high·projP) /
     remaining)`, `want = floor64(real − cut)` clamped to at least
     `ceil64(low·(sumP+prompt) − sumRep)` and `ceil64(low·prompt)`, then
     `min(real, ·)` (`lowered`, `subsidy < 0`);
   - else report `real` (`in-range` / `above-range`).
   With `remaining = 1` the step closes the whole gap. When even 100% per
   round cannot reach `low` by the target round (low real rates in the real
   rounds with equal prompts), it keeps raising afterwards.
   A repeated usage frame in the same request keeps the decided value.
4. Only `cached_tokens` inside `prompt_tokens_details` / `input_tokens_details`
   (top-level usage or `response.usage`) is spliced; details are created if
   missing. prompt/completion/total tokens are untouched. SSE events with more
   than one `data:` line are not rewritten.
5. `confirm` commits what the client actually received; a failed rewrite is
   recorded as the real value with reason `rewrite-failed`.

Invariants (tests: `mistral_cache_range_test.go`):

- With `lowerAbove` off (default): reported ≥ real, a raise never above `roundCap` of the prompt (a higher real value stands),
  and never pushes the session total above `high`. Rounds ≤ realRounds are
  real; ramp rounds raise each response's own rate monotonically to `low`
  at the target round; after it the session total climbs at up to `roundCap`
  per round and stays in `[low, high]` once reached (above `high` only from
  real values).
- With `lowerAbove` on, only sessions above the range are lowered, each
  response stays ≥ `low` of its prompt and ≤ real; below/in-range
  behaviour is unchanged.
- `requestLog.CachedTokens`, `InputTokens`, cost, stats, quota stay real.
  `reportedCachedTokens` and `cacheRange{applied,reason,round,targetRound,
  rateBefore,rateAfter,realCached,reportedCached,subsidy,subsidyCost}` are added
  only when the range is enabled; `subsidyCost` is real cost − cost at the
  reported cached value from the pool price table.
- The ledger is memory-only: 64 shards (maphash), LRU 20000 sessions, each
  session only running sums (no event list), O(1) per request. Idle
  `windowMin` or a restart resets a session. Overview walks shards and is admin-only.
- Overview `cacheRange` (only for `provider=mistral-vip`) exposes last-`windowMin`-minutes
  totals, subsidy tokens/cost (raises only), `lowered`/`loweredTokens`/
  `loweredCost`, sessions in/below/above range (session `subsidyTokens` is
  net and may be negative), deprioritized accounts
  and the 50 most recent sessions by a 12-char fingerprint prefix, never the raw
  session id.

## Console

Top tab `Mistral VIP`; all Mistral pages except registration
(`isMistralRegPool`). `#mistral-settings` shows `#mistral-vip-settings` only
for VIP; the overview shows VIP cards and `#ov-cache-range-panel`; request logs
show `客户端缓存 N（+subsidy） · reason`. Web test: `mistral_vip_web_test.js`.
