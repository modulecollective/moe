const assert = require('node:assert/strict');
const fs = require('node:fs');
const page = fs.readFileSync(0, 'utf8');
assert.match(page, /<script defer src="\/static\/header\.js"><\/script>/);
const refreshAttrs = [...page.matchAll(/data-header-refresh="([^"]+)"/g)];
assert.equal(refreshAttrs.length, 1, 'one observation poller per page');
const url = refreshAttrs[0][1];
const fullStatus = url === '/run-status';
assert.equal(url, fullStatus ? '/run-status' : '/run-status?header=1');
const summary = {textContent: 'Default: stylesheet'};
const error = {textContent: ''};
const revision = {value: '0'};
const button = {};
const pauseSummary = {textContent: ''}, pauseError = {textContent: ''}, pauseRevision = {value: '0'}, pauseButton = {}, pauseForm = {};
const pause = {querySelector: s => ({
 '[data-pause-summary]': pauseSummary, '[data-pause-error]': pauseError,
 '[name="revision"]': pauseRevision, 'button': pauseButton, 'form': pauseForm
})[s]};
const cluster = {textContent: 'serve unarmed · up 0m'};
const quota = {textContent: '', hidden: true};
const hasQuota = page.includes('data-pulse-quota');
const clock = {textContent: 'Thu 26 Nov 14:07'};
const hasCluster = page.includes('data-serve-cluster'), hasClock = page.includes('data-clock');
const rows = [...page.matchAll(/<span class="note run-status" data-key="([^"]+)">([^<]*)<\/span>/g)]
  .map(m => ({dataset: {key: m[1]}, textContent: m[2]}));
const badges = [...page.matchAll(/<span class="badge blocked" data-blocked-key="([^"]+)"( hidden)?>blocked<\/span>/g)]
  .map(m => ({dataset: {blockedKey: m[1]}, hidden: !!m[2]}));
assert.equal(rows.length, badges.length);
const menu = {dataset: {headerRefresh: url}, querySelector: s => ({
  '[data-agent-summary]': summary,
  '[data-agent-error]': error,
  '[name="revision"]': revision
})[s]};
let visibility, timer, reply, toggle, savedTheme, polls = 0, starts = 0;
const document = {
  hidden: false, activeElement: button,
  documentElement: {dataset: {theme: 'light'}},
  getElementById: id => {
    if (id === 'serve-pause') return page.includes('id="serve-pause"') ? pause : null;
    assert.equal(id, 'theme-toggle');
    return {addEventListener: (name, cb) => { assert.equal(name, 'click'); toggle = cb; }};
  },
  querySelector: s => {
    if (s === '[data-header-refresh]') return menu;
    if (s === '[data-pulse-quota]') return hasQuota ? quota : null;
    if (s === '[data-clock]') return hasClock ? clock : null;
    assert.equal(s, '[data-serve-cluster]'); return hasCluster ? cluster : null;
  },
  querySelectorAll: s => {
    if (s === '.run-status[data-key]') return rows;
    assert.equal(s, '[data-blocked-key]'); return badges;
  },
  addEventListener: (name, cb) => { assert.equal(name, 'visibilitychange'); visibility = cb; }
};
new Function('document', 'localStorage', 'fetch', 'setInterval', 'clearInterval', process.argv[2])(
  document,
  {setItem: (key, theme) => { assert.equal(key, 'moe-theme'); savedTheme = theme; }},
  (requestURL, opts) => {
    assert.equal(requestURL, url); assert.equal(opts.cache, 'no-store'); polls++;
    return new Promise(resolve => { reply = resolve; });
  },
  (callback, delay) => { assert.equal(delay, fullStatus ? 5000 : 60000); timer = callback; starts++; return 1; },
  () => { timer = null; }
);
const flush = () => new Promise(setImmediate);
async function refresh(text, rev, err = '', status = 'serve armed · up 4m · 3 unpushed', blocked = true, present = true) {
  timer();
  reply({ok: true, json: async () => ({
    __pause_summary: 'new automatic sweeps ' + (rev % 2 ? 'paused until tomorrow' : 'unpaused'),
    __pause_revision: String(rev), __pause_error: err, __pause_active: rev % 2 ? 'true' : 'false',
    __agent_summary: text, __agent_revision: String(rev), __agent_error: err,
    __pulse_quota: rev % 2 ? 'claude · quota exhausted · retry after Thu 14:30 PST' : '',
    __serve_cluster: status, __clock: 'Thu 26 Nov 14:0' + rev, ...(present ? Object.fromEntries(rows.map(row => [row.dataset.key, {summary: '<working>', stage_blocked: blocked}])) : {})
  })});
  await flush();
  assert.equal(summary.textContent, text);
  assert.equal(revision.value, String(rev));
  assert.equal(error.textContent, err);
  if (page.includes('id="serve-pause"')) {
    assert.equal(pauseSummary.textContent, 'new automatic sweeps ' + (rev % 2 ? 'paused until tomorrow' : 'unpaused'));
    assert.equal(pauseError.textContent, err);
    assert.equal(pauseRevision.value, String(rev));
    assert.equal(pauseButton.textContent, rev % 2 ? 'Unpause' : 'Pause for 24 hours');
    assert.equal(pauseButton.disabled, !!err);
    assert.equal(pauseForm.action, rev % 2 ? '/serve/unpause' : '/serve/pause');
  }
  if (hasQuota) {
    assert.equal(quota.hidden, !(rev % 2));
    assert.equal(quota.textContent, rev % 2 ? 'claude · quota exhausted · retry after Thu 14:30 PST' : '');
  }
  if (hasCluster) assert.equal(cluster.textContent, status);
  if (hasClock) assert.equal(clock.textContent, 'Thu 26 Nov 14:0' + rev);
  rows.forEach(row => assert.equal(row.textContent, present ? '<working>' : ''));
  badges.forEach(badge => assert.equal(badge.hidden, !(present && blocked)));
  assert.equal(document.activeElement, button, 'focused control was replaced');
}
(async () => {
  assert.equal(starts, 1);
  toggle();
  assert.equal(document.documentElement.dataset.theme, 'dark');
  assert.equal(savedTheme, 'dark');
  await refresh('Default: Codex until tomorrow', 1);
  await refresh('Default: stylesheet', 1, '', undefined, false); // expiry has no new revision
  await refresh('Default: unavailable', 0, 'malformed record', 'serve armed · up 4m · push failing 12m · 3 unpushed');
  await refresh('Default: Claude until tomorrow', 2, '', 'serve armed · up 4m', true);
  await refresh('Default: Claude until tomorrow', 2, '', 'serve armed · up 4m', true, false);
  const lastClock = clock.textContent;
  const lastCluster = cluster.textContent;
  timer(); reply({ok: false}); await flush();
  assert.equal(clock.textContent, lastClock, 'failure erased last good clock');
  assert.equal(cluster.textContent, lastCluster, 'failure erased last good status');
  timer(); // A response arriving after the tab hides must not paint.
  document.hidden = true; visibility(); assert.equal(timer, null);
  reply({ok: true, json: async () => ({__clock: 'wrong', __serve_cluster: 'wrong'})}); await flush();
  assert.equal(clock.textContent, lastClock);
  assert.equal(cluster.textContent, lastCluster);
  const before = polls;
  document.hidden = false; visibility();
  assert.equal(polls, before + 1, 'return to tab must observe immediately');
  assert.equal(starts, 2);
  reply({ok: false}); await flush();
})().catch(err => { console.error(err); process.exitCode = 1; });
