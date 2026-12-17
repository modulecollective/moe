// live.js, copy.js and the page composer's pure parts, on a hand-rolled DOM
// stub.
const test = require('node:test');
const assert = require('node:assert/strict');
const live = require('../static/live.js');
const chat = require('../static/moe.js');
const { createCopy } = require('../static/copy.js');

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

test('a Read box painted from storage leaves the Files list swappable; an unsaved toggle holds it', () => {
  // diff.js sets defaultChecked with checked when it paints or saves a mark.
  const painted = new El('diff-index-rows', { live: true, fields: [{ type: 'checkbox', checked: true, defaultChecked: true }] });
  const unsaved = new El('other', { live: true, fields: [{ type: 'checkbox', checked: true, defaultChecked: false }] });
  const doc = docOf(painted, unsaved);
  assert.deepEqual(live.swapRegions(doc, [new El('diff-index-rows'), new El('other')], null), ['other']);
  assert.ok(painted.replacedBy, 'no focus and no unsaved change: the list swaps');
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


// copy.js's button, on a small DOM stub: elements with classes, attributes,
// children and listeners; `.prose pre:not([data-diagram])` and
// `[data-copy]` are the only selectors the decorators ask for, and
// `.code-copy` / `code` / `.icon-btn` the only ones an element is asked for.
class CEl {
  constructor(tag, opts = {}) {
    this.tagName = tag.toUpperCase(); this.children = []; this.parent = null; this.attrs = {};
    this.listeners = {}; this.style = {}; this.text = opts.text || ''; this.classes = new Set(opts.classes || []);
    this.prose = !!opts.prose; this.focused = 0; this.blurred = 0;
    const self = this;
    this.classList = {
      add: (...c) => c.forEach(x => self.classes.add(x)),
      remove: (...c) => c.forEach(x => self.classes.delete(x)),
      contains: c => self.classes.has(c),
    };
    for (const c of opts.children || []) this.appendChild(c);
  }
  set className(v) { this.classes = new Set(String(v).split(/\s+/).filter(Boolean)); }
  get textContent() { return this.text + this.children.map(c => c.textContent).join(''); }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  hasAttribute(k) { return k in this.attrs; }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  remove() { if (this.parent) { this.parent.children = this.parent.children.filter(c => c !== this); this.parent = null; } }
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  focus() { this.focused++; }
  blur() { this.blurred++; }
  inProse() { for (let n = this.parent; n; n = n.parent) if (n.prose) return true; return false; }
  matches(sel) {
    if (sel === '.prose pre:not([data-diagram])') return this.tagName === 'PRE' && !this.hasAttribute('data-diagram') && this.inProse();
    if (sel === '.code-copy') return this.classes.has('code-copy');
    if (sel === '[data-copy]') return this.hasAttribute('data-copy');
    if (sel === '.icon-btn') return this.classes.has('icon-btn');
    if (sel === 'code') return this.tagName === 'CODE';
    throw new Error('stub selector: ' + sel);
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = n => { for (const c of n.children) { if (c.matches(sel)) out.push(c); walk(c); } };
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
}

// copyEnv is a page for createCopy: navigator as given, execCommand
// recording the textarea it copied from and answering `copies`.
function copyEnv({ clipboard, copies = true } = {}) {
  const body = new CEl('body');
  const log = { exec: [], timers: [] };
  const doc = {
    body, activeElement: body,
    createElement: tag => {
      const el = new CEl(tag);
      if (tag === 'textarea') {
        el.select = () => { log.selected = el.value; };
        el.setSelectionRange = (a, b) => { log.range = [a, b]; };
      }
      return el;
    },
    execCommand(cmd) {
      const area = body.children.find(c => c.tagName === 'TEXTAREA');
      log.exec.push({ cmd, value: area && area.value, style: area && area.style.cssText });
      return copies;
    },
  };
  const env = { doc, navigator: clipboard === undefined ? {} : { clipboard }, setTimeout: (fn, ms) => log.timers.push({ fn, ms }) };
  return { env, doc, body, log, copy: createCopy(env) };
}

test('copyText writes through the clipboard API when the page has one', async () => {
  const written = [];
  const { copy, body, log } = copyEnv({ clipboard: { writeText: async t => { written.push(t); } } });
  assert.equal(await copy.copyText('echo hi'), true);
  assert.deepEqual(written, ['echo hi']);
  assert.equal(log.exec.length, 0, 'no fallback when writeText succeeds');
  assert.equal(body.children.length, 0, 'no textarea left behind');
});

test('copyText falls back to a selected textarea where navigator.clipboard is undefined', async () => {
  const { copy, body, log } = copyEnv();
  assert.equal(await copy.copyText('make test'), true);
  assert.deepEqual(log.exec.map(e => [e.cmd, e.value]), [['copy', 'make test']]);
  assert.equal(log.selected, 'make test');
  assert.deepEqual(log.range, [0, 'make test'.length]);
  assert.match(log.exec[0].style, /font-size:16px/, 'iOS does not zoom onto the field');
  assert.equal(body.children.length, 0, 'the textarea is removed');
});

test('copyText falls back when writeText rejects, and reports execCommand refusing', async () => {
  const rejecting = { writeText: async () => { throw new Error('NotAllowedError'); } };
  let { copy, log } = copyEnv({ clipboard: rejecting });
  assert.equal(await copy.copyText('x'), true);
  assert.equal(log.exec.length, 1, 'a rejected writeText falls through to execCommand');
  ({ copy, log } = copyEnv({ copies: false }));
  assert.equal(await copy.copyText('x'), false);
});

test('the fallback gives focus back to the element that held it', async () => {
  const { copy, doc } = copyEnv();
  const held = new CEl('button');
  doc.activeElement = held;
  await copy.copyText('x');
  assert.equal(held.focused, 1);
});

test('decorateCode puts one button on each rendered code block, never a diagram', () => {
  const code = new CEl('code', { text: 'go test ./...' });
  const pre = new CEl('pre', { children: [code] });
  const bare = new CEl('pre', { text: 'plain' });
  const diagram = new CEl('pre', { text: 'graph TD' }); diagram.setAttribute('data-diagram', 'mermaid');
  const outside = new CEl('pre', { text: 'not markdown' });
  const article = new CEl('article', { prose: true, children: [pre, bare, diagram] });
  const page = new CEl('main', { children: [article, outside] });
  const before = [pre, bare].map(p => p.textContent);
  const { copy } = copyEnv();
  copy.decorateCode(page);
  copy.decorateCode(page);
  const buttons = p => p.children.filter(c => c.classes.has('code-copy'));
  assert.equal(buttons(pre).length, 1, 'one button, even after a second pass');
  assert.equal(buttons(bare).length, 1);
  assert.equal(buttons(diagram).length, 0, 'a Mermaid block is drawn, not copied');
  assert.equal(buttons(outside).length, 0, 'only rendered markdown (.prose) gets a button');
  assert.deepEqual([pre, bare].map(p => p.textContent), before, 'the button adds no text: the comment rail anchors on it');
  assert.equal(buttons(pre)[0].attrs['aria-label'], 'Copy code');
  // A block passed in itself is decorated too (chat hands over added nodes).
  const added = new CEl('pre', { text: 'added' }); article.appendChild(added);
  copy.decorateCode(added);
  assert.equal(buttons(added).length, 1);
});

test('a code button copies its code, marks the outcome, and lets go of focus after a pointer click', async () => {
  const code = new CEl('code', { text: 'npm ci' });
  const pre = new CEl('pre', { children: [code] });
  new CEl('article', { prose: true, children: [pre] });
  const { copy, log } = copyEnv();
  copy.decorateCode(pre);
  const b = pre.children[1];
  await b.listeners.click[0]({ detail: 1 });
  assert.equal(log.exec[0].value, 'npm ci', 'the code text, not the button');
  assert.ok(b.classes.has('done'));
  assert.equal(b.blurred, 1, 'a pointer click blurs: live.js skips a region holding focus');
  assert.equal(log.timers[0].ms, 1200);
  log.timers[0].fn();
  assert.ok(!b.classes.has('done'));
  await b.listeners.click[0]({ detail: 0 });
  assert.equal(b.blurred, 1, 'keyboard activation keeps focus');
});

test('a failed copy marks the button failed and says so in its title', async () => {
  const { copy, log } = copyEnv({ copies: false });
  const b = copy.button(() => 'text', 'Copy message');
  await b.listeners.click[0]({ detail: 1 });
  assert.ok(b.classes.has('failed'));
  assert.equal(b.title, 'Copy failed');
  log.timers[0].fn();
  assert.ok(!b.classes.has('failed'));
  assert.equal(b.title, 'Copy message');
});

test('decorateCopy fills each [data-copy] marker with one button that copies its value', async () => {
  const mark = new CEl('span'); mark.setAttribute('data-copy', 'copy-run-slug-button'); mark.setAttribute('data-copy-label', 'Copy run slug');
  const unlabelled = new CEl('span'); unlabelled.setAttribute('data-copy', 'x');
  const plain = new CEl('span');
  const heading = new CEl('h1', { text: 'moe/copy-run-slug-button' });
  const page = new CEl('main', { children: [new CEl('div', { children: [heading, mark] }), unlabelled, plain] });
  const { copy, log } = copyEnv();
  copy.decorateCopy(page);
  copy.decorateCopy(page);
  assert.equal(mark.children.length, 1, 'one button, even after a second pass');
  assert.equal(plain.children.length, 0, 'an element without the attribute gets nothing');
  assert.equal(heading.children.length, 0, 'the heading is left alone');
  const b = mark.children[0];
  assert.ok(b.classes.has('icon-btn'));
  assert.equal(b.attrs['aria-label'], 'Copy run slug');
  assert.equal(b.title, 'Copy run slug');
  assert.equal(unlabelled.children[0].attrs['aria-label'], 'Copy', 'a marker without a label falls back to Copy');
  await b.listeners.click[0]({ detail: 1 });
  assert.deepEqual(log.exec.map(e => e.value), ['copy-run-slug-button'], 'the bare value, not the heading text');
  assert.ok(b.classes.has('done'));
  assert.equal(b.blurred, 1);
  // A marker passed in itself is filled too.
  const added = new CEl('span'); added.setAttribute('data-copy', 'y');
  copy.decorateCopy(added);
  assert.equal(added.children.length, 1);
});

test('decorateCopy goes through the clipboard API where the page has one', async () => {
  const written = [];
  const mark = new CEl('span'); mark.setAttribute('data-copy', 'fix-it');
  const { copy, log } = copyEnv({ clipboard: { writeText: async t => { written.push(t); } } });
  copy.decorateCopy(mark);
  await mark.children[0].listeners.click[0]({ detail: 1 });
  assert.deepEqual(written, ['fix-it']);
  assert.equal(log.exec.length, 0);
});

// The Closed list's Show more, the inline script completed_chunk.html
// ships, on a stub page: it swaps the fetched rows in and decorates their
// copy markers when copy.js is already loaded; while it is still loading,
// copy.js's own startup scan finds them.
test('Closed Show more decorates the new rows\' copy markers when copy.js is loaded', async () => {
  const fs = require('node:fs');
  const path = require('node:path');
  const vm = require('node:vm');
  const html = fs.readFileSync(path.join(__dirname, '../templates/completed_chunk.html'), 'utf8');
  const script = html.slice(html.indexOf('<script>') + '<script>'.length, html.indexOf('</script>'));
  const rows = '<li class="row"><span class="row-name"><a class="slug" href="/run/p/old">p/old</a><span data-copy="p/old" data-copy-label="Copy run slug"></span></span></li>';
  for (const loaded of [true, false]) {
    const clicks = [];
    const list = { innerHTML: '' };
    const button = { dataset: { next: '30' }, parentNode: { remove() {} }, setAttribute() {} };
    const decorated = [];
    const win = {
      document: {
        addEventListener(type, fn) { if (type === 'click') clicks.push(fn); },
        getElementById: id => ({ 'completed-rows': list, 'completed-count': { textContent: '' } })[id] || null,
        createElement: () => ({
          set innerHTML(v) { this.chunk = { innerHTML: rows, dataset: { next: '0', shown: '6', total: '6', more: '' } }; },
          querySelector() { return this.chunk; },
        }),
      },
      location: { href: 'http://moe.test/' },
      history: { state: null, replaceState() {} },
      URL,
      fetch: async () => ({ text: async () => '<div class="completed-chunk"></div>' }),
    };
    if (loaded) win.moeCopy = { decorateCopy: scope => decorated.push(scope.innerHTML) };
    win.window = win;
    vm.runInNewContext(script, win);
    let prevented = false;
    clicks[0]({ target: { closest: sel => (sel === '#completed-more' ? button : null) }, preventDefault() { prevented = true; } });
    await new Promise(resolve => setImmediate(resolve));
    assert.ok(prevented, 'Show more stays on the page');
    assert.equal(list.innerHTML, rows);
    assert.deepEqual(decorated, loaded ? [rows] : [], 'decorated after the swap, once, only when copy.js is there');
  }
});
