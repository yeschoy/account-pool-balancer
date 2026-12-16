'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const webDir = path.join(__dirname, 'web');
const indexHtml = fs.readFileSync(path.join(webDir, 'index.html'), 'utf8');
const appJs = fs.readFileSync(path.join(webDir, 'app.js'), 'utf8');

// 1. Static markup & leak checks
assert.match(
  indexHtml,
  /<input id="auth-username"[^>]*placeholder="用户名"[^>]*required>/,
  'auth-username input must be required and not tell admins to leave it blank'
);
assert.doesNotMatch(indexHtml, /管理员留空|werelay12580/, 'index.html must not tell admins to leave username blank or leak admin username');
assert.doesNotMatch(appJs, /werelay12580/, 'app.js must not leak admin username to unauthenticated users');

// 2. Runtime behavior checks on app.js
function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    add: (...c) => c.forEach((x) => set.add(x)),
    remove: (...c) => c.forEach((x) => set.delete(x)),
    toggle: (c, force) => (force === undefined ? (set.has(c) ? set.delete(c) : set.add(c)) : (force ? set.add(c) : set.delete(c))),
    contains: (c) => set.has(c),
  };
}

function makeEl(id, initialClasses = []) {
  const listeners = {};
  return {
    id,
    value: '',
    textContent: '',
    innerHTML: '',
    placeholder: '',
    required: false,
    autocomplete: '',
    focused: false,
    classList: makeClassList(initialClasses),
    dataset: {},
    style: {},
    focus() { this.focused = true; },
    close() {},
    replaceChildren() {},
    querySelectorAll: () => [],
    addEventListener(type, fn) { (listeners[type] ||= []).push(fn); },
    async dispatch(type, ev = { preventDefault() {} }) {
      for (const fn of listeners[type] || []) await fn(ev);
    },
  };
}

const elements = new Map([
  ['#modal', makeEl('modal')],
  ['#modal-body', makeEl('modal-body')],
  ['#app', makeEl('app', ['hidden'])],
  ['#auth', makeEl('auth', ['hidden'])],
  ['#auth-hint', makeEl('auth-hint')],
  ['#auth-username', makeEl('auth-username')],
  ['#auth-password', makeEl('auth-password')],
  ['#auth-password2', makeEl('auth-password2', ['hidden'])],
  ['#auth-submit', makeEl('auth-submit')],
  ['#auth-error', makeEl('auth-error')],
  ['#auth-form', makeEl('auth-form')],
  ['#btn-logout', makeEl('btn-logout')],
  ['#btn-password', makeEl('btn-password')],
  ['#toast', makeEl('toast', ['hidden'])],
]);

const fetchCalls = [];
let sessionResp = { initialized: true, authenticated: false };

const ctx = {
  console,
  URL,
  Date,
  Set,
  Map,
  Math,
  Number,
  String,
  Array,
  Object,
  Error,
  Promise,
  JSON,
  parseFloat,
  setTimeout: () => 0,
  clearTimeout: () => {},
  setInterval: () => 0,
  clearInterval: () => {},
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: {},
  window: { isSecureContext: false, addEventListener: () => {}, location: { hash: '' } },
  document: {
    querySelector: (sel) => {
      if (!elements.has(sel)) elements.set(sel, makeEl(sel));
      return elements.get(sel);
    },
    querySelectorAll: () => [],
    addEventListener: () => {},
    createElement: () => makeEl('dyn'),
    body: { appendChild: () => {} },
  },
  fetch: async (url, opt = {}) => {
    fetchCalls.push({ url, method: opt.method || 'GET', body: opt.body ? JSON.parse(opt.body) : undefined });
    if (url === '/api/session') {
      return { ok: true, status: 200, json: async () => sessionResp };
    }
    if (url === '/api/login' || url === '/api/setup') {
      sessionResp = { initialized: true, authenticated: true, role: 'admin', username: 'werelay12580', csrf: 'tok123' };
      return { ok: true, status: 200, json: async () => ({ csrf: 'tok123' }) };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  },
};
ctx.globalThis = ctx;
vm.createContext(ctx);

const cutIdx = appJs.indexOf("$('#btn-logout').addEventListener");
assert.ok(cutIdx > 0, 'expected auth form block in app.js');
vm.runInContext(
  appJs.slice(0, cutIdx) +
    '\nfunction showApp() { globalThis.__showAppCalled = true; }\n' +
    'globalThis.__exports = { safeHref, showAuth, setAuthMode: (m) => { authMode = m; } };\n',
  ctx
);

(async () => {
  const { safeHref, showAuth, setAuthMode } = ctx.__exports;
  assert.equal(safeHref('https://example.com/auth?code=1'), 'https://example.com/auth?code=1');
  assert.equal(safeHref('http://localhost:8790/cb'), 'http://localhost:8790/cb');
  assert.equal(safeHref('javascript:alert(1)'), '#');
  assert.equal(safeHref('data:text/html,<script>alert(1)</script>'), '#');
  assert.equal(safeHref('not a url'), '#');

  setAuthMode('login');
  showAuth();
  assert.equal(elements.get('#auth-username').classList.contains('hidden'), false);
  assert.equal(elements.get('#auth-username').required, true);
  assert.equal(elements.get('#auth-hint').textContent, '请输入用户名和密码登录。');

  elements.get('#auth-username').value = '   ';
  elements.get('#auth-password').value = 'StrongPass123!';
  await elements.get('#auth-form').dispatch('submit');
  assert.equal(elements.get('#auth-error').textContent, '请输入用户名');
  assert.equal(fetchCalls.length, 0);

  elements.get('#auth-username').value = 'werelay12580';
  elements.get('#auth-password').value = 'StrongPass123!';
  await elements.get('#auth-form').dispatch('submit');
  assert.equal(fetchCalls[0].url, '/api/login');
  assert.deepEqual(fetchCalls[0].body, { username: 'werelay12580', password: 'StrongPass123!' });
  assert.equal(ctx.__showAppCalled, true);

  setAuthMode('setup');
  showAuth();
  assert.equal(elements.get('#auth-username').classList.contains('hidden'), false);
  assert.equal(elements.get('#auth-username').required, true);
  assert.equal(elements.get('#auth-username').placeholder, '管理员用户名');
  elements.get('#auth-username').value = '';
  elements.get('#auth-password').value = 'StrongPass123!';
  elements.get('#auth-password2').value = 'StrongPass123!';
  const beforeCalls = fetchCalls.length;
  await elements.get('#auth-form').dispatch('submit');
  assert.equal(elements.get('#auth-error').textContent, '请输入用户名');
  assert.equal(fetchCalls.length, beforeCalls);

  console.log('auth web tests passed (username required for login & setup, no username leak, safeHref XSS guard)');
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
