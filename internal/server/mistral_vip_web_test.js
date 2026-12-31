const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const source = fs.readFileSync(path.join(__dirname, 'web/app.js'), 'utf8');
const html = fs.readFileSync(path.join(__dirname, 'web/index.html'), 'utf8');

// The VIP pool is its own tab, shares the Mistral pages except registration,
// and keeps its cache-range settings out of the original Mistral block.
assert.equal([...html.matchAll(/data-pool="mistral-vip" role="tab"/g)].length, 1);
for (const id of ['mistral-vip-settings', 'mvip-cr-enabled', 'mvip-cr-window', 'mvip-cr-min', 'mvip-cr-real', 'mvip-cr-low', 'mvip-cr-high', 'mvip-cr-lower', 'mvip-max-sessions', 'mvip-deprioritize', 'ov-cache-range-panel', 'ov-cache-range'])
  assert.ok(html.includes(`id="${id}"`), id);
assert.ok(!html.includes('mvip-cr-fallback'), 'inferred sessions are always covered, no toggle');

const pools = { localStorage: { getItem() { return 'mistral-vip'; } } };
vm.createContext(pools);
vm.runInContext(source.slice(source.indexOf('const POOLS ='), source.indexOf('const esc =')) + '\nObject.assign(globalThis, { POOLS, POOL_GROUP, isMistral, isMistralVIP, isMistralRegPool, isMistralProvider, managedKeyPool, defaultGroup, getPool: () => pool });', pools);
assert.ok(pools.POOLS.includes('mistral-vip'));
assert.equal(pools.getPool(), 'mistral-vip');
assert.equal(pools.defaultGroup(), 'mistral-vip');
assert.ok(pools.isMistral() && pools.isMistralVIP() && !pools.isMistralRegPool() && pools.managedKeyPool());
assert.ok(pools.isMistralProvider('mistral-vip') && pools.isMistralProvider('mistral') && !pools.isMistralProvider('deploy'));

const nodes = new Map();
function node(id) {
  if (!nodes.has(id)) nodes.set(id, { value: '', checked: false, innerHTML: '', textContent: '', hidden: null, classList: { toggle(name, on) { if (name === 'hidden') nodes.get(id).hidden = !!on; } }, handlers: {}, addEventListener(k, f) { this.handlers[k] = f; } });
  return nodes.get(id);
}
const settings = { revision: 1, upstream: {}, routing: { strategy: 'smart', sessionHeaders: [] }, quota: {}, logs: {}, pricing: { models: [] },
  mistral: { baseUrl: 'http://mock.invalid/v1', cacheRange: { enabled: true, windowMin: 45, minRequests: 3, realRounds: 1, lowPercent: 82, highPercent: 86, includeFallback: false, lowerAbove: true }, maxSessionsPerAccount: 6, deprioritizeDropping: false } };
const calls = [];
const c = {
  $: node, $$: () => [], pool: 'mistral-vip', settingsCache: null, errRules: [], retRules: [], priceRows: [], POOL_LABEL: { mistral: 'Mistral', 'mistral-vip': 'Mistral VIP' },
  isFactory() { return false; }, isMistral() { return c.pool === 'mistral' || c.pool === 'mistral-vip'; }, isALTapi() { return false; }, isDeploy() { return false; }, isX50() { return false; }, isModelStudio() { return false; }, isTencentCloudMaaS() { return false; }, isTokenHarbor() { return false; }, isOpenCode() { return false; },
  withPool(p) { return p + '?provider=' + c.pool; }, clone: structuredClone, esc: String, renderRules() {}, renderPrices() {}, readPricing() { return { models: [] }; }, toasts: [], toast(m) { c.toasts.push(m); },
  renderForm() {},
  api: async (method, url, body) => {
    calls.push({ method, url, body: body && structuredClone(body) });
    if (method === 'PUT') return { ok: true };
    if (url.startsWith('/api/overview')) return { groups: ['mistral-vip'] };
    return { settings: structuredClone(settings), defaults: { mistralPerformance: {} }, strategies: ['smart'] };
  },
};
vm.createContext(c);
vm.runInContext(source.slice(source.indexOf('const STRATEGY_HINTS'), source.indexOf('// ---- error / retry rules')), c);
vm.runInContext(source.slice(source.indexOf('async function loadSettings()'), source.indexOf("$('#btn-default-rules').addEventListener")), c);

(async () => {
  await c.loadSettings();
  assert.equal(node('#mistral-vip-settings').hidden, false);
  assert.equal(node('#mistral-settings-title').textContent, 'Mistral VIP 独立设置');
  assert.equal(node('#mvip-cr-enabled').checked, true);
  assert.equal(node('#mvip-cr-window').value, 45);
  assert.equal(node('#mvip-cr-low').value, 82);
  assert.equal(node('#mvip-cr-round').value, 98, 'a config saved before the field shows the default');
  assert.equal(node('#mvip-max-sessions').value, 6);
  assert.equal(node('#mvip-deprioritize').checked, false);
  assert.equal(node('#mvip-cr-lower').checked, true);
  node('#mvip-cr-high').value = '88';
  node('#mvip-cr-lower').checked = false;
  node('#mvip-max-sessions').value = '8';
  const save = node('#btn-save-settings').handlers.click;
  c.loadSettings = async () => {};
  await save();
  let put = calls.find(x => x.method === 'PUT');
  assert.equal(put.url, '/api/settings?provider=mistral-vip');
  assert.deepEqual(put.body.mistral.cacheRange, { enabled: true, windowMin: 45, minRequests: 3, realRounds: 1, lowPercent: 82, highPercent: 88, lowerAbove: false, maxRoundPercent: 98 });
  assert.equal(put.body.mistral.maxSessionsPerAccount, 8);
  assert.equal(put.body.mistral.deprioritizeDropping, false);

  calls.length = 0;
  node('#mvip-cr-low').value = '90';
  await save();
  assert.ok(!calls.some(x => x.method === 'PUT'), 'an inverted range is not saved');
  assert.match(c.toasts.at(-1), /下限 ≤ 上限/);
  node('#mvip-cr-low').value = '82';
  node('#mvip-cr-round').value = '81';
  calls.length = 0;
  await save();
  assert.ok(!calls.some(x => x.method === 'PUT'), 'a round cap below the low bound is not saved');
  node('#mvip-cr-round').value = '98';

  // The original Mistral pool never sends or shows VIP-only settings.
  c.pool = 'mistral';
  calls.length = 0;
  await save();
  put = calls.find(x => x.method === 'PUT');
  assert.equal(put.url, '/api/settings?provider=mistral');
  for (const k of ['cacheRange', 'maxSessionsPerAccount', 'deprioritizeDropping']) assert.ok(!(k in put.body.mistral), k);

  // Overview cards and log cell show real and reported numbers apart.
  const view = { pool: 'mistral-vip', accountsCache: [{ id: 'v1', name: 'VIP one' }] };
  const nodes2 = new Map();
  view.$ = (id) => { if (!nodes2.has(id)) nodes2.set(id, { innerHTML: '', textContent: '', hidden: null, classList: { toggle(n, on) { nodes2.get(id).hidden = !!on; } } }); return nodes2.get(id); };
  vm.createContext(view);
  vm.runInContext('const esc = (v) => String(v ?? "").replace(/[&<>"\']/g, (ch) => "&#" + ch.charCodeAt(0) + ";"); const num = (v) => v == null ? "—" : String(v); const pct = (v) => v == null ? "—" : (v * 100).toFixed(1) + "%"; const fmtTime = (v) => String(v || ""); const isMistralVIP = () => pool === "mistral-vip";'
    + source.slice(source.indexOf('function cacheRangeCards('), source.indexOf('const CUR =')) + source.slice(source.indexOf('const CACHE_RANGE_REASON'), source.indexOf('function requestRow(')), view);
  const ov = { settings: { enabled: true, lowPercent: 80, highPercent: 85 }, windowMin: 30, requests: 5, applied: 4, promptTokens: 50000, realCached: 5000, reportedCached: 34792, realRate: 0.1, reportedRate: 0.69584, subsidyTokens: 29792, subsidyCost: 0.0123, currency: 'USD', sessions: 1, sessionsInRange: 0, sessionsBelow: 1, deprioritizedAccounts: ['v1'],
    recentSessions: [{ id: '<img>abcdefgh', model: 'zai-glm-5-4', account: 'v1', requests: 5, rounds: 5, realRate: 0.1, reportedRate: 0.69584, subsidyTokens: 29792, lastAt: 'now' }] };
  const cards = view.cacheRangeCards(ov);
  assert.equal(cards[0][1], '69.6%');
  assert.match(cards[0][2], /区间 80%–85%/);
  assert.equal(cards[1][1], '10.0%');
  assert.equal(cards[2][1], '29792');
  assert.equal(view.cacheRangeCards(null).length, 0);
  view.renderCacheRange({ cacheRange: ov });
  assert.equal(view.$('#ov-cache-range-panel').hidden, false);
  const rows = view.$('#ov-cache-range tbody').innerHTML;
  assert.match(rows, /VIP one/);
  assert.doesNotMatch(rows, /<img>/);
  assert.match(view.$('#ov-cache-range-drops').textContent, /VIP one/);
  view.pool = 'mistral';
  view.renderCacheRange({ cacheRange: ov });
  assert.equal(view.$('#ov-cache-range-panel').hidden, true, 'the original pool never shows the VIP panel');
  assert.match(view.cacheRangeLogCell({ reportedCachedTokens: 8448, cacheRange: { reason: 'subsidized', subsidy: 7448 } }), /客户端缓存 8448（\+7448） · 已补到区间/);
  assert.match(view.cacheRangeLogCell({ cacheRange: { reason: 'warmup', subsidy: 0 } }), /客户端缓存 = 真实 · 前几轮如实/);
  assert.match(view.cacheRangeLogCell({ reportedCachedTokens: 9344, cacheRange: { reason: 'ramping', subsidy: 3344 } }), /客户端缓存 9344（\+3344） · 逐轮爬升/);
  assert.equal(view.cacheRangeLogCell({}), '');
  assert.match(view.cacheRangeLogCell({ reportedCachedTokens: 8000, cacheRange: { reason: 'lowered', subsidy: -1500 } }), /客户端缓存 8000（−1500） · 已压回区间/);
  const lowCards = view.cacheRangeCards({ ...ov, settings: { enabled: true, lowPercent: 80, highPercent: 85, lowerAbove: true }, applied: 0, lowered: 4, subsidyTokens: 0, subsidyCost: 0, loweredTokens: 5104, loweredCost: 0.002, sessionsAbove: 1 });
  assert.match(lowCards[0][2], /高于上限下压/);
  assert.match(lowCards[0][2], /下压 4 次/);
  assert.match(lowCards[2][2], /下压 5104 token，客户端多计约 USD 0\.0020/);
  assert.match(lowCards[3][2], /高于上限 1/);
  console.log('Mistral VIP web tests passed');
})().catch((e) => { console.error(e); process.exitCode = 1; });
