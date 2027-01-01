const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, 'web/app.js'), 'utf8');
const css = fs.readFileSync(path.join(__dirname, 'web/app.css'), 'utf8');

const context = {
  esc: (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])),
  num: (n) => Number(n ?? 0).toLocaleString('zh-CN'),
  pct: (v) => (Number(v) * 100).toFixed(1) + '%',
  fmtTime: (t) => t || '—',
};
vm.createContext(context);
const start = source.indexOf('const GO_CACHE_LABEL =');
const end = source.indexOf('async function resetCacheRate(');
vm.runInContext(source.slice(start, end), context);

const sample = {
  accounts: 21,
  stats: { total: { cah: 10, ar: 20, bh: 18, dn: 10, dm: 1500, tn: 5, tm: 500 } },
  go: {
    inFlight: 3,
    capacity: 0,
    unlimitedAccounts: 21,
    quotaFresh: 21,
    quotaUnknown: 0,
    quotaExhausted: 0,
    policyPaused: 0,
    bannedAccounts: 0,
    egress: { verified: 21 },
    bindings: { cache: 12, sessions: 5, responses: 2 },
    budget: {
      rolling: { key: 'rolling', unitUsd: 20, totalUsd: 420, usedUsd: 14, remainingUsd: 406, usedPercent: 3.3, accounts: 21 },
      weekly: { key: 'weekly', unitUsd: 50, totalUsd: 1050, usedUsd: 48.5, remainingUsd: 1001.5, usedPercent: 4.6, accounts: 21 },
      monthly: { key: 'monthly', unitUsd: 100, totalUsd: 2100, usedUsd: 47, remainingUsd: 2053, usedPercent: 2.2, accounts: 21 },
      freshAccounts: 21,
      unknownAccounts: 0,
      excludedAccounts: 0,
    },
    quotas: [
      {
        accountId: 'a1',
        name: 'go-11',
        fresh: true,
        usageAt: '2026-12-30T01:36:16+08:00',
        usage: {
          rolling: { usedPercent: 13, remainingPercent: 87, resetsAt: '2026-12-29T21:47:13Z' },
          weekly: { usedPercent: 18, remainingPercent: 82, resetsAt: '2027-01-04T00:00:00Z' },
          monthly: { usedPercent: 9, remainingPercent: 91, resetsAt: '2027-01-29T07:46:04Z' },
        },
      },
    ],
  },
};

const cards = context.goBudgetCards(sample);
assert.equal(cards.length, 3);
assert.equal(cards[0][0], '总 5h 限额剩余');
assert.equal(cards[0][1], '$406.00');
assert.match(cards[0][2], /共 \$420\.00.*已用 \$14\.00 \(3\.3%\).*21 个账号.*\$20\/号/);
assert.equal(cards[1][0], '总周限剩余');
assert.equal(cards[1][1], '$1,001.50');
assert.match(cards[1][2], /共 \$1,050\.00.*已用 \$48\.50 \(4\.6%\).*\$50\/号/);
assert.equal(cards[2][0], '总月限剩余');
assert.equal(cards[2][1], '$2,053.00');
assert.match(cards[2][2], /共 \$2,100\.00.*已用 \$47\.00 \(2\.2%\).*\$100\/号/);

// Empty/unknown budget should show 未知 instead of $0.00
const emptyCards = context.goBudgetCards({
  go: {
    budget: {
      rolling: { unitUsd: 20, accounts: 0 },
      weekly: { unitUsd: 50, accounts: 0 },
      monthly: { unitUsd: 100, accounts: 0 },
      unknownAccounts: 2,
      excludedAccounts: 1,
    },
  },
});
assert.equal(emptyCards[0][1], '未知');
assert.match(emptyCards[0][2], /未知 2/);
assert.match(emptyCards[0][2], /停用\/隔离 1 不计/);

// Quota windows HTML renders 3 summary bars + detail and obeys CSP (no inline style=)
const html = context.goQuotaWindows(sample.go);
assert.match(html, /总 5h 限额（\$20\/号）/);
assert.match(html, /\$406\.00.*\/ \$420\.00/);
assert.match(html, /总周限（\$50\/号）/);
assert.match(html, /\$1,001\.50.*\/ \$1,050\.00/);
assert.match(html, /总月限（\$100\/号）/);
assert.match(html, /\$2,053\.00.*\/ \$2,100\.00/);
assert.match(html, /go-11/);
assert.doesNotMatch(html, /style=/i);
assert.match(css, /\.win-sep\b/);

// 3h -> 10h usage & replenishment prediction cards + panel tests
const forecastSample = {
  ...sample,
  go: {
    ...sample.go,
    bannedAccounts: 1,
    recent5h: {
      windowMinutes: 300,
      activeMinutes: 142,
      requests: 320,
      success: 312,
      failed: 6,
      cancelled: 2,
      promptTokens: 480000,
      outputTokens: 64000,
      cachedTokens: 320000,
      inputKnownRequests: 312,
      outputKnownRequests: 312,
      cacheKnownRequests: 312,
      cachePromptTokens: 480000,
      cacheCachedTokens: 320000,
      costUsd: 42.5,
      last1hRequests: 90,
      last1hCostUsd: 12.0,
      last3hActiveMinutes: 110,
      last3hRequests: 210,
      last3hSuccess: 205,
      last3hFailed: 4,
      last3hCancelled: 1,
      last3hPromptTokens: 300000,
      last3hOutputTokens: 40000,
      last3hCachedTokens: 200000,
      last3hCostUsd: 30.0,
      last24hRequests: 1200,
      last24hCostUsd: 140.0,
      rollingQuotaUsedUsd: 50.0,
      rollingQuotaRemainingUsd: 10.0,
      effectiveRemainingUsd: 60.0,
    },
    prediction: {
      status: 'shortage',
      demandSource: 'rolling-quota',
      targetUtilization: 0.9,
      safeRollingUnitUsd: 18,
      demand3hUsd: 36.0,
      projected10hUsd: 120.0,
      shortfallUsd: 60.0,
      demand5hUsd: 50.0,
      hourlyBurnUsd: 12.0,
      projected5hFrom1hUsd: 70.59,
      currentFreshAccounts: 3,
      effectiveAccounts: 2,
      unknownAccounts: 0,
      rollingExhausted: 1,
      weeklyExhausted: 1,
      monthlyExhausted: 0,
      effectiveRemainingUsd: 60.0,
      rollingRawTotal: 6,
      rollingRecommendedTotal: 7,
      rollingAddRaw: 3,
      recommendedAdd: 4,
      peak5hRecommendedTotal: 4,
      peak5hRecommendedAdd: 2,
      weeklyDemandUsd: 2016.0,
      weeklyRecommendedTotal: 45,
      weeklyRecommendedAdd: 43,
      rollingRunwayHours: 5.0,
      weeklyRunwayHours: 11.5,
      monthlyRunwayHours: 55.2,
    },
  },
};

const fCards = context.goForecastCards(forecastSample);
assert.equal(fCards.length, 2);
assert.equal(fCards[0][0], '近 3h 用量');
assert.equal(fCards[0][1], '$36.00');
assert.match(fCards[0][2], /上游 5h 额度折算近 3h.*预估 10h \$120\.00.*近 3h 请求 210 次/);
assert.equal(fCards[1][0], '补号预测（10h）');
assert.equal(fCards[1][1], '建议补 4 个');
assert.match(fCards[1][2], /当前可用 \$60\.00.*预估 10h \$120\.00.*缺口 \$60\.00.*\$18\/号（@90%）需补 4 号（极限 3 号）.*5\.0 小时/);

const fHtml = context.goForecastPanelHtml(forecastSample.go);
assert.match(fHtml, /近 3h 用量与 10h 预估/);
assert.match(fHtml, /当前可用额度 Σmin\(三窗\)/);
assert.match(fHtml, /10h 补号预测（单号 \$20 @90% = \$18\/号）/);
assert.match(fHtml, /建议补 4 个/);
assert.match(fHtml, /2\.3 天（55h）/);
assert.doesNotMatch(fHtml, /style=/i);
assert.match(css, /\.go-forecast-grid\b/);
assert.match(source, /banned:\s*\['已封号',\s*'bad'\]/);

// Unknown and idle states
const unkForecast = context.goForecastCards({
  go: {
    recent5h: { last3hRequests: 10 },
    prediction: { status: 'unknown', unknownAccounts: 4, rollingRecommendedTotal: 3, targetUtilization: 0.9 },
  },
});
assert.equal(unkForecast[1][1], '未知');
assert.match(unkForecast[1][2], /未知 4 个.*按预估 10h 用量 @90% 约需总计 3 号/);

const idleForecast = context.goForecastCards({
  go: {
    recent5h: { last3hRequests: 0 },
    prediction: { status: 'idle', effectiveAccounts: 5, currentFreshAccounts: 5, effectiveRemainingUsd: 100 },
  },
});
assert.equal(idleForecast[1][1], '暂无用量');

console.log('go overview budget + 3h->10h forecast + banned UI tests passed');
