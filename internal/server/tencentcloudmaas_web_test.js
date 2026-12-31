const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, 'web/app.js'), 'utf8');
const html = fs.readFileSync(path.join(__dirname, 'web/index.html'), 'utf8');

// 1. Markup checks: tab + independent settings panel + controls.
assert.equal([...html.matchAll(/data-pool="tencentcloudmaas" role="tab"/g)].length, 1);
for (const id of [
  'tencentcloudmaas-settings',
  'tcmaas-base-preset',
  'tcmaas-base',
  'tcmaas-anthropic-base',
  'tcmaas-inject-cache-key',
  'tcmaas-inject-cache-key-messages',
  'tcmaas-inject-session-header',
  'tcmaas-cache-key-prefix',
  'tcmaas-binding-capacity',
  'tcmaas-sync',
  'tcmaas-detail-log',
  'tcmaas-request-log',
  'tcmaas-error-log',
  'tcmaas-quota-note',
]) {
  assert.ok(html.includes(`id="${id}"`), 'missing element #' + id);
}

// 2. Pool registry & helpers.
const pools = { localStorage: { getItem() { return 'tencentcloudmaas'; } } };
vm.createContext(pools);
vm.runInContext(
  source.slice(source.indexOf('const POOLS ='), source.indexOf('const esc =')) +
  '\nObject.assign(globalThis, { POOLS, POOL_LABEL, POOL_GROUP, isTencentCloudMaaS, managedKeyPool, keyNeedsProvider, defaultGroup, RT_HINT });',
  pools
);
assert.ok(pools.POOLS.includes('tencentcloudmaas'));
assert.equal(pools.POOL_LABEL.tencentcloudmaas, '腾讯云 TokenHub');
assert.equal(pools.defaultGroup(), 'tencentcloudmaas');
assert.ok(pools.isTencentCloudMaaS() && pools.managedKeyPool() && pools.keyNeedsProvider());
assert.ok(pools.RT_HINT.tencentcloudmaas);

// 3. Settings load, preset fill, save round-trip, validation, and cross-pool isolation.
const nodes = new Map();
function node(id) {
  if (!nodes.has(id)) {
    nodes.set(id, {
      value: '', checked: false, innerHTML: '', textContent: '', hidden: null,
      parentElement: { lastChild: { textContent: '' } },
      classList: { toggle(name, on) { if (name === 'hidden') nodes.get(id).hidden = !!on; } },
      handlers: {},
      addEventListener(k, f) { this.handlers[k] = f; },
    });
  }
  return nodes.get(id);
}
const settings = {
  revision: 7,
  upstream: {},
  routing: { strategy: 'least-connections', sticky: true, fallbackHash: true, sessionHeaders: [], directMaxConns: 0, proxyMaxConns: 0 },
  quota: { enabled: true, intervalSec: 600, staleSec: 1800, concurrency: 2 },
  logs: { detail: false },
  pricing: { models: [], holidays: [] },
  tencentCloudMaaS: {
    baseUrl: 'https://tokenhub-intl.tencentcloudmaas.com/v1',
    anthropicBaseUrl: '',
    modelSyncSec: 600,
    bindingCapacity: 8192,
    injectPromptCacheKey: true,
    injectPromptCacheKeyOnMessages: false,
    injectSessionHeader: true,
    promptCacheKeyPrefix: 'conv-',
    detailLog: false,
    requestLog: true,
    errorLog: true,
    quotaState: 'not-connected',
    quotaReason: '推理 API Key 无公开余额接口，余额记为未知（绝非 0）。',
  },
};
const calls = [];
const c = {
  $: node, $$: () => [], pool: 'tencentcloudmaas', settingsCache: null,
  errRules: [], retRules: [], priceRows: [],
  POOL_LABEL: { tencentcloudmaas: '腾讯云 TokenHub', opendesign: 'OpenDesign' },
  isFactory() { return false; }, isMistral() { return false; }, isALTapi() { return false; },
  isDeploy() { return false; }, isX50() { return false; }, isModelStudio() { return false; },
  isTencentCloudMaaS() { return c.pool === 'tencentcloudmaas'; },
  isTokenHarbor() { return false; }, isOpenCode() { return false; },
  withPool(p) { return p + '?provider=' + c.pool; },
  clone: structuredClone, esc: String,
  renderRules() {}, renderPrices() {}, readPricing() { return { models: [], holidays: [] }; },
  toasts: [], toast(m) { c.toasts.push(m); },
  renderForm() {},
  api: async (method, url, body) => {
    calls.push({ method, url, body: body && structuredClone(body) });
    if (method === 'PUT') return { ok: true };
    if (url.startsWith('/api/overview')) return { groups: ['tencentcloudmaas'] };
    return { settings: structuredClone(settings), defaults: { mistralPerformance: {} }, strategies: ['least-connections', 'ordered', 'smart'] };
  },
};
vm.createContext(c);
vm.runInContext(source.slice(source.indexOf('const STRATEGY_HINTS'), source.indexOf('// ---- error / retry rules')), c);
vm.runInContext(source.slice(source.indexOf('async function loadSettings()'), source.indexOf("$('#btn-default-rules').addEventListener")), c);

(async () => {
  await c.loadSettings();
  assert.equal(node('#tencentcloudmaas-settings').hidden, false);
  assert.equal(node('#tcmaas-base').value, 'https://tokenhub-intl.tencentcloudmaas.com/v1');
  assert.equal(node('#tcmaas-inject-cache-key').checked, true);
  assert.equal(node('#tcmaas-inject-cache-key-messages').checked, false);
  assert.equal(node('#tcmaas-inject-session-header').checked, true);
  assert.equal(node('#tcmaas-cache-key-prefix').value, 'conv-');
  assert.equal(node('#tcmaas-binding-capacity').value, 8192);
  assert.match(node('#tcmaas-quota-note').textContent, /未知/);

  // Preset selector updates Base URL input.
  node('#tcmaas-base-preset').handlers.change({ target: { value: 'https://tokenhub-intl.tencentcloudmaas.com/plan/v3' } });
  assert.equal(node('#tcmaas-base').value, 'https://tokenhub-intl.tencentcloudmaas.com/plan/v3');

  // Invalid binding capacity is rejected client-side.
  node('#tcmaas-binding-capacity').value = '100';
  c.loadSettings = async () => {};
  const save = node('#btn-save-settings').handlers.click;
  await save();
  assert.ok(!calls.some(x => x.method === 'PUT'), 'out-of-range bindingCapacity must not be sent');
  assert.match(c.toasts.at(-1), /256–65536/);

  // Valid save sends tencentCloudMaaS block only for tencentcloudmaas pool.
  node('#tcmaas-binding-capacity').value = '16384';
  node('#tcmaas-cache-key-prefix').value = 'thub-';
  node('#tcmaas-inject-cache-key-messages').checked = true;
  calls.length = 0;
  await save();
  const put = calls.find(x => x.method === 'PUT');
  assert.equal(put.url, '/api/settings?provider=tencentcloudmaas');
  assert.equal(put.body.tencentCloudMaaS.baseUrl, 'https://tokenhub-intl.tencentcloudmaas.com/plan/v3');
  assert.equal(put.body.tencentCloudMaaS.bindingCapacity, 16384);
  assert.equal(put.body.tencentCloudMaaS.promptCacheKeyPrefix, 'thub-');
  assert.equal(put.body.tencentCloudMaaS.injectPromptCacheKeyOnMessages, true);

  // Saving from another pool does NOT send tencentCloudMaaS.
  c.pool = 'opendesign';
  calls.length = 0;
  await save();
  const otherPut = calls.find(x => x.method === 'PUT');
  assert.ok(!('tencentCloudMaaS' in otherPut.body));

  // Request log row & client header diagnostic modal for tencentcloudmaas.
  let modalArgs = null;
  const diagCtx = vm.createContext({
    esc: (s) => String(s ?? ''),
    num: (n) => String(n ?? 0),
    fmtTime: () => '12:00',
    keyCell: () => 'ck1',
    statusBadge: (s) => String(s),
    BIND: { bound: '绑定' },
    GO_CACHE_LABEL: { hit: '命中' },
    GO_EGRESS_LABEL: {},
    isMistralProvider: (p) => p === 'mistral' || p === 'mistral-vip',
    isViewer: () => false,
    cacheRateCell: () => '',
    upstreamTPSCell: () => '',
    costCell: () => '',
    modal: (arg) => { modalArgs = arg; },
  });
  vm.runInContext(source.slice(source.indexOf('function showClientRequestHeaders('), source.indexOf('function detailRow(')), diagCtx);
  const rowHtml = diagCtx.requestRow({
    requestId: 'req-tc-1',
    provider: 'tencentcloudmaas',
    protocol: 'chat',
    clientFamily: 'claude-code',
    model: 'hy4-flash',
    status: 200,
    result: 'success',
    bindingResult: 'bound',
    affinityKeyType: 'session_id',
    cacheHintSource: 'session.session_id',
    durationMs: 120,
    attempts: [{}],
  });
  assert.match(rowHtml, /缓存键 session\.session_id/);
  assert.match(rowHtml, /rq-headers/);
  diagCtx.showClientRequestHeaders({
    requestId: 'req-tc-1',
    provider: 'tencentcloudmaas',
    sessionSource: 'header',
    affinityKeyType: 'session_id',
    clientRequestHeaders: { 'X-Claude-Code-Session-Id': ['claude-123'] },
    clientSessionHeaderStatus: { 'X-Claude-Code-Session-Id': 'valid' },
  });
  assert.match(modalArgs.body, /腾讯云 TokenHub/);

  console.log('TencentCloud MaaS web tests passed');
})().catch((e) => { console.error(e); process.exitCode = 1; });
