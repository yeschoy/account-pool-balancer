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
      effectiveAccounts: 18,
      effectiveRemainingUsd: 355.5,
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
assert.equal(cards.length, 2);
assert.equal(cards[0][0], '当前可用额度');
assert.equal(cards[0][1], '$355.50');
assert.match(cards[0][2], /逐号 min\(5h, 周, 月\) 求和.*有效 18 \/ 21 号/);
assert.equal(cards[1][0], '5h / 周 / 月总额剩余');
assert.match(cards[1][1], /\$406\.00.*\$1,001\.50.*\$2,053\.00/);
assert.match(cards[1][2], /21 个账号.*\$20 \/ \$50 \/ \$100/);
assert.equal(cards[1][3]?.cls, 'card-muted');
assert.match(cards[1][3]?.bodyHtml || '', />5h<.*\$406\.00/);
assert.match(cards[1][3]?.bodyHtml || '', />周限<.*\$1,001\.50/);
assert.match(cards[1][3]?.bodyHtml || '', />月限<.*\$2,053\.00/);
assert.doesNotMatch(cards[1][3]?.bodyHtml || '', /style=/i);
assert.match(css, /\.card-muted\b/);
assert.match(css, /\.card-muted-rows\b/);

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
assert.equal(emptyCards.length, 2);
assert.equal(emptyCards[0][0], '当前可用额度');
assert.equal(emptyCards[0][1], '未知');
assert.match(emptyCards[0][2], /未知 2/);
assert.match(emptyCards[0][2], /停用\/隔离 1 不计/);
assert.equal(emptyCards[1][1], '未知');
assert.match(emptyCards[1][3]?.bodyHtml || '', /未知/);

// 3h / 5h / 10h / 24h usage & peak RPM / TPM card and table rows
const winSample = {
  stats: {
    windows: {
      '3h': { windowMinutes: 180, activeMinutes: 120, peakRpm: 420, peakRpmMinute: 29980000, peakTpm: 35000000, peakTpmMinute: 29980010, bucket: { r: 71323, s: 71200, f: 100, c: 23, p: 5000000000, o: 80000000, k: 4500000000, cu: 85.69 } },
      '5h': { windowMinutes: 300, activeMinutes: 200, peakRpm: 500, peakRpmMinute: 29980005, peakTpm: 42000000, peakTpmMinute: 29980012, bucket: { r: 117350, s: 117000, f: 300, c: 50, p: 8200000000, o: 120000000, k: 7300000000, cu: 143.6 } },
      '10h': { windowMinutes: 600, activeMinutes: 500, peakRpm: 540, peakRpmMinute: 29979900, peakTpm: 48600000, peakTpmMinute: 29979910, bucket: { r: 240000, s: 238000, f: 1800, c: 200, p: 18000000000, o: 300000000, k: 16000000000, cu: 310.5 } },
      '24h': { windowMinutes: 1440, activeMinutes: 1200, peakRpm: 612, peakRpmMinute: 29979600, peakTpm: 61200000, peakTpmMinute: 29979615, bucket: { r: 599259, s: 549000, f: 49000, c: 1259, p: 46530624945, o: 725244993, k: 41547795622, cc: 8714.77 } },
    },
  },
  go: { prediction: { demandSource: 'rolling-quota', demand3hUsd: 85.69, demand5hUsd: 143.6 } },
};
const pCard = context.peakRateCard(winSample);
assert.equal(pCard.length, 1);
assert.equal(pCard[0][0], '24h 峰值 RPM / TPM');
assert.equal(pCard[0][1], '612 / 61.20M');
assert.match(pCard[0][2], /峰 RPM 612.*峰 TPM 61\.20M.*近 3h 峰 420 \/ 35\.00M/);

const goSpendCards = context.windowSpendCard({
  stats: winSample.stats,
  go: { prediction: { demandSource: 'rolling-quota', demand3hUsd: 85.69, demand5hUsd: 143.6, demand10hUsd: 290.45, demand24hUsd: 695.1 } },
}, true);
assert.equal(goSpendCards.length, 1);
assert.equal(goSpendCards[0][0], '近期花销（3h / 5h / 10h / 24h）');
assert.match(goSpendCards[0][3]?.bodyHtml || '', /近 3h.*\$85\.69/);
assert.match(goSpendCards[0][3]?.bodyHtml || '', /近 5h.*\$143\.60/);
assert.match(goSpendCards[0][3]?.bodyHtml || '', /近 10h.*\$290\.45/);
assert.match(goSpendCards[0][3]?.bodyHtml || '', /近 24h.*\$695\.10/);
assert.doesNotMatch(goSpendCards[0][3]?.bodyHtml || '', /style=/i);

const genericSpendCards = context.windowSpendCard(winSample, false);
assert.equal(genericSpendCards.length, 1);
assert.match(genericSpendCards[0][3]?.bodyHtml || '', /近 3h.*\$85\.69/);
assert.match(genericSpendCards[0][3]?.bodyHtml || '', /近 10h.*\$310\.50/);
assert.match(genericSpendCards[0][3]?.bodyHtml || '', /近 24h.*¥8714\.77/);
assert.match(css, /\.card-kv-rows\b/);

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
assert.equal(fCards.length, 1);
assert.equal(fCards[0][0], '补号预测（10h）');
assert.equal(fCards[0][1], '建议补 4 个');
assert.match(fCards[0][2], /当前可用 \$60\.00.*预估 10h \$120\.00.*缺口 \$60\.00.*\$18\/号（@90%）需补 4 号（极限 3 号）.*5\.0 小时/);

const fHtml = context.goForecastPanelHtml(forecastSample.go);
assert.match(fHtml, /10h 补号建议/);
assert.match(fHtml, /建议补 4 个/);
assert.match(fHtml, /未来 10h 预估消耗 \/ 当前可用/);
assert.match(fHtml, /\$120\.00.*\/ \$60\.00/);
assert.match(fHtml, /data-w="100\.0"/);
assert.match(fHtml, /当前可用额度预计续航/);
assert.match(fHtml, /5\.0 小时/);
assert.match(fHtml, /2\.3 天（55h）/);
assert.match(fHtml, /账号额度拆解/);
assert.match(fHtml, /2 \/ 3 个/);
assert.match(fHtml, /周限满 1/);
assert.match(fHtml, /长期持续参考（按当前速率 7×24h）/);
assert.match(fHtml, /\$2,016\.00\/周/);
assert.match(fHtml, /需补 43 个/);
assert.doesNotMatch(fHtml, /style=/i);
assert.match(css, /\.go-forecast-hero\b/);
assert.match(css, /\.go-forecast-grid\b/);
assert.match(css, /\.go-forecast-bar\b/);
assert.match(source, /banned:\s*\['已封号',\s*'bad'\]/);

// Sufficient state renders green ok KPI, accurate ratio bar, and no duplicate request counts
const sufHtml = context.goForecastPanelHtml({
  bannedAccounts: 0,
  budget: { freshAccounts: 122, effectiveAccounts: 59, unknownAccounts: 1, excludedAccounts: 0 },
  recent5h: { rollingQuotaUsedUsd: 180.2 },
  prediction: {
    status: 'sufficient',
    demandSource: 'rolling-quota',
    targetUtilization: 0.9,
    safeRollingUnitUsd: 18,
    demand3hUsd: 106.88,
    projected10hUsd: 356.27,
    shortfallUsd: 0,
    hourlyBurnUsd: 35.63,
    currentFreshAccounts: 122,
    effectiveAccounts: 59,
    unknownAccounts: 1,
    rollingExhausted: 0,
    weeklyExhausted: 63,
    monthlyExhausted: 0,
    effectiveRemainingUsd: 979.7,
    rollingRecommendedTotal: 20,
    recommendedAdd: 0,
    weeklyDemandUsd: 5985.84,
    weeklyRecommendedTotal: 134,
    weeklyRecommendedAdd: 75,
    rollingRunwayHours: 27.5,
    weeklyRunwayHours: 69,
    monthlyRunwayHours: 240,
  },
});
assert.match(sufHtml, /is-ok">暂无需补号/);
assert.match(sufHtml, /\$356\.27.*\/ \$979\.70/);
assert.match(sufHtml, /data-w="36\.4"/);
assert.match(sufHtml, /占可用 36\.4%/);
assert.match(sufHtml, /59 \/ 122 个/);
assert.match(sufHtml, /周限满 63/);
assert.doesNotMatch(sufHtml, /近 5h \/ 24h 请求参考/);
assert.doesNotMatch(sufHtml, /style=/i);

// Unknown and idle states
const unkForecast = context.goForecastCards({
  go: {
    recent5h: { last3hRequests: 10 },
    prediction: { status: 'unknown', unknownAccounts: 4, rollingRecommendedTotal: 3, targetUtilization: 0.9 },
  },
});
assert.equal(unkForecast[0][1], '未知');
assert.match(unkForecast[0][2], /未知 4 个.*按预估 10h 用量 @90% 约需总计 3 号/);

const idleForecast = context.goForecastCards({
  go: {
    recent5h: { last3hRequests: 0 },
    prediction: { status: 'idle', effectiveAccounts: 5, currentFreshAccounts: 5, effectiveRemainingUsd: 100 },
  },
});
assert.equal(idleForecast[0][1], '暂无用量');

console.log('go overview budget + 3h->10h forecast + banned UI tests passed');
