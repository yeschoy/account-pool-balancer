// Liner (platform.liner.com) 注册机前端。
// 由 app.js 在 Liner 池下加载；与 telnyx.js 同构。
//
// 与 Telnyx 的差异（都来自实测）：
//   - 输入就是 iCloud HME 的「邮箱----接码链接」，没有额外的邮箱密码/OAuth；
//   - 发码接口强制 Turnstile，且 platform.liner.com 按 TLS 指纹拒绝普通 HTTP
//     客户端，注册由 Python worker（curl_cffi）执行；
//   - 登录码 30 分钟过期，等信是真实可停留状态；验证码只认本次请求之后的新邮件；
//   - 当前只有注册机，没有推理号池，也没有自动入池。

let linerPollTimer = null;
let linerRows = [];
let linerSettings = null;

// ---------------------------------------------------------------- helpers

async function linerApi(path, opts = {}) {
  const body = opts.body === undefined ? undefined : JSON.parse(opts.body);
  return api(opts.method || 'GET', '/api/liner' + path, body);
}

const LINER_STATUS_CLASS = {
  queued: 'muted',
  running: 'warn',
  waiting: 'warn',
  verified: 'warn',
  keyed: 'ok',
  failed: 'bad',
  cancelled: 'muted',
};

function linerBadge(status, text) {
  const cls = LINER_STATUS_CLASS[status] || 'muted';
  return `<span class="badge ${cls}">${linerEsc(text || status || '—')}</span>`;
}

function linerEsc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));
}

// ---------------------------------------------------------------- 注册机页

async function loadLinerRegistrations() {
  if (!isLiner()) return;
  const errEl = document.getElementById('liner-poll-error');
  if (errEl) errEl.textContent = '';
  try {
    const [list, logs] = await Promise.all([linerApi('/candidates'), linerApi('/logs')]);
    linerRows = list.candidates || [];
    linerSettings = list.settings || null;
    renderLinerRows(linerRows);
    renderLinerStatus(linerRows);
    renderLinerLogs(logs.lines || []);
    const px = document.getElementById('liner-proxies');
    if (px && document.activeElement !== px && !px.dataset.dirty) {
      px.value = '';
      px.placeholder = linerSettings && linerSettings.proxyPoolCount
        ? `已保存 ${linerSettings.proxyPoolCount} 个代理（凭据不回显）。粘贴新列表可整体替换。`
        : 'socks5://user:pass@host:port';
    }
    const warn = document.getElementById('liner-captcha-warn');
    if (warn) {
      warn.style.display = linerSettings && linerSettings.captchaTokenSet ? 'none' : '';
    }
  } catch (e) {
    if (errEl) errEl.textContent = e.message;
  }
}

function renderLinerRows(rows) {
  const body = document.getElementById('liner-rows');
  const cnt = document.getElementById('liner-count');
  if (cnt) cnt.textContent = String(rows.length);
  if (!body) return;
  if (!rows.length) {
    body.innerHTML = '<tr><td colspan="7" class="muted">还没有账号。在上方粘贴 '
      + '<code>邮箱----接码链接</code> 后点「导入」。</td></tr>';
    return;
  }
  body.innerHTML = rows.map((r) => {
    const stage = r.status === 'running' || r.status === 'waiting' || r.status === 'verified'
      ? `<span class="muted small">${linerEsc(r.stage || '')}</span>`
      : r.attempts > 1 ? `<span class="muted small">第 ${r.attempts} 次</span>` : '<span class="muted">—</span>';
    const proxy = r.proxyBound
      ? `<span class="small" title="${linerEsc(r.proxyLabel)}">${linerEsc(r.proxyLabel.split('@').pop())}</span>`
      : '<span class="muted">直连</span>';
    const card = r.cardBound
      ? `<br><span class="ok small">已绑卡 ${linerEsc(r.cardType || 'card')} ****${linerEsc(r.cardLast4 || '')}</span>`
      : '';
    const key = r.hasKey
      ? `<code class="small">${linerEsc(r.keyPrefix)}…</code><br>`
        + `<span class="muted small">${linerEsc(r.balanceDisplay || '')}`
        + `${r.promoDisplay ? ' · promo ' + linerEsc(r.promoDisplay) : ''}</span>${card}`
      : (r.hasSession ? '<span class="muted small">有会话 · 无 Key</span>' : '<span class="muted">—</span>');
    const note = r.error
      ? `<span class="error small">${linerEsc(r.error)}</span>`
      : (r.cardError
        ? `<span class="warn small">绑卡: ${linerEsc(r.cardError)}</span>`
        : (r.promoError
          ? `<span class="warn small">promo: ${linerEsc(r.promoError)}</span>`
          : (r.egressIp ? `<span class="muted small">${linerEsc(r.egressIp)}</span>` : '')));
    const canRun = r.status === 'queued' || r.status === 'failed' || r.status === 'cancelled';
    const busy = r.status === 'running' || r.status === 'waiting' || r.status === 'verified';
    return `<tr>
      <td class="small">${linerEsc(r.email)}</td>
      <td>${linerBadge(r.status, r.statusText)}</td>
      <td>${stage}</td>
      <td>${proxy}</td>
      <td>${key}</td>
      <td>${note}</td>
      <td class="row-actions">
        ${canRun ? `<button type="button" class="btn small" data-liner-run="${linerEsc(r.id)}">${r.status === 'queued' ? '注册' : '重试'}</button>` : ''}
        ${busy ? `<button type="button" class="btn small ghost" data-liner-cancel="${linerEsc(r.id)}">取消</button>` : ''}
        ${r.hasKey ? `<button type="button" class="btn small" data-liner-key="${linerEsc(r.id)}">复制 Key</button>` : ''}
        <button type="button" class="btn small ghost" data-liner-del="${linerEsc(r.id)}">删除</button>
      </td>
    </tr>`;
  }).join('');
}

function renderLinerStatus(rows) {
  const el = document.getElementById('liner-status');
  if (!el) return;
  const count = (s) => rows.filter((r) => r.status === s).length;
  const withKey = rows.filter((r) => r.hasKey).length;
  const totalBalance = rows
    .filter((r) => r.hasKey)
    .reduce((n, r) => {
      const m = String(r.balanceDisplay || '').replace(/[^0-9.]/g, '');
      return n + (Number(m) || 0);
    }, 0);
  const items = [
    ['总数', rows.length, ''],
    ['待注册', count('queued'), count('queued') ? 'warn' : ''],
    ['注册中', count('running'), count('running') ? 'warn' : ''],
    ['等邮件', count('waiting'), count('waiting') ? 'warn' : ''],
    ['已完成', count('keyed'), count('keyed') ? 'ok' : ''],
    ['失败', count('failed'), count('failed') ? 'bad' : ''],
    ['Key', `${withKey}/${rows.length}`, ''],
    ['余额合计', `$${totalBalance}`, totalBalance ? 'ok' : ''],
  ];
  el.innerHTML = items
    .map(([k, v, cls]) => `<span class="badge ${cls}">${linerEsc(k)} ${linerEsc(v == null ? 0 : v)}</span>`)
    .join('');
}

function renderLinerLogs(lines) {
  const body = document.querySelector('#liner-log-table tbody');
  if (!body) return;
  body.innerHTML = lines.length
    ? lines.slice().reverse().map((l) => `<tr>
        <td class="small">${new Date(l.at).toLocaleTimeString()}</td>
        <td class="small">${linerEsc(l.type || '')}</td>
        <td class="small">${linerEsc(l.email || '')}</td>
        <td class="small">${linerEsc(l.msg || '')}</td>
      </tr>`).join('')
    : '<tr><td colspan="4" class="muted">暂无日志</td></tr>';
}

function startLinerPolling() {
  stopLinerPolling();
  linerPollTimer = setInterval(() => {
    if (document.hidden) return;
    if (!isLiner() || currentPage !== 'linerreg') { stopLinerPolling(); return; }
    loadLinerRegistrations().catch(() => {});
  }, 3000);
}

function stopLinerPolling() {
  if (linerPollTimer) { clearInterval(linerPollTimer); linerPollTimer = null; }
}

// ---------------------------------------------------------------- 设置页

async function loadLinerSettings() {
  if (!isLiner()) return;
  const errEl = document.getElementById('liners-error');
  if (errEl) errEl.textContent = '';
  try {
    const settings = await linerApi('/settings');
    linerSettings = settings;
    const set = (id, v) => { const el = document.getElementById(id); if (el != null) el.value = v; };
    set('liners-concurrency', settings.concurrency ?? 2);
    set('liners-mail-timeout', settings.mailTimeoutSec ?? 240);
    set('liners-mail-poll', settings.mailPollSec ?? 3);
    set('liners-request-timeout', settings.requestTimeoutSec ?? 45);
    set('liners-site-key', settings.siteKey || '');
    set('liners-action', settings.turnstileAction || 'magic-link-request');
    set('liners-captcha-attempts', settings.captchaAttempts ?? 3);
    set('liners-entry-type', settings.entryType || 'enter_service_domain');
    set('liners-promotion-type', settings.promotionType || 'sales_promo_code');
    set('liners-promo-code', settings.promoCode || '');
    set('liners-key-name', settings.keyName || 'liner-reg');
    set('liners-pace-scale', settings.paceScale ?? 1);
    set('liners-entry-url', settings.entryUrl || 'https://hey.liner.com/azr7vwx');
    set('liners-platform-base', settings.platformBase || '');
    set('liners-mail-base', settings.mailBase || '');
    set('liners-redeem-path', settings.redeemPath || '/redeem');
    set('liners-python-bin', settings.pythonBin || '');
    set('liners-card-holder', settings.cardholder || 'timstone');
    set('liners-card-country', settings.cardCountry || 'US');
    set('liners-card-postal', settings.cardPostal || '94612');
    set('liners-bind-timeout', settings.bindTimeoutSec ?? 150);
    const bind = document.getElementById('liners-bind-card');
    if (bind) bind.checked = settings.bindCard !== false;
    const cardsEl = document.getElementById('liners-cards');
    if (cardsEl && document.activeElement !== cardsEl) {
      cardsEl.value = '';
      cardsEl.placeholder = settings.cardCount
        ? `已保存 ${settings.cardCount} 张卡（${(settings.cards || []).join(', ')}）。粘贴新列表可整体替换。`
        : '5378xxxxxxxxxxxx----12/28----034----timstone----94612';
    }
    const redeem = document.getElementById('liners-redeem');
    if (redeem) redeem.checked = settings.redeemPromo !== false;
    const auto = document.getElementById('liners-auto-bind');
    if (auto) auto.checked = settings.autoBindProxy !== false;
    const tok = document.getElementById('liners-captcha-token');
    if (tok && document.activeElement !== tok) {
      tok.value = '';
      tok.placeholder = settings.captchaTokenSet
        ? `已保存（${settings.captchaTokenMasked}）。留空保存则保持不变。`
        : 'captcha.run 的 API 令牌';
    }
    const px = document.getElementById('liners-proxies');
    if (px && document.activeElement !== px) {
      px.value = '';
      px.placeholder = settings.proxyPoolCount
        ? `已保存 ${settings.proxyPoolCount} 个代理（凭据不回显）。粘贴新列表可整体替换，留空保存则保持不变。`
        : 'socks5://user:pass@host:port';
    }
  } catch (e) {
    if (errEl) errEl.textContent = e.message;
  }
}

function linerCollectSettings(includeProxies) {
  const val = (id) => { const el = document.getElementById(id); return el ? el.value : ''; };
  const out = {
    concurrency: Number(val('liners-concurrency')) || 2,
    mailTimeoutSec: Number(val('liners-mail-timeout')) || 240,
    mailPollSec: Number(val('liners-mail-poll')) || 3,
    requestTimeoutSec: Number(val('liners-request-timeout')) || 45,
    siteKey: val('liners-site-key').trim(),
    turnstileAction: val('liners-action').trim() || 'magic-link-request',
    captchaAttempts: Number(val('liners-captcha-attempts')) || 3,
    entryType: val('liners-entry-type').trim() || 'enter_service_domain',
    promotionType: val('liners-promotion-type').trim() || 'sales_promo_code',
    promoCode: val('liners-promo-code').trim(),
    redeemPromo: document.getElementById('liners-redeem')?.checked !== false,
    keyName: val('liners-key-name').trim() || 'liner-reg',
    paceScale: Number(val('liners-pace-scale')),
    autoBindProxy: document.getElementById('liners-auto-bind')?.checked !== false,
    pythonBin: val('liners-python-bin').trim(),
    bindCard: document.getElementById('liners-bind-card')?.checked !== false,
    cardholder: val('liners-card-holder').trim(),
    cardCountry: val('liners-card-country').trim().toUpperCase() || 'US',
    cardPostal: val('liners-card-postal').trim(),
    bindTimeoutSec: Number(val('liners-bind-timeout')) || 150,
    entryUrl: val('liners-entry-url').trim(),
    platformBase: val('liners-platform-base').trim(),
    mailBase: val('liners-mail-base').trim(),
    redeemPath: val('liners-redeem-path').trim(),
  };
  if (!Number.isFinite(out.paceScale)) out.paceScale = 1;
  // 打码令牌留空表示沿用已保存的，避免保存设置时清空
  const tok = val('liners-captcha-token').trim();
  if (tok) out.captchaToken = tok;
  if (includeProxies) {
    const el = document.getElementById('liners-proxies');
    const text = el ? el.value.trim() : '';
    if (text) out.proxies = text.split('\n').map((s) => s.trim()).filter(Boolean);
  }
  const cardsEl = document.getElementById('liners-cards');
  const cardsText = cardsEl ? cardsEl.value.trim() : '';
  if (cardsText) out.cards = cardsText.split('\n').map((s) => s.trim()).filter(Boolean);
  return out;
}

// ---------------------------------------------------------------- 绑定事件

function initLinerPage() {
  if (window.__linerInit) return;
  window.__linerInit = true;

  // 导入
  document.getElementById('liner-form')?.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const errEl = document.getElementById('liner-form-error');
    const resEl = document.getElementById('liner-bulk-result');
    errEl.textContent = '';
    resEl.textContent = '';
    const text = document.getElementById('liner-accounts').value;
    if (!text.trim()) { errEl.textContent = '请先粘贴账号'; return; }
    const pxEl = document.getElementById('liner-proxies');
    const payload = { text };
    if (pxEl && pxEl.value.trim()) {
      payload.proxies = pxEl.value.split('\n').map((s) => s.trim()).filter(Boolean);
    }
    try {
      const r = await linerApi('/candidates/bulk', { method: 'POST', body: JSON.stringify(payload) });
      resEl.textContent = `导入 ${r.added} 个，跳过 ${r.skipped} 个`
        + (r.errors && r.errors.length ? `；${r.errors.slice(0, 3).join('; ')}` : '');
      document.getElementById('liner-accounts').value = '';
      if (pxEl && payload.proxies) { pxEl.value = ''; delete pxEl.dataset.dirty; }
      await loadLinerRegistrations();
    } catch (e) {
      errEl.textContent = e.message;
    }
  });

  // 保存代理池（号池页）
  document.getElementById('liner-save-proxies')?.addEventListener('click', async () => {
    const errEl = document.getElementById('liner-form-error');
    const resEl = document.getElementById('liner-bulk-result');
    errEl.textContent = '';
    const pxEl = document.getElementById('liner-proxies');
    const text = pxEl ? pxEl.value.trim() : '';
    if (!text) { errEl.textContent = '代理池为空：不保存，避免误清空'; return; }
    try {
      const payload = linerCollectSettings(true);
      payload.proxies = text.split('\n').map((s) => s.trim()).filter(Boolean);
      await linerApi('/settings', { method: 'PUT', body: JSON.stringify(payload) });
      resEl.textContent = `已保存 ${payload.proxies.length} 个代理`;
      pxEl.value = ''; delete pxEl.dataset.dirty;
      await loadLinerRegistrations();
    } catch (e) {
      errEl.textContent = e.message;
    }
  });

  const pxEl = document.getElementById('liner-proxies');
  pxEl?.addEventListener('input', () => { pxEl.dataset.dirty = '1'; });

  document.getElementById('liner-refresh')?.addEventListener('click', () => {
    loadLinerRegistrations().catch((e) => toast(e.message));
  });

  // 批量注册
  document.getElementById('liner-bulk-run')?.addEventListener('click', async (ev) => {
    const btn = ev.currentTarget;
    btn.disabled = true;
    try {
      const r = await linerApi('/candidates/bulk-register', { method: 'POST', body: '{}' });
      toast(r.started ? `已排队 ${r.started} 个` : '没有可注册的账号');
      startLinerPolling();
      await loadLinerRegistrations();
    } catch (e) {
      toast(e.message);
    } finally {
      btn.disabled = false;
    }
  });

  // 导出
  document.getElementById('liner-export')?.addEventListener('click', () => {
    window.open('/api/liner/export', '_blank');
  });

  // 清理已完成
  document.getElementById('liner-clear-finished')?.addEventListener('click', async () => {
    if (!confirm('清空已完成/失败/取消的行？已注册账号请先复制 Key。')) return;
    try {
      const r = await linerApi('/candidates/clear-finished', { method: 'POST', body: '{}' });
      toast(`已清理 ${r.removed} 行`);
      await loadLinerRegistrations();
    } catch (e) {
      toast(e.message);
    }
  });

  // 行内操作（事件委托）
  document.getElementById('liner-rows')?.addEventListener('click', async (ev) => {
    const t = ev.target.closest('button');
    if (!t) return;
    const runId = t.dataset.linerRun;
    const keyId = t.dataset.linerKey;
    const delId = t.dataset.linerDel;
    const cancelId = t.dataset.linerCancel;
    try {
      if (runId) {
        const row = linerRows.find((r) => r.id === runId);
        const path = row && row.status === 'queued' ? '/register' : '/retry';
        await linerApi(`/candidates/${encodeURIComponent(runId)}${path}`, { method: 'POST', body: '{}' });
        startLinerPolling();
        await loadLinerRegistrations();
      } else if (cancelId) {
        await linerApi(`/candidates/${encodeURIComponent(cancelId)}/cancel`, { method: 'POST', body: '{}' });
        await loadLinerRegistrations();
      } else if (keyId) {
        const r = await linerApi(`/candidates/${encodeURIComponent(keyId)}/key`);
        await navigator.clipboard.writeText(r.apiKey);
        toast('已复制 API Key');
      } else if (delId) {
        if (!confirm('确定删除这个账号？已注册账号请先复制 Key。')) return;
        await linerApi(`/candidates/${encodeURIComponent(delId)}`, { method: 'DELETE' });
        await loadLinerRegistrations();
      }
    } catch (e) {
      toast(e.message);
    }
  });

  // 设置页保存
  document.getElementById('liners-save')?.addEventListener('click', async () => {
    const err = document.getElementById('liners-error');
    err.textContent = '';
    try {
      const payload = linerCollectSettings(true);
      const r = await linerApi('/settings', { method: 'PUT', body: JSON.stringify(payload) });
      linerSettings = r;
      const tok = document.getElementById('liners-captcha-token');
      if (tok && payload.captchaToken) { tok.value = ''; tok.placeholder = `已保存（${r.captchaTokenMasked}）。`; }
      const px = document.getElementById('liners-proxies');
      if (px && payload.proxies) {
        px.value = '';
        px.placeholder = `已保存 ${r.proxyPoolCount} 个代理（凭据不回显）。`;
      }
      const cardsEl = document.getElementById('liners-cards');
      if (cardsEl && payload.cards) {
        cardsEl.value = '';
        cardsEl.placeholder = `已保存 ${r.cardCount} 张卡（${(r.cards || []).join(', ')}）。`;
      }
      toast('已保存');
    } catch (e) {
      err.textContent = e.message;
    }
  });
}

window.POOL_LINER = {
  pages: LINER_PAGES,
  isLiner,
  loadLinerRegistrations,
  loadLinerSettings,
  startLinerPolling,
  stopLinerPolling,
  init: initLinerPage,
};
