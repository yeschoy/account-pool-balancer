const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const source = fs.readFileSync(path.join(__dirname, 'web/app.js'), 'utf8');
const html = fs.readFileSync(path.join(__dirname, 'web/index.html'), 'utf8');
const nodes = new Map();
function node(selector) {
  if (!nodes.has(selector)) nodes.set(selector, { value: '', checked: true, classList: { toggle() {} } });
  return nodes.get(selector);
}
const copied = [];
const context = { $: node, copyText: (v) => copied.push(v), toast() {}, localStorage: { getItem() { return 'mistral'; } }, document: {}, console };
vm.createContext(context);
const start = source.indexOf('const POOLS =');
const end = source.indexOf('const num =');
vm.runInContext(source.slice(start, end) + '\nglobalThis.poolNames=POOLS; Object.assign(globalThis, {defaultGroup, managedKeyPool});', context);
vm.runInContext(source.slice(source.indexOf('function accountForm('), source.indexOf('let editingAccountId')), context);
vm.runInContext('let accountsCache = [];\n' + source.slice(source.indexOf('function accountCredentialHTML('), source.indexOf('function accountRow(')), context);
vm.runInContext(source.slice(source.indexOf('const STRATEGY_HINTS'), source.indexOf('const QUOTA_FIELDS')) + '\nglobalThis.routingFields=routingFields;', context);
assert.ok(context.poolNames.includes('mistral'));
assert.equal(context.defaultGroup(), 'mistral');
assert.equal(context.managedKeyPool(), true);
const form = context.accountForm(null);
assert.match(form, /Mistral/);
assert.match(form, /pi/);
assert.match(form, /low \/ high \/ max，未传默认 high/);
assert.match(form, /套餐额度与组织订阅，不是钱包余额/);
assert.match(form, /不代表已完成各客户端验收/);
assert.doesNotMatch(form, /无控制密钥，余额未知|仅兼容外来 reasoning_content/);
assert.doesNotMatch(source, /Mistral 余额未知，只同步模型目录/);
assert.match(source, /Mistral 套餐总额度（按工作区去重）/);
assert.match(source, /Mistral 总额度剩余/);
assert.match(source, /function mistralBudgetWindows/);
// The workspace reuse window is a visible, saved setting, not a hidden default.
assert.match(html, /id="mistral-workspace-ttl"/);
assert.match(source, /workspaceQuotaTtlSec: Number\(\$\('#mistral-workspace-ttl'\)/);
assert.match(source, /\$\('#mistral-workspace-ttl'\)\.value = s\.mistral\?\.workspaceQuotaTtlSec/);
assert.match(source, /读取失败或过期时标为未知并保留历史值/);
// Plan-key metadata (#7216) is a visible, saved selector with enumerated
// values, and it is never presented as an allowance guarantee.
assert.match(html, /id="mistral-chat-metadata"/);
assert.match(html, /<option value="off">/);
assert.match(html, /<option value="chat-key">/);
assert.match(html, /<option value="all-keys">/);
assert.match(html, /id="mistral-chat-metadata-source"/);
assert.match(html, /id="mistral-chat-metadata-client"/);
assert.match(source, /chatMetadata: \{ mode: planMode/);
assert.match(source, /\$\('#mistral-chat-metadata'\)\.value = mcm\.mode \|\| 'off'/);
assert.match(source, /callSource: planMode === 'off' \? '' : \(callSource \|\| 'vibe_code'\)/);
assert.match(source, /toast\('call_source 只接受 vibe_code/);
assert.match(source, /toast\('client_name 只接受 vibe_programmatic/);
assert.match(html, /根上完全没有 metadata 字段/);
assert.match(html, /未读过的 Key 视为未知、不注入/);
assert.match(html, /这不是额度提升/);
assert.doesNotMatch(html, /开启后.*(一定|即可|永久).*额度/);
// The overview must sum budgets per workspace, never once per key, and must
// never turn an unknown read into zero.
vm.runInContext('globalThis.esc = (v) => String(v ?? ""); globalThis.num = (v) => String(v ?? 0); globalThis.pct = (v) => (v * 100).toFixed(1) + "%"; globalThis.fmtTime = (v) => String(v || "");'
  + source.slice(source.indexOf('function mistralAmount('), source.indexOf('function money('))
  + source.slice(source.indexOf('function mistralBudgetWindows('), source.indexOf('function mistralQuotaHTML(')), context);
const budgetOverview = context.mistralBudgetWindows({
  mistral: {
    accounts: 3, freshAccounts: 2, unknownAccounts: 1,
    groups: [{ currency: 'USD', total: 30, remaining: 22.5, used: 7.5, workspaces: 1, accounts: 2 }],
    workspaces: [{ workspace: 'ws-1', keyType: 'API', plan: 'Student', accounts: 2, total: 30, remaining: 22.5, usedPercent: 25, currency: 'USD', resetsAt: new Date(Date.now() + 3600e3).toISOString(), readAt: new Date().toISOString() }],
    unknownRule: '只汇总本服务读取成功且未过期的预算',
  },
}, { r: 0, s: 0, c: 0 });
// The card and the total row lead with what is left; the row names the
// budget that actually pays, because the Vibe budget does not.
assert.match(budgetOverview, /USD 号池可用合计剩余/);
// The window label comes from the backend's verdict, not from a rule baked
// into the page: an api verdict says api_budget, a vibe verdict says vibe.
assert.match(budgetOverview, /号池可用 剩余约/);
assert.match(source, /function mistralWindowLabel\(kind\)/);
assert.match(source, /kind === 'vibe' \? 'Vibe 预算（vibe_budget）'/);
assert.match(budgetOverview, /<b>USD 22\.50<\/b>/);
assert.match(budgetOverview, /总额 USD 30\.00/);
const overviewCards = context.mistralOverviewCards({ mistral: { accounts: 2, freshAccounts: 2, unknownAccounts: 0,
  groups: [{ currency: 'USD', total: 30, remaining: 22.5, used: 7.5, workspaces: 1, accounts: 2 }], workspaces: [] } });
assert.equal(overviewCards[0][1], 'USD 22.50', 'the headline is remaining only');
assert.match(overviewCards[0][2], /总额 USD 30\.00/);
const excludedCards = context.mistralOverviewCards({ mistral: { accounts: 5, freshAccounts: 2, unknownAccounts: 1, excludedAccounts: 2,
  groups: [{ currency: 'USD', total: 30, remaining: 22.5, used: 7.5, workspaces: 1, accounts: 2 }], workspaces: [] } });
assert.match(excludedCards[0][2], /5 个账号，其中 2 个停用\/隔离不计入/);
assert.equal(excludedCards[1][1], '2 / 3', 'fresh accounts are counted against schedulable accounts');
assert.match(excludedCards[1][2], /停用\/隔离 2 不计/);
assert.match(budgetOverview, /1 个工作区 · 2 个账号共享/);
assert.match(budgetOverview, /只汇总本服务读取成功且未过期的预算/);
// A workspace that also reported a Vibe budget shows it marked display-only,
// and the Vibe amount never reaches the total.
const withVibe = context.mistralBudgetWindows({
  mistral: {
    accounts: 1, freshAccounts: 1, unknownAccounts: 0,
    groups: [{ currency: 'USD', total: 30, remaining: 0, used: 30, workspaces: 1, accounts: 1 }],
    workspaces: [{ workspace: 'ws-2', keyType: 'CHAT', plan: 'Pro', accounts: 2, total: 30, remaining: 0, usedPercent: 100, currency: 'USD', resetsAt: new Date(Date.now() + 3600e3).toISOString(), readAt: new Date().toISOString(),
      vibe: { total: 300, remaining: 300, usedPercent: 0, currency: 'USD', resetsAt: new Date(Date.now() + 3600e3).toISOString(), note: '仅限 Mistral 官方产品，号池调用不扣此项' } }],
    unknownRule: '只汇总本服务读取成功且未过期的预算',
  },
}, { r: 0, s: 0, c: 0 });
assert.match(withVibe, /号池可用合计剩余/);
assert.match(withVibe, /<b>USD 0\.00<\/b>/, 'with the plan key off the total is the spent api budget');
assert.match(withVibe, /Vibe 预算约剩余 USD 300\.00/, 'the untouched Vibe window is shown as the counterpart');
assert.doesNotMatch(withVibe, /<b>USD 300\.00<\/b>/, 'the Vibe amount must not be the headline while the plan key is off');

// With the plan key on the backend reports "vibe" as the paying window; the
// page must then lead with the Vibe allowance and show api_budget as the
// counterpart, which is the exact inverse of the case above.
const payingVibe = context.mistralBudgetWindows({
  mistral: {
    accounts: 1, freshAccounts: 1, unknownAccounts: 0,
    groups: [{ currency: 'USD', total: 300, remaining: 300, used: 0, workspaces: 1, accounts: 1 }],
    workspaces: [{ workspace: 'ws-3', keyType: 'CHAT', plan: 'Pro', budget: 'vibe', accounts: 2, total: 300, remaining: 300, usedPercent: 0, currency: 'USD', resetsAt: new Date(Date.now() + 3600e3).toISOString(), readAt: new Date().toISOString(),
      api: { total: 30, remaining: 0, usedPercent: 100, currency: 'USD', resetsAt: new Date(Date.now() + 3600e3).toISOString() } }],
    unknownRule: '只汇总本服务读取成功且未过期的预算',
  },
}, { r: 0, s: 0, c: 0 });
assert.match(payingVibe, /Vibe 预算（vibe_budget） 剩余约/);
assert.match(payingVibe, /<b>USD 300\.00<\/b>/);
assert.match(payingVibe, /对照 api_budget 约剩余 USD 0\.00/, 'the spent api window is shown as the counterpart');
const emptyBudget = context.mistralBudgetWindows({ mistral: { accounts: 2, freshAccounts: 0, unknownAccounts: 2, groups: [], workspaces: [], unknownRule: 'x' } }, { r: 0, s: 0, c: 0 });
assert.match(emptyBudget, /未知不计 0/);
assert.doesNotMatch(emptyBudget, /USD 0\.00/);
assert.doesNotMatch(form, /id="f-ctrl"/);
const account = { id: 'm1', name: '<img onerror=bad>', runtimeKey: 'mstrl_full_example_key', proxyUrl: 'http://user:p<a>ss@127.0.0.1:9', hasProxy: true };
const edit = context.accountForm(account);
assert.doesNotMatch(edit, /<img onerror/);
assert.match(edit, /value="mstrl_full_example_key"/);
assert.match(edit, /data-copy="runtimeKey"/);
assert.match(edit, /data-copy="proxyUrl"/);
assert.match(edit, /user:p&lt;a&gt;ss@/);
// 长凭据（控制 Key 是 300+ 字符的 session cookie）必须折叠显示，
// 否则一个账号的行高会高到看不见下一条。
const longKey = 'M'.repeat(320);
const longAccount = { id: 'x', runtimeKey: 'sk-short', controlKey: longKey, proxyUrl: 'socks5://u:p@1.2.3.4:1080' };
const longHtml = context.accountCredentialHTML(longAccount);
assert.ok(!longHtml.includes(longKey), '长凭据不该明文铺开');
assert.ok(longHtml.includes('…'), '长凭据应显示省略号');
assert.ok(longHtml.includes('data-account-reveal="controlKey"'), '长凭据应可展开');
assert.ok(longHtml.includes('data-account-copy="controlKey"'), '折叠时仍要能复制完整值');
// 短值不需要折叠
assert.ok(context.accountCredentialHTML({ id: 'y', runtimeKey: 'sk-short' }).includes('sk-short'));

const display = context.accountCredentialHTML(account);
assert.match(display, /mstrl_full_example_key/);
assert.match(display, /data-account-copy="proxyUrl"/);
assert.doesNotMatch(display, /p<a>/);
context.account = account;
vm.runInContext('accountsCache = [account]; copyAccountField("m1", "runtimeKey"); copyAccountField("m1", "proxyUrl");', context);
assert.deepEqual(copied, [account.runtimeKey, account.proxyUrl]);
vm.runInContext('pool = "tokenharbor"', context);
assert.doesNotMatch(context.accountForm(account), /type="password"/);
vm.runInContext('pool = "mistral"', context);
for (const id of ['#f-conc','#f-rpm','#f-weight','#f-prio']) node(id).value='1';
node('#f-rt').value='opaque-example-key';
const payload = context.readAccountForm();
assert.equal(payload.provider, 'mistral');
assert.equal(payload.runtimeKey, 'opaque-example-key');
assert.equal(payload.enabled, true);
const fields = Array.from(context.routingFields(), f => f[0]);
for (const field of ['strategy','sticky','onBindingBusy','explicitTtlSec','fallbackHash','fallbackTtlSec','sessionHeaders','concurrencyWaitMs','maxAccountsPerRequest','ignoreCatalog','lowShare','spentShare','healthFilter','minimumHealth','firstEventTimeoutSec','idleTimeoutSec','heartbeatSec','requestTimeoutSec','maxBodyMB','modelsCacheSec']) assert.ok(fields.includes(field));
assert.ok(!fields.includes('walletFallback'));
assert.match(html, /data-pool="mistral" role="tab">Mistral 号池/);
assert.match(html, /id="mistral-settings"/);
assert.match(html, /id="mistral-base"/);
assert.match(source, /body\.mistral = \{ baseUrl:/);
for (const field of ['mistral-sync','mistral-detail-log','form-quota','rules-error','rules-retry','btn-save-settings']) assert.ok(html.includes('id="'+field+'"'));
assert.match(source, /modelSyncSec: Number\(\$\('#mistral-sync'\)\.value\)/);
assert.match(source, /a\.provider === 'opendesign' \|\| a\.provider === 'mistral' \|\| a\.provider === 'factory' \|\| a\.provider === 'deploy'\) toast\(result\.message/);
context.num = (v) => String(v);
context.fmtTime = (v) => v || '—';
vm.runInContext(source.slice(source.indexOf('function mistralQuotaHTML('), source.indexOf('function windowsHTML(')), context);
const future = new Date(Date.now()+86400000).toISOString();
const budgetAccount = { provider:'mistral',quotaFresh:true,quota:{mistral:{keyType:'CHAT',plan:'Pro',at:new Date().toISOString(),checkedAt:new Date().toISOString(),budget:{total:300,usedPercent:10,remaining:270,currency:'EUR',resetsAt:future,payg:false}}} };
let quotaHTML = context.mistralQuotaHTML(budgetAccount);
assert.match(quotaHTML,/Vibe · Key访问等级 Pro/);
assert.match(quotaHTML,/EUR 270\.00/);
assert.doesNotMatch(quotaHTML,/USD|当前额度未知/);
budgetAccount.quota.mistral.error='<img onerror=bad>';
quotaHTML=context.mistralQuotaHTML(budgetAccount);
assert.match(quotaHTML,/上次.*约剩余/);
assert.match(quotaHTML,/当前额度未知/);
assert.doesNotMatch(quotaHTML,/<img/);
budgetAccount.quota.mistral.error='';
budgetAccount.quota.mistral.budget.resetsAt='2000-01-01T00:00:00Z';
assert.match(context.mistralQuotaHTML(budgetAccount),/当前额度未知/);
assert.match(context.mistralQuotaHTML({provider:'mistral'}),/套餐额度未知/);
// The account row must show the window the backend says pays. This is the
// production shape from the screenshot: a Vibe key, api 30 USD spent, vibe
// 300 USD untouched, plan-key mode on.
const vibePaying = { provider:'mistral', quotaFresh:true, mistralBudgetWindow:'vibe', quota:{mistral:{keyType:'CHAT', plan:'Pro', at:new Date().toISOString(), checkedAt:new Date().toISOString(),
  budget:{total:30,usedPercent:100,remaining:0,currency:'USD',resetsAt:future,payg:false},
  vibeBudget:{total:300,usedPercent:0,remaining:300,currency:'USD',resetsAt:future}} } };
const vibeRow = context.mistralQuotaHTML(vibePaying);
assert.match(vibeRow, /Vibe 预算（vibe_budget） 约剩余 <b>USD 300\.00<\/b> \/ USD 300\.00/, 'the paying window leads');
assert.match(vibeRow, /对照 api_budget 约剩余 USD 0\.00/, 'the spent api window is only a counterpart');
assert.doesNotMatch(vibeRow, /号池可用（api_budget） 约剩余 <b>USD 0\.00/, 'the spent window must not be the headline');
// The same account with the plan key off leads with api_budget.
const apiPaying = { ...vibePaying, mistralBudgetWindow:'api' };
const apiRow = context.mistralQuotaHTML(apiPaying);
assert.match(apiRow, /号池可用（api_budget） 约剩余 <b>USD 0\.00<\/b> \/ USD 30\.00/);
assert.match(apiRow, /Vibe 预算 约剩余 USD 300\.00/);
assert.doesNotMatch(apiRow, /号池可用（api_budget） 约剩余 <b>USD 300/);

const subscribed = { provider:'mistral',quotaFresh:true,quota:{mistral:{keyType:'API',plan:'Free',subscription:{plan:'Student',payg:true,vibePayg:false},budget:{total:15,remaining:13.5,usedPercent:10,currency:'USD',resetsAt:future}}} };
assert.match(context.mistralQuotaHTML(subscribed),/Key访问等级 Free.*组织订阅：Student/s);
subscribed.quota.mistral.subscription.error='HTTP403 <private>';
const optionalFailure = context.mistralQuotaHTML(subscribed);
assert.match(optionalFailure,/上次组织订阅：Student/);
assert.match(optionalFailure,/不影响已获取的套餐预算/);
assert.doesNotMatch(optionalFailure,/<private>|当前额度未知/);
vm.runInContext(source.slice(source.indexOf('function upstreamTPSCell('), source.indexOf('function keyCell(')), context);
assert.match(context.upstreamTPSCell({upstreamTps:42,upstreamTpsBasis:'post-first-event'}),/42 tok\/s/);
assert.match(context.upstreamTPSCell({upstreamTps:0,upstreamTpsBasis:'request-average'}),/0 tok\/s/);
assert.match(context.upstreamTPSCell({}),/TPS —/);
const bothTPS = context.upstreamTPSCell({averageTps:25,upstreamTps:50,upstreamTpsBasis:'post-first-event'});
assert.match(bothTPS,/全程平均 25 tok\/s/);
assert.match(bothTPS,/首事件后 50 tok\/s/);
assert.match(context.upstreamTPSCell({averageTps:25.6}),/全程平均 26 tok\/s/);
assert.match(context.upstreamTPSCell({outputTokens:100,durationMs:4000}),/全程平均 TPS —/); // never backfill old logs
vm.runInContext(source.slice(source.indexOf('function requestFirstCell('), source.indexOf('function requestRow(')), context);
assert.match(context.requestFirstCell({provider:'mistral',stream:true,ttftMs:200,attempts:[{mistralTiming:{firstTextUs:400001}},{mistralTiming:{firstTextUs:589900}}]}), /200ms.*正文 590ms/);
assert.match(context.requestFirstCell({provider:'mistral',stream:true,ttftMs:200,attempts:[{mistralTiming:{firstToolUs:382001,firstTextUs:589900}}]}), /200ms.*工具 382ms/);
assert.match(context.requestFirstCell({provider:'mistral',stream:true,ttftMs:200}), /200ms.*输出 —/);
assert.match(context.requestFirstCell({provider:'mistral',stream:true,attempts:[{mistralTiming:{firstTextUs:0}}]}), /正文 0ms/);
assert.doesNotMatch(context.requestFirstCell({provider:'mistral',stream:true,attempts:[{mistralTiming:{firstTextUs:'<img>'}}]}), /<img>/);
assert.equal(context.requestFirstCell({provider:'factory',stream:true,ttftMs:10}), '10ms');
assert.equal(context.requestFirstCell({provider:'mistral',stream:false}), '—');
assert.match(source, /pool === 'mistral' \? '首事件 \/ 首输出'/);
vm.runInContext(source.slice(source.indexOf('function showMistralCacheAudit('), source.indexOf('function showClientRequestHeaders(')), context);
context.modal = options => { context.auditDialog = options; };
context.showMistralCacheAudit({requestId:'audit-request',cacheAudit:{version:1,runId:'<img src=x onerror=bad>',sample:2,sampleLimit:128,expiresAt:'future',prepared:{sequenceComplete:false},attempts:[{bodyReads:[{complete:false,matchesExpected:false}]}]}});
assert.match(context.auditDialog.body,/2 \/ 128/);
for (const label of ['不保存正文','同一runId','读取完整不等于','不是模型缓存节点','表示未知','不保证提供商缓存命中','matchesExpected']) assert.ok(context.auditDialog.body.includes(label), label);
assert.doesNotMatch(context.auditDialog.body,/<img/);
assert.match(context.auditDialog.body,/&lt;img/);
context.showMistralCacheAudit({requestId:'legacy'});
assert.match(context.auditDialog.body,/旧日志不能补算/);
context.showMistralCacheAudit({cacheAudit:{version:99,runId:'unsupported'}});
assert.match(context.auditDialog.body,/格式不受支持/);
context.modal = options => { context.timingDialog = options; };
context.showMistralTiming({requestId:'timing-request',ttftMs:1700,mistralTiming:{uploadUs:8000,prepareUs:1500,admissionUs:200,inputBytes:1234},attempts:[{accountName:'m1',terminal:'success',mistralTiming:{httpStartUs:10000,connectionReadyUs:900,connectionWaitUs:400,connectionReused:true,requestWrittenUs:1200,responseHeadersUs:420000,firstEventReadUs:1690000,firstEventFlushUs:1695000,firstThinkingUs:1695000,firstToolUs:null,firstTextUs:1710000,lastEventFlushUs:3200000,terminalFlushUs:3210000,maxWriteFlushUs:3000,protocolTerminal:'done',outboundBytes:1234}}]});
assert.match(context.timingDialog.title,/首字分段/);
for (const label of ['请求入站读取','网关前段小计','到上游 HTTP 开始','连接就绪','复用 是','收到响应头','读到首个上游事件','首事件已写并 Flush 到下游','首事件等待','本地首帧适配+写','单次 Write+Flush 最大值','不是客户端首正文','不按 0 处理']) assert.ok(context.timingDialog.body.includes(label), label);
assert.match(context.timingDialog.body,/连接等待 0\.40 ms/);
assert.match(context.timingDialog.body,/1695\.0 ms/);
assert.doesNotMatch(context.timingDialog.body,/NaN|undefined|null ms/); // unknown stays a dash, never a fake value
context.showMistralTiming({requestId:'legacy',attempts:[{accountName:'m1'}]});
assert.match(context.timingDialog.body,/未采集分段/);
assert.match(context.timingDialog.body,/请求级阶段/);
assert.doesNotMatch(context.timingDialog.body,/NaN|undefined/);
vm.runInContext(source.slice(source.indexOf('function showDetail('), source.indexOf('function errorRow(')), context);
context.modal = options => { context.wireDialog = options; };
context.showDetail({provider:'mistral',wireVersion:1,method:'POST',path:'/v1/chat/completions',status:200,requestBody:'<img src=x onerror=bad>',responseBody:'adapted',upstreamAttempts:[{attemptIndex:0,method:'POST',path:'/v1/chat/completions',status:200,sent:true,request:{body:'prepared'},response:{body:'native',bodyTruncated:true,bodyBytes:99999}}]});
for (const label of ['客户端原始请求','实际发给上游的请求','上游原生响应（适配前）','返回客户端的响应（适配后）','已截断/未完整读取','prepared','native','adapted']) assert.ok(context.wireDialog.body.includes(label));
assert.doesNotMatch(context.wireDialog.body,/<img src/);
context.showDetail({provider:'mistral',method:'POST',path:'/v1/chat/completions',status:200});
assert.match(context.wireDialog.body,/旧记录未采集/);
vm.runInContext(source.slice(source.indexOf('async function testAccount('), source.indexOf('// ---- device authorization ----')), context);
(async () => {
  let dialog;
  const requests = [];
  context.modal = async (options) => { dialog = options; };
  context.api = async (...args) => { requests.push(args); return { ok: true }; };
  await context.testAccount({ id: 'm1', name: 'Mistral test', provider: 'mistral' });
  assert.match(dialog.body, /默认 deepseek-v4-1-flash-1017/);
  assert.match(dialog.body, /只读取模型列表（套餐额度请点刷新额度）/);
  assert.equal(requests.length, 0);
  node('#test-model').value = '';
  await dialog.buttons.find((b) => b.value === 'inf').action();
  assert.equal(requests[0][1], '/api/accounts/m1/test');
  assert.equal(requests[0][2].inference, true);
  assert.equal(requests[0][2].model, ''); // the backend supplies the Mistral default
  node('#test-model').value = ' custom-mistral-model ';
  await dialog.buttons.find((b) => b.value === 'inf').action();
  assert.equal(requests[1][2].model, 'custom-mistral-model');
  await dialog.buttons.find((b) => b.value === 'free').action();
  assert.equal(requests[2][2].inference, false);
  await context.testAccount({ id: 't1', name: 'Token Harbor test', provider: 'tokenharbor' });
  assert.match(dialog.body, /该账号模型列表中的首个模型/);
  assert.doesNotMatch(dialog.body, /deepseek-v4-1-flash-1017/);
  node('#oc-batch').addEventListener = (_name, handler) => { context.batchHandler = handler; };
  context.$$ = () => [];
  context.loadAccounts = async () => {};
  context.api = async () => ({ ok: false, message: '套餐读取失败 HTTP403' });
  node('#acc-group-filter').value = '';
  vm.runInContext('const ocSelected = new Set(["m1"]); accountsCache = [{id:"m1",name:"mock Mistral",provider:"mistral"}];\n' + source.slice(source.indexOf("$('#oc-batch').addEventListener"), source.indexOf('async function loadAccounts(')), context);
  const batchButton = { dataset: { ocBatch: 'refresh' }, disabled: false };
  await context.batchHandler({ target: { closest: () => batchButton } });
  assert.match(node('#oc-batch-result').textContent, /完成 0\/1/);
  assert.match(node('#oc-batch-result').textContent, /套餐读取失败 HTTP403/);
  console.log('Mistral web tests passed');
})().catch((error) => { console.error(error); process.exitCode = 1; });
