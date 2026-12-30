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

console.log('go overview budget UI tests passed');
