'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const source = fs.readFileSync(path.join(__dirname, 'web/app.js'), 'utf8');
const cell = { innerHTML: '' };
const context = {
  $: () => cell,
  localStorage: { getItem: () => 'factory' },
  hitRate: () => null,
  costSum: () => '—',
  lifetimeCacheCell: (t) => t ? 'LIFE' + t.ck + '/' + t.cp : '—',
  o: { stats: { models: {} }, factoryUsage: { models: [] } },
};
vm.createContext(context);
vm.runInContext(source.slice(source.indexOf('const POOLS ='), source.indexOf('// navigator.clipboard')), context);
const start = source.indexOf('  const models = Object.entries(o.stats.models');
const end = source.indexOf('  const proxies = ', start);
assert.ok(start >= 0 && end > start);
const render = () => vm.runInContext('(() => {\n' + source.slice(start, end) + '\n})()', context);
const model = 'gemini <test>';
context.o.stats.models[model] = { r: 6, s: 6, c: 0, i: 3, o: 1 };
context.o.factoryUsage.models = [{ model, ttftP50Ms: 123, ttftP95Ms: 456, ttftSamples: 172 }];
render();
assert.match(cell.innerHTML, /123ms \/ 456ms<div class="acc-sub">累计样本 172<\/div>/);
assert.doesNotMatch(cell.innerHTML, /&lt;div|<test>/);
assert.match(cell.innerHTML, /gemini &lt;test&gt;/);
// Values are still escaped individually even though the container markup is not.
context.o.factoryUsage.models[0].ttftP50Ms = '<img src=x onerror=alert(1)>';
context.o.factoryUsage.models[0].ttftP95Ms = '<script>bad</script>';
render();
assert.doesNotMatch(cell.innerHTML, /<img|<script>/);
assert.match(cell.innerHTML, /&lt;img/);
context.o.factoryUsage.models = [];
render();
assert.doesNotMatch(cell.innerHTML, /累计样本|undefined/);
assert.doesNotMatch(cell.innerHTML, /LIFE/); // no cumulative data: the column shows —
context.o.cacheLifetime = { models: { [model]: { cp: 10, ck: 9, ckr: 1 }, 'idle-model': { cp: 100, ck: 50, ckr: 2 } } };
render();
assert.match(cell.innerHTML, /LIFE9\/10/);
assert.match(cell.innerHTML, /idle-model<div class="acc-sub">24h 无请求<\/div>.*LIFE50\/100/s);
assert.equal((cell.innerHTML.match(/<tr>/g) || []).length, 2);
assert.equal((cell.innerHTML.split('</tr>')[1].match(/<td/g) || []).length, 9);
delete context.o.cacheLifetime;
context.o.stats.models = {};
render();
assert.match(cell.innerHTML, /暂无请求/);
assert.match(cell.innerHTML, /colspan="9"/);
console.log('Overview TTFT markup, cumulative samples and escaping tests passed');
