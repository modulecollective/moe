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
  const listeners = {}; const sources = []; const dispatched = []; const requests = [];
  let pending = null;
  const env = {
    doc: {
      hidden: false, body: {}, activeElement: null,
      addEventListener: (type, fn) => { (listeners[type] = listeners[type] || []).push(fn); },
      dispatchEvent: e => dispatched.push(e.type),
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
    env, listeners, sources, dispatched, requests,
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

test('the page composer sends the subject line, a blank line and the text, and retries its identity', async () => {
  const draft = { text: '', outbox: null };
  chat.pageDraft(draft, 'alpha/fix-it', 'please look at the gate');
  assert.equal(draft.text, 'alpha/fix-it\n\nplease look at the gate');
  chat.pageDraft(draft, 'project alpha', 'x');
  assert.ok(draft.text.startsWith('project alpha\n\n'));
  chat.pageDraft(draft, 'alpha/fix-it', 'please look at the gate');
  let ids = 0; const makeID = () => 'req-' + ++ids; const sent = [];
  await assert.rejects(chat.submitDraft(draft, makeID, () => true, async o => { sent.push(o); throw new Error('network'); }));
  // Typing after a failed send keeps the unconfirmed text and identity.
  chat.pageDraft(draft, 'alpha/fix-it', 'edited after failure');
  await chat.submitDraft(draft, makeID, () => true, async o => { sent.push(o); return { request_id: o.request_id }; });
  assert.equal(sent[0].request_id, sent[1].request_id);
  assert.equal(sent[1].text, 'alpha/fix-it\n\nplease look at the gate');
  assert.equal(chat.acknowledge(draft, sent[1].request_id), true);
  // Its draft key never touches chat's.
  assert.notEqual(chat.draftKeys.page('root', 'alpha/fix-it'), chat.draftKeys.chat('root', 'alpha/fix-it'));
});
