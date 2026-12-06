// live.js and the page composer's pure parts, on a hand-rolled DOM stub.
const test = require('node:test');
const assert = require('node:assert/strict');
const live = require('../static/live.js');
const chat = require('../static/moe.js');

// A minimal element: enough of the DOM for region swaps.
class El {
  constructor(id, opts = {}) {
    this.id = id; this.attrs = new Set(opts.live ? ['data-live'] : []);
    this.children = opts.children || []; this.fields = opts.fields || [];
    this.details = opts.details || []; this.scrollTop = 0; this.replacedBy = null;
    for (const c of this.children) c.parent = this;
  }
  hasAttribute(name) { return this.attrs.has(name); }
  contains(node) { return node === this || this.children.some(c => c.contains(node)); }
  querySelectorAll(sel) { return sel === 'details' ? this.details : sel.startsWith('input') ? this.fields : []; }
  replaceWith(node) { this.replacedBy = node; }
}
const docOf = (...els) => ({
  body: {}, activeElement: null,
  getElementById(id) { return els.find(e => e.id === id && !e.replacedBy) || null; },
});

test('swapRegions replaces live regions by id and leaves others alone', () => {
  const a = new El('a', { live: true }); const b = new El('b'); const doc = docOf(a, b);
  const freshA = new El('a'); const freshB = new El('b'); const freshC = new El('c');
  assert.deepEqual(live.swapRegions(doc, [freshA, freshB, freshC], null), []);
  assert.equal(a.replacedBy, freshA);
  assert.equal(b.replacedBy, null, 'a region without data-live is not swapped');
});

test('a region with focus, a selection or an edited field is skipped', () => {
  const inner = new El('inner');
  const focused = new El('f', { live: true, children: [inner] });
  const selected = new El('s', { live: true, children: [new El('t')] });
  const edited = new El('e', { live: true, fields: [{ type: 'text', value: 'typed', defaultValue: '' }] });
  const clean = new El('c', { live: true, fields: [{ type: 'text', value: 'x', defaultValue: 'x' }] });
  const doc = docOf(focused, selected, edited, clean);
  doc.activeElement = inner;
  const selection = { isCollapsed: false, anchorNode: selected.children[0], focusNode: selected.children[0] };
  const skipped = live.swapRegions(doc, [new El('f'), new El('s'), new El('e'), new El('c')], selection);
  assert.deepEqual(skipped, ['f', 's', 'e']);
  assert.ok(clean.replacedBy);
});

test('an open <details> stays open across a swap, by id then position', () => {
  const oldD = [{ id: 'x', open: true }, { id: '', open: true }, { id: '', open: false }];
  const newD = [{ id: '', open: false }, { id: 'x', open: false }, { id: '', open: false }];
  live.keepOpen({ querySelectorAll: () => oldD }, { querySelectorAll: () => newD });
  assert.equal(newD[1].open, true, 'matched by id');
  assert.equal(newD[0].open, false);
  // The second old one (no id) matches position 1, already open by id.
  assert.equal(newD[2].open, false);
});

test('liveURL keeps the query and adds live=1', () => {
  assert.equal(live.liveURL({ pathname: '/', search: '?completed=30' }), '/?completed=30&live=1');
  assert.equal(live.liveURL({ pathname: '/serve', search: '' }), '/serve?live=1');
});

function liveEnv() {
  const listeners = {}; const sources = []; const dispatched = []; const swapped = []; const requests = [];
  let pending = null;
  const env = {
    doc: {
      hidden: false, body: {}, activeElement: null,
      addEventListener: (type, fn) => { (listeners[type] = listeners[type] || []).push(fn); },
      // moe:swapped follows every refetch; the topic tests count topics.
      dispatchEvent: e => { if (e.type === 'moe:swapped') swapped.push(e.type); else dispatched.push(e.type); },
      getElementById: () => null,
    },
    fetch(url) {
      requests.push(url);
      return new Promise((resolve, reject) => {
        pending = { resolve, reject };
      });
    },
    parse: () => [], getSelection: () => null, location: { pathname: '/', search: '' },
    CustomEvent: class { constructor(type) { this.type = type; } },
    EventSource: class { constructor(url) { this.url = url; this.closed = false; this.on = {}; sources.push(this); }
      addEventListener(t, fn) { this.on[t] = fn; } close() { this.closed = true; } },
    setTimeout: fn => fn(),
  };
  return {
    env, listeners, sources, dispatched, swapped, requests,
    release: (ok = true) => pending?.resolve({ ok, text: async () => '' }),
    fail: () => pending?.reject(new Error('network')),
  };
}

const settle = () => new Promise(resolve => setImmediate(resolve));

test('signals during a fetch collapse into one follow-up fetch', async () => {
  const h = liveEnv(); const l = live.createLive(h.env);
  const first = l.signal('board');
  l.signal('board'); l.signal('board'); l.signal('board');
  h.release(); await settle();
  h.release(); await first;
  assert.equal(h.requests.length, 2);
  assert.deepEqual(h.dispatched, ['moe:board', 'moe:board', 'moe:board', 'moe:board']);
});

test('a visible stream refreshes the run actions once per interruption', async () => {
  const h = liveEnv(); const l = live.createLive(h.env);
  const actions = new El('actions', { live: true });
  const fresh = new El('actions', { live: true });
  Object.assign(h.env.doc, docOf(actions));
  h.env.parse = () => [fresh];
  h.env.location = { pathname: '/run/alpha/fix-it', search: '?stage=build' };
  l.connect();
  const [source] = h.sources;
  source.on.open?.();
  assert.equal(h.requests.length, 0, 'a clean open keeps the rendered page');
  source.on.error?.();
  source.on.error?.();
  assert.equal(h.requests.length, 0, 'errors wait for recovery');
  source.on.open?.();
  assert.deepEqual(h.requests, ['/run/alpha/fix-it?stage=build&live=1']);
  h.release(); await settle();
  assert.equal(actions.replacedBy, fresh);
  assert.deepEqual(h.dispatched, [], 'recovery does not dispatch a topic');
  assert.ok(h.swapped.length > 0, 'a refetch announces its swap for the canvas page');
  assert.deepEqual(h.sources, [source], 'the browser retries the same source');
  assert.equal(source.closed, false);

  source.on.open();
  assert.equal(h.requests.length, 1, 'the first recovery consumed the interruption');
  source.on.error();
  source.on.open();
  assert.equal(h.requests.length, 2, 'a later interruption also catches up');
  h.release(); await settle();
});

test('the first open catches up after a failed initial connection', async () => {
  const h = liveEnv(); const l = live.createLive(h.env);
  l.connect();
  const [source] = h.sources;
  source.on.error?.();
  assert.equal(h.requests.length, 0);
  source.on.open?.();
  assert.equal(h.requests.length, 1);
  h.release(); await settle();
});

for (const [outcome, finish] of [
  ['a successful board response', h => h.release()],
  ['a failed board response', h => h.release(false)],
  ['a board network error', h => h.fail()],
]) {
  test(`stream recovery queues one follow-up after ${outcome}`, async () => {
    const h = liveEnv(); const l = live.createLive(h.env);
    l.connect();
    const [source] = h.sources;
    source.on.open?.();
    source.on.board();
    source.on.error?.();
    source.on.open?.();
    assert.equal(h.requests.length, 1, 'recovery shares the active fetch');
    finish(h); await settle();
    assert.equal(h.requests.length, 2, 'recovery fetches again after the board request settles');
    h.release(); await settle();
    assert.equal(h.requests.length, 2);
  });
}

// Recents for the Show more tests: n row links in a list, then the link.
function recents(n, doc, href = '/lore?keep=1&recents=40') {
  const rows = Array.from({ length: n }, (_, i) => ({ name: 'row' + i, focus() { doc.activeElement = this; } }));
  const link = { closest: sel => (sel === '[data-live]' ? region : null), getAttribute: k => (k === 'href' ? href : null) };
  const region = new El('nav-recents', { live: true, children: [new El('link')] });
  region.link = region.children[0];
  region.querySelectorAll = sel => (sel === 'li a' ? rows : []);
  region.contains = node => node === region || node === region.link || rows.includes(node);
  return { region, rows, link };
}
function showMoreEnv(href) {
  const h = liveEnv();
  const doc = h.env.doc;
  const old = recents(20, doc, href);
  const els = [old.region];
  doc.getElementById = id => els.find(e => e.id === id && !e.replacedBy) || null;
  old.region.replaceWith = node => { old.region.replacedBy = node; els.push(node); };
  const replaced = [];
  h.env.replaceURL = href => {
    replaced.push(href);
    const u = new URL(href, 'http://x');
    h.env.location = { pathname: u.pathname, search: u.search, hash: u.hash };
  };
  h.env.location = { pathname: '/lore', search: '?keep=1' };
  return { h, doc, old, els, replaced };
}

test('Show more replaces the URL, swaps Recents although its link has focus, and focuses the first new row', async () => {
  const { h, doc, old, replaced } = showMoreEnv();
  const l = live.createLive(h.env);
  doc.activeElement = old.region.link;
  const fresh = recents(40, doc);
  h.env.parse = () => [fresh.region];
  const done = l.more(old.link);
  assert.deepEqual(replaced, ['/lore?keep=1&recents=40']);
  assert.deepEqual(h.requests, ['/lore?keep=1&recents=40&live=1']);
  h.release(); await done;
  assert.equal(old.region.replacedBy, fresh.region, 'the focused region was swapped');
  assert.equal(doc.activeElement, fresh.rows[20], 'focus is on the first new row');

  // The next board signal follows the normal rule: focus in Recents keeps it.
  const later = recents(40, doc);
  h.env.parse = () => [later.region];
  const signal = l.signal('board');
  assert.deepEqual(h.requests.at(-1), '/lore?keep=1&recents=40&live=1', 'later refreshes keep the cap');
  h.release(); await signal;
  assert.equal(fresh.region.replacedBy, null, 'a later signal skips the focused region');
});

test('a Show more during a fetch is honoured by the follow-up fetch', async () => {
  const { h, doc, old } = showMoreEnv();
  const l = live.createLive(h.env);
  const first = l.signal('board');
  doc.activeElement = old.region.link;
  const stale = recents(20, doc);
  const fresh = recents(40, doc);
  h.env.parse = () => [stale.region];
  l.more(old.link);
  h.release(); await settle();
  assert.equal(old.region.replacedBy, null, 'the earlier fetch still respects focus');
  h.env.parse = () => [fresh.region];
  assert.deepEqual(h.requests, ['/lore?keep=1&live=1', '/lore?keep=1&recents=40&live=1']);
  h.release(); await first;
  assert.equal(old.region.replacedBy, fresh.region);
  assert.equal(doc.activeElement, fresh.rows[20]);
});

test('Show more amends the address as it is at the click, not as it was rendered', async () => {
  // The Closed list's own Show more rewrote the address after the nav was
  // rendered; the Recents link still carries the render-time query.
  const { h, doc, old, replaced } = showMoreEnv('/?recents=40');
  h.env.location = { pathname: '/', search: '?completed=60', hash: '#completed' };
  const l = live.createLive(h.env);
  doc.activeElement = old.region.link;
  h.env.parse = () => [recents(40, doc).region];
  const done = l.more(old.link);
  assert.deepEqual(replaced, ['/?completed=60&recents=40#completed'], 'the later completed cap and fragment are kept');
  assert.deepEqual(h.requests, ['/?completed=60&recents=40&live=1'], 'the refresh keeps the expanded Closed list');
  h.release(); await done;
});

test('the stream closes when hidden and reconnects with one refetch when shown', async () => {
  const h = liveEnv(); const l = live.createLive(h.env);
  l.connect();
  assert.equal(h.sources.length, 1);
  const [old] = h.sources;
  old.on.open?.();
  old.on.error?.();
  h.env.doc.hidden = true;
  old.on.open?.();
  assert.equal(h.requests.length, 0, 'an open while hidden does not fetch');
  old.on.error?.();
  h.listeners.visibilitychange[0]();
  assert.equal(old.closed, true); assert.equal(l.connected(), false);
  h.env.doc.hidden = false; h.listeners.visibilitychange[0]();
  assert.equal(h.sources.length, 2); assert.equal(l.connected(), true);
  h.sources[1].on.open?.();
  old.on.open?.();
  assert.equal(h.requests.length, 1);
  h.release(); await settle();
  // A chat signal is re-dispatched and does not refetch the page.
  h.sources[1].on.chat();
  assert.equal(h.requests.length, 1);
  assert.ok(h.dispatched.includes('moe:chat'));
});

test('search: debounce, arrow keys wrap, Enter opens, / never steals from a field', async () => {
  const handlers = {}; let fetched = 0; let navigated = null; const timers = [];
  const input = { value: '', addEventListener: (t, fn) => { handlers[t] = fn; } };
  const options = [0, 1, 2].map(i => ({ attrs: { href: '/run/a/' + i }, setAttribute(k, v) { this.attrs[k] = v; }, getAttribute(k) { return this.attrs[k]; } }));
  const pop = { hidden: true, innerHTML: '', querySelectorAll: () => options };
  const env = {
    fetch: async url => { fetched++; assert.match(url, /^\/search\?fragment=1&q=fix$/); return { text: async () => '<a role="option">' }; },
    setTimeout: fn => { timers.push(fn); return timers.length; }, clearTimeout: id => { timers[id - 1] = null; },
    navigate: href => { navigated = href; },
  };
  live.createSearch(env, input, pop);
  for (const v of ['f', 'fi', 'fix']) { input.value = v; handlers.input(); }
  const pending = timers.filter(Boolean);
  assert.equal(pending.length, 1, 'only the last keystroke fetches');
  await pending[0]();
  assert.equal(fetched, 1); assert.equal(pop.hidden, false);
  const key = k => { const e = { key: k, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } }; handlers.keydown(e); return e; };
  key('ArrowUp');
  assert.equal(options[2].attrs['aria-selected'], 'true', 'up from none wraps to the last');
  key('ArrowDown');
  assert.equal(options[0].attrs['aria-selected'], 'true', 'down wraps to the first');
  assert.ok(key('Enter').defaultPrevented);
  assert.equal(navigated, '/run/a/0');
  assert.equal(live.focusesSearch({ key: '/', target: { tagName: 'BODY' } }), true);
  for (const tagName of ['INPUT', 'TEXTAREA', 'SELECT']) assert.equal(live.focusesSearch({ key: '/', target: { tagName } }), false);
  assert.equal(live.focusesSearch({ key: '/', target: { tagName: 'DIV', isContentEditable: true } }), false);
  assert.equal(live.focusesSearch({ key: '/', ctrlKey: true, target: { tagName: 'BODY' } }), false);
});

test('the primary button has four states', () => {
  assert.deepEqual(chat.primaryState('', null, false, false), { mode: 'send', label: 'Send', disabled: true });
  assert.deepEqual(chat.primaryState('draft', null, false, false), { mode: 'send', label: 'Send', disabled: false });
  assert.deepEqual(chat.primaryState('', null, true, false), { mode: 'stop', label: 'Stop', disabled: false });
  assert.deepEqual(chat.primaryState('draft', null, true, false), { mode: 'send', label: 'Send', disabled: false });
  assert.equal(chat.primaryState('', { request_id: 'r', text: 't' }, true, false).label, 'Retry');
});

test('Escape stops a reply unless taken or the drawer is open', () => {
  const esc = { key: 'Escape', defaultPrevented: false };
  assert.equal(chat.stopsOnEscape(esc, true, false), true);
  assert.equal(chat.stopsOnEscape(esc, false, false), false);
  assert.equal(chat.stopsOnEscape(esc, true, true), false);
  assert.equal(chat.stopsOnEscape({ key: 'Escape', defaultPrevented: true }, true, false), false);
  assert.equal(chat.stopsOnEscape({ key: 'Enter' }, true, false), false);
});

test('patchBlocks keeps unchanged nodes and replaces changed ones', () => {
  const node = html => ({ outerHTML: html, replaceWith(n) { this.replaced = n; }, remove() { this.removed = true; } });
  const target = { kids: [], replaceChildren() { this.kids = []; }, appendChild(n) { this.kids.push(n); } };
  const p1 = node('<p>one</p>'); const p2 = node('<p>tw</p>');
  chat.patchBlocks(target, [p1, p2]);
  const p1b = node('<p>one</p>'); const p2b = node('<p>two</p>'); const p3 = node('<p>three</p>');
  const { added } = chat.patchBlocks(target, [p1b, p2b, p3]);
  assert.equal(target.moeBlocks[0].node, p1, 'an unchanged block keeps its node');
  assert.equal(p2.replaced, p2b);
  assert.deepEqual(added, [p2b, p3]);
  // A held block (a selection inside it) defers its change.
  const p1c = node('<p>one!</p>');
  const r = chat.patchBlocks(target, [p1c, p2b, p3], n => n === p1);
  assert.equal(r.deferred, true); assert.equal(target.moeBlocks[0].node, p1);
});

