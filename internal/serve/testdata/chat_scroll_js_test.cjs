// Chat's follow/reading rule, driven through the real moe.js page script
// on a hand-rolled DOM stub (no jsdom in the sandbox). The stub models
// what the scroll logic reads: element trees, classes, data attributes,
// the timeline's scroll geometry (100px per entry, a 500px viewport with a
// one-row composer), the composer's share of the flex column, and
// sessionStorage. It does not model CSS or real HTML parsing.
// MOE_JS points the harness at another copy of the script, which is how
// the fix was shown to fail first against the previous moe.js.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const source = fs.readFileSync(process.env.MOE_JS || path.join(__dirname, '..', 'static', 'moe.js'), 'utf8');
// copy.js loads before moe.js on the page and gives chat its copy button.
const copySource = fs.readFileSync(path.join(__dirname, '..', 'static', 'copy.js'), 'utf8');
const positionKey = 'moe-position:';

class Node {
  constructor(tag) {
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.parentNode = null;
    this.dataset = {};
    this.attrs = {};
    this.style = {};
    this.hidden = false;
    this.listeners = {};
    this.text = '';
    this.classes = new Set();
    const self = this;
    this.classList = {
      add: (...c) => c.forEach(x => self.classes.add(x)),
      remove: (...c) => c.forEach(x => self.classes.delete(x)),
      toggle: (c, on) => { if (on === undefined ? !self.classes.has(c) : on) self.classes.add(c); else self.classes.delete(c); },
      contains: c => self.classes.has(c),
    };
  }
  set className(v) { this.classes = new Set(String(v).split(/\s+/).filter(Boolean)); }
  get className() { return Array.from(this.classes).join(' '); }
  set textContent(v) { this.text = String(v); this.children = []; }
  get textContent() { return this.text + this.children.map(c => c.textContent).join(''); }
  set innerHTML(v) { this.html = v; this.children = []; }
  get innerHTML() { return this.html || ''; }
  get outerHTML() { return '<' + this.tagName + '>' + this.textContent; }
  get content() { return { children: [] }; }
  get firstElementChild() { return this.children[0] || null; }
  get nextSibling() { const p = this.parentNode; return p ? p.children[p.children.indexOf(this) + 1] || null : null; }
  get childElementCount() { return this.children.length; }
  get isConnected() { let n = this; while (n) { if (n.root) return true; n = n.parentNode; } return false; }
  detach() { if (this.parentNode) { const s = this.parentNode.children; s.splice(s.indexOf(this), 1); this.parentNode = null; } }
  appendChild(c) { c.detach(); c.parentNode = this; this.children.push(c); return c; }
  append(...cs) { for (const c of cs) this.appendChild(typeof c === 'string' ? text(c) : c); }
  prepend(c) { c.detach(); c.parentNode = this; this.children.unshift(c); }
  insertBefore(c, ref) {
    if (!ref) return this.appendChild(c);
    c.detach(); c.parentNode = this; this.children.splice(this.children.indexOf(ref), 0, c); return c;
  }
  replaceChildren(...cs) { for (const c of this.children) c.parentNode = null; this.children = []; this.append(...cs); }
  replaceWith(n) { const p = this.parentNode; p.insertBefore(n, this); this.detach(); }
  remove() { this.detach(); }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k]; }
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  dispatch(type) { for (const fn of this.listeners[type] || []) fn({ type, preventDefault() {} }); }
  focus() {}
  getBoundingClientRect() {
    // An entry sits at its index * 100px in the timeline, less the scroll.
    let pane = this.parentNode;
    while (pane && !(pane instanceof Pane)) pane = pane.parentNode;
    if (!pane || !this.classes.has('moe-entry')) return { top: 0, bottom: 100 };
    const top = 100 * pane.querySelectorAll('.moe-entry').indexOf(this) - pane.scrollTop;
    return { top, bottom: top + 100 };
  }
  matches(sel) {
    return sel.split(',').some(one => {
      one = one.trim();
      const attr = one.match(/^\[data-([a-z-]+)(?:="([^"]*)")?\]$/);
      if (attr) return attr[1] in this.dataset && (attr[2] === undefined || String(this.dataset[attr[1]]) === attr[2]);
      const m = one.match(/^([a-z]*)((?:\.[a-z0-9-]+)*)$/i);
      if (!m) throw new Error('stub selector: ' + one);
      if (m[1] && m[1].toUpperCase() !== this.tagName) return false;
      return m[2].split('.').filter(Boolean).every(c => this.classes.has(c));
    });
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = n => { for (const c of n.children) { if (c.matches(sel)) out.push(c); walk(c); } };
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  closest(sel) { let n = this; while (n) { if (n.matches && n.matches(sel)) return n; n = n.parentNode; } return null; }
}
// The reply box: its content is `row` px per line, and whatever height it
// is given comes off the timeline, as the shared flex column does.
// `height: auto` is its rows="1" height. Like a browser, the pane clamps
// scrollTop the moment it shrinks.
function composer(pane) {
  const box = new Node('textarea');
  let height = row;
  box.style = {
    get height() { return height + 'px'; },
    set height(v) {
      height = v === 'auto' ? row : parseFloat(v);
      pane.clientHeight = paneHeight - (height - row);
      pane.scrollTop = pane.scrollTop;
    },
  };
  Object.defineProperty(box, 'scrollHeight', { get: () => row * Math.max(1, box.value.split('\n').length) });
  return box;
}
function text(s) { const n = new Node('#text'); n.text = s; n.matches = () => false; return n; }

// The timeline's geometry: every rendered entry is 100px tall. The pane is
// 500px tall beside a one-row composer.
const paneHeight = 500;
const row = 24;
class Pane extends Node {
  constructor() { super('div'); this.clientHeight = paneHeight; this.top = 0; }
  get scrollHeight() { return Math.max(this.clientHeight, 100 * this.querySelectorAll('.moe-entry').length); }
  get scrollTop() { return this.top; }
  set scrollTop(v) { this.top = Math.max(0, Math.min(v, this.scrollHeight - this.clientHeight)); }
}

// A conversation of `latest` turns, each a single reply.
function server(conv) {
  return async url => {
    const u = new URL(url, 'http://moe.test');
    let body;
    if (u.pathname === '/chat/api/history') {
      const before = Number(u.searchParams.get('before'));
      body = [];
      for (let s = conv.latest; s >= 1 && body.length < 10; s--) if (!before || s < before) body.push({ id: 't' + s, sequence: s });
    } else if (u.pathname === '/chat/api/view') {
      const seq = Number(u.searchParams.get('turn').slice(1));
      const after = Number(u.searchParams.get('after') || 0);
      const events = after >= 1 ? [] : [{ sequence: 1, kind: 'assistant', message_id: 'm' + seq, text: 'reply ' + seq, at: '2026-12-02T10:00:00Z' }];
      body = { events, html: {}, more: false, sealed: true, event_count: 1, reference: { id: 't' + seq, sequence: seq } };
    } else if (u.pathname === '/chat/api/status') {
      body = { state: 'ready' };
    } else {
      body = {};
    }
    return { ok: true, status: 200, json: async () => body, text: async () => '' };
  };
}

function storage(seed) {
  const m = new Map(Object.entries(seed || {}));
  return { getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), map: m };
}

const settle = async () => { for (let i = 0; i < 20; i++) await new Promise(setImmediate); };

async function boot({ latest, saved, search = '', pointer }) {
  const conv = { latest };
  const ids = ['moe-form', 'moe-message', 'moe-column', 'moe-turns', 'moe-earlier', 'moe-new', 'moe-empty', 'moe-live',
    'moe-model', 'moe-primary', 'moe-error', 'moe-pending', 'moe-pending-text', 'moe-discard-retry', 'moe-skeleton'];
  const byID = {};
  const pane = new Pane(); pane.root = true; byID['moe-timeline'] = pane;
  for (const id of ids) { byID[id] = id === 'moe-message' ? composer(pane) : new Node('div'); byID[id].root = true; byID[id].value = ''; }
  byID['moe-new'].hidden = true;
  // The turns container lives inside the timeline, as in moe.html.
  byID['moe-turns'].root = false; pane.appendChild(byID['moe-turns']);
  const doc = new Node('#document');
  Object.assign(doc, {
    // A Document is not an Element: it has no matches().
    hidden: false, activeElement: null, documentElement: new Node('html'), matches: undefined,
    getElementById: id => byID[id] || null,
    querySelector: () => null,
    createElement: tag => new Node(tag),
    createTextNode: s => text(s),
  });
  const focusCalls = [];
  byID['moe-message'].focus = opts => focusCalls.push(opts);
  const session = storage(saved ? { [positionKey]: JSON.stringify(saved) } : {});
  const ctx = {
    document: doc, sessionStorage: session, localStorage: storage(),
    fetch: server(conv), location: { search, href: '/chat' + search },
    crypto: { getRandomValues: a => a }, navigator: {}, innerHeight: 800,
    setTimeout, clearTimeout, setInterval: () => 0, AbortController, URL, URLSearchParams, TextEncoder,
    getSelection: () => ({ isCollapsed: true }), addEventListener() {}, confirm: () => false,
  };
  if (pointer) ctx.matchMedia = query => ({ matches: pointer === 'fine' && query === '(hover: hover) and (pointer: fine)' });
  ctx.globalThis = ctx;
  vm.createContext(ctx);
  vm.runInContext(copySource, ctx);
  vm.runInContext(source, ctx);
  await settle();
  const turnIDs = () => byID['moe-turns'].children.map(n => n.dataset.turn);
  return {
    pane, session, conv, turnIDs, focusCalls,
    newer: byID['moe-new'],
    // Typing: the draft becomes `value` and the box sees an input event.
    type(value) { byID['moe-message'].value = value; byID['moe-message'].dispatch('input'); },
    scrollTo(top) { pane.scrollTop = top; pane.dispatch('scroll'); },
    bottom() { pane.scrollTop = pane.scrollHeight; pane.dispatch('scroll'); },
    async arrive() { conv.latest++; doc.dispatch('moe:chat'); await settle(); },
  };
}

test('at the bottom in latest mode, no reading position is saved', async () => {
  const chat = await boot({ latest: 8 });
  assert.deepEqual(chat.turnIDs().slice(-1), ['t8']);
  chat.bottom();
  assert.equal(chat.session.getItem(positionKey), null, 'at the bottom of the latest, the saved position must be cleared, not written');
});

test('scrolled up, the position is saved and new content shows the arrow', async () => {
  const chat = await boot({ latest: 8 });
  chat.scrollTo(0);
  const saved = JSON.parse(chat.session.getItem(positionKey));
  assert.equal(saved.turn_id, 't1');
  await chat.arrive();
  assert.equal(chat.newer.hidden, false, 'reading above the latest, new content shows the arrow');
  // Scrolling back down to the bottom in latest mode clears it again.
  chat.bottom();
  assert.equal(chat.newer.hidden, true);
  assert.equal(chat.session.getItem(positionKey), null);
});

test('a restored view scrolled to the bottom of the latest turn goes back to following', async () => {
  const chat = await boot({ latest: 3, saved: { turn_id: 't3', sequence: 3, event: 1, offset: 0 } });
  assert.deepEqual(chat.turnIDs(), ['t1', 't2', 't3']);
  chat.bottom();
  assert.equal(chat.session.getItem(positionKey), null, 'caught up: nothing left to restore');
  await chat.arrive();
  assert.deepEqual(chat.turnIDs(), ['t1', 't2', 't3', 't4'], 'following: the new turn is appended');
  assert.equal(chat.newer.hidden, true, 'following: no arrow to click');
});

test('a restored view whose newest loaded turn is not the latest stays reading', async () => {
  const chat = await boot({ latest: 3, saved: { turn_id: 't2', sequence: 2, event: 1, offset: 0 } });
  assert.deepEqual(chat.turnIDs(), ['t1', 't2']);
  chat.bottom();
  assert.notEqual(chat.session.getItem(positionKey), null, 'still reading something older than the latest');
  assert.equal(chat.newer.hidden, false, 'the arrow offers the newer turn');
  await chat.arrive();
  assert.deepEqual(chat.turnIDs(), ['t1', 't2'], 'reading mode does not append');
});

test('a ?turn= link opens pinned and stays pinned at the bottom', async () => {
  const chat = await boot({ latest: 3, search: '?turn=t3' });
  assert.deepEqual(chat.turnIDs(), ['t3']);
  chat.bottom();
  await chat.arrive();
  assert.deepEqual(chat.turnIDs(), ['t3'], 'a pinned exchange does not start following on its own');
  assert.equal(chat.newer.hidden, false);
});

test('a fine pointer focuses the message box on load without scrolling', async () => {
  const chat = await boot({ latest: 3, pointer: 'fine' });
  // The call's options come from the script's realm; compare by value.
  assert.equal(JSON.stringify(chat.focusCalls), '[{"preventScroll":true}]');
});

test('a coarse pointer leaves the message box unfocused, so no keyboard rises', async () => {
  const chat = await boot({ latest: 3, pointer: 'coarse' });
  assert.deepEqual(chat.focusCalls, []);
});

const lines = n => Array.from({ length: n }, (_, i) => 'line ' + i).join('\n');
const maxTop = pane => pane.scrollHeight - pane.clientHeight;

test('following, a draft that grows keeps the conversation at the bottom', async () => {
  const chat = await boot({ latest: 8 });
  chat.bottom();
  chat.type(lines(5));
  assert.equal(chat.pane.clientHeight, paneHeight - 4 * row, 'the stub gave the composer its four extra rows');
  assert.equal(chat.pane.scrollTop, maxTop(chat.pane), 'a growing draft must not slide the last line under the composer');
  chat.pane.dispatch('scroll');
  assert.equal(chat.session.getItem(positionKey), null, 'still following: no reading position saved');
});

test('following, a keystroke in a multi-line draft leaves the view at the bottom', async () => {
  const chat = await boot({ latest: 8 });
  chat.bottom();
  chat.type(lines(5));
  chat.bottom();
  // The collapse to one row inside the autosize clamps scrollTop to the
  // taller pane's maximum; the view must come back before the scroll event.
  chat.type(lines(5) + 'x');
  assert.equal(chat.pane.scrollTop, maxTop(chat.pane), 'the keystroke shifted the conversation');
  chat.pane.dispatch('scroll');
  assert.equal(chat.session.getItem(positionKey), null, 'the shift dropped the view out of following');
});

test('reading, a keystroke in a multi-line draft keeps the reading position', async () => {
  const chat = await boot({ latest: 8 });
  chat.scrollTo(0);
  chat.type(lines(5));
  // 46px above the bottom: reading, but close enough that the collapse
  // clamps scrollTop.
  const top = maxTop(chat.pane) - 46;
  chat.scrollTo(top);
  assert.notEqual(chat.session.getItem(positionKey), null, 'reading');
  chat.type(lines(5) + 'x');
  assert.equal(chat.pane.scrollTop, top);
});

test('reading, a shrinking draft does not show the newer arrow', async () => {
  // Four entries: taller than the pane beside a ten-row draft, shorter
  // than the pane beside a one-row one.
  const chat = await boot({ latest: 4 });
  chat.type(lines(10));
  chat.scrollTo(0);
  assert.equal(chat.newer.hidden, true);
  chat.type('');
  assert.equal(chat.pane.clientHeight, paneHeight);
  assert.equal(chat.newer.hidden, true, 'the pane grew, but nothing newer arrived');
});
