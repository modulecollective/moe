const test = require('node:test');
const assert = require('node:assert/strict');
const { install, landKey, foldKey } = require('../static/docket.js');
const { busy } = require('../static/live.js');

// A small element tree with enough of the DOM for docket.js's Backlog
// gestures: closest, querySelector(All) over simple selectors (tag, #id,
// .class, [attr], [attr="v"], :not(.class), :not([attr="v"]), descendant and child
// combinators, comma lists), dataset from data-* attributes, get and set
// attributes (hidden reflects its attribute), parentElement, after(),
// isConnected, focus and scrollIntoView (recorded in scrolled). Boxes are
// given per element as {top, height}.
// Form fields follow the HTML default rules live.js's edited() reads: an
// input's defaultValue is its value attribute; an option's defaultSelected
// is its selected attribute, and a select with none marked selects its
// first option (selected true, defaultSelected false). reset() returns
// both to those defaults.

function parseCompound(s) {
  const c = { tag: null, id: null, cls: [], attrs: [], not: [] };
  const m = /^[a-z]+/.exec(s);
  if (m) { c.tag = m[0]; s = s.slice(m[0].length); }
  while (s) {
    let r;
    if ((r = /^#([\w-]+)/.exec(s))) c.id = r[1];
    else if ((r = /^\.([\w-]+)/.exec(s))) c.cls.push(r[1]);
    else if ((r = /^\[([\w-]+)(?:="([^"]*)")?\]/.exec(s))) c.attrs.push([r[1], r[2]]);
    else if ((r = /^:not\(\.([\w-]+)\)/.exec(s))) c.not.push(['class', r[1]]);
    else if ((r = /^:not\(\[([\w-]+)="([^"]*)"\]\)/.exec(s))) c.not.push(['attr', r[1], r[2]]);
    else throw new Error('selector not supported: ' + s);
    s = s.slice(r[0].length);
  }
  return c;
}

function parseComplex(sel) {
  const parts = sel.trim().replace(/\s*>\s*/g, ' > ').split(/\s+/);
  const steps = [];
  let comb = ' ';
  for (const p of parts) {
    if (p === '>') { comb = '>'; continue; }
    steps.push({ comb, c: parseCompound(p) });
    comb = ' ';
  }
  return steps;
}

function matchCompound(el, c) {
  if (!el || !el.tag) return false;
  if (c.tag && el.tag !== c.tag) return false;
  if (c.id && el.attrs.id !== c.id) return false;
  if (c.cls.some(k => !el.classList.contains(k))) return false;
  if (c.not.some(([t, k, v]) => (t === 'class' ? el.classList.contains(k) : el.attrs[k] === v))) return false;
  return c.attrs.every(([k, v]) => k in el.attrs && (v === undefined || el.attrs[k] === v));
}

function matchSteps(el, steps, i) {
  if (!matchCompound(el, steps[i].c)) return false;
  if (i === 0) return true;
  if (steps[i].comb === '>') return matchSteps(el.parent, steps, i - 1);
  for (let a = el.parent; a; a = a.parent) if (matchSteps(a, steps, i - 1)) return true;
  return false;
}

const matches = (el, sel) => sel.split(',').some(s => { const st = parseComplex(s); return matchSteps(el, st, st.length - 1); });

function el(tag, attrs = {}, ...children) {
  const classes = new Set((attrs.class || '').split(/\s+/).filter(Boolean));
  const e = {
    tag, attrs: { ...attrs }, children: [], parent: null, value: attrs.value || '', defaultValue: attrs.value || '', box: attrs.box,
    open: false, textContent: '',
    get hidden() { return 'hidden' in this.attrs; },
    set hidden(v) { if (v) this.attrs.hidden = ''; else delete this.attrs.hidden; },
    get parentElement() { return this.parent && this.parent.tag ? this.parent : null; },
    getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; },
    setAttribute(k, v) { this.attrs[k] = String(v); },
    scrollIntoView() { scrolled.push(this); },
    type: attrs.type, defaultSelected: 'selected' in attrs, selected: 'selected' in attrs,
    get tagName() { return this.tag.toUpperCase(); },
    get options() { return this.querySelectorAll('option'); },
    contains(n) { for (let a = n; a; a = a.parent) if (a === this) return true; return false; },
    classList: {
      add: (...cs) => cs.forEach(c => classes.add(c)),
      remove: (...cs) => cs.forEach(c => classes.delete(c)),
      contains: c => classes.has(c),
    },
    get dataset() {
      const d = {};
      for (const [k, v] of Object.entries(this.attrs)) {
        if (k.startsWith('data-')) d[k.slice(5).replace(/-(\w)/g, (_, x) => x.toUpperCase())] = v;
      }
      return d;
    },
    get id() { return this.attrs.id || ''; },
    get isConnected() { let a = this; while (a.parent) a = a.parent; return a.tag === 'html'; },
    closest(sel) { for (let a = this; a && a.tag; a = a.parent) if (matches(a, sel)) return a; return null; },
    querySelectorAll(sel) {
      const out = [];
      const walk = n => n.children.forEach(c => { if (matches(c, sel)) out.push(c); walk(c); });
      walk(this);
      return out;
    },
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; },
    getBoundingClientRect() { return this.box || { top: 0, height: 0 }; },
    after(n) { detach(n); const i = this.parent.children.indexOf(this); this.parent.children.splice(i + 1, 0, n); n.parent = this.parent; },
    focus() { doc.activeElement = this; },
    select() {},
    reset() {
      this.querySelectorAll('input').forEach(i => { i.value = i.defaultValue; });
      this.querySelectorAll('select').forEach(settle);
    },
    submit() { submitted.push(Object.fromEntries(this.querySelectorAll('input').map(i => [i.attrs.name, i.value]))); },
  };
  children.forEach(c => { c.parent = e; e.children.push(c); });
  if (tag === 'select') settle(e);
  return e;
}

// settle is a select's selectedness at rest: the option marked selected,
// else the first.
function settle(select) {
  const opts = select.options;
  opts.forEach(o => { o.selected = o.defaultSelected; });
  if (opts.length && !opts.some(o => o.selected)) opts[0].selected = true;
}
// choose picks option i, as the operator does.
function choose(select, i) { select.options.forEach((o, j) => { o.selected = j === i; }); }

function byId(root, id) {
  for (const c of root.children) {
    if (c.attrs.id === id) return c;
    const hit = byId(c, id);
    if (hit) return hit;
  }
  return null;
}

function detach(n) {
  if (n.parent) n.parent.children.splice(n.parent.children.indexOf(n), 1);
  n.parent = null;
}

let doc, submitted, scrolled;

// same asserts identity with a boolean. Never hand a stub element to
// assert as actual or expected: a failing assertion renders it to depth
// 1000 through its parent and children cycle and its getters, which takes
// the whole heap (the process, and an uncapped host, run out of memory).
const same = (a, b, msg) => assert.ok(a === b, msg || 'not the same element');
const none = (list, msg) => assert.ok(list.length === 0, msg || list.length + ' marked, want none');

const hidden = (name, value = '') => el('input', { name, type: 'hidden', value });
// #backlog-op as rendered: the gesture fields, then the revisions #backlog
// was rendered with.
const opForm = () => el('form', { id: 'backlog-op' }, ...['action', 'ref', 'group', 'to_group', 'before', 'members'].map(n => hidden(n)),
  hidden('layout', 'L'), hidden('docket', 'dk-backlog'), hidden('ungrouped', 'U'));
const revs = { layout: 'L', docket: 'dk-backlog', ungrouped: 'U' };
// A run card as partials.html renders it: the linked slug, Copy and ⋯ in
// the head, then the status line.
const cardBody = name => el('div', { class: 'run-card-main' }, el('div', { class: 'run-card-head' },
  el('span', { class: 'run-card-name' }, el('a', { class: 'slug', href: '/run/' + name }),
    el('span', { class: 'run-card-acts' }, el('button', { class: 'icon-btn', 'data-copy': name }),
      el('button', { class: 'icon-btn', type: 'button', 'data-run-menu': '', 'aria-expanded': 'false' })))),
  el('p', { class: 'run-card-line' }));
const blRow = (ref, top) => el('li', { class: 'run-card bl-row', id: 'blr-' + ref, draggable: 'true', 'data-bl-ref': ref, 'data-docket-add': ref, box: { top, height: 40 } }, cardBody(ref));
const list = (g, rows) => el('ul', { class: 'run-cards bl-rows', 'data-bl-to-group': g, box: rows.length ? undefined : { top: 0, height: 0 } }, ...rows);
// opts renders a destination select as dash.html does: the first option
// marked selected.
const opts = n => Array.from({ length: n }, (_, i) => el('option', i === 0 ? { selected: '' } : {}));
// A list's header button, controlling the body id-b.
const fold = id => el('button', { class: 'bl-fold', type: 'button', 'data-bl-toggle': '', 'aria-controls': id + '-b', 'aria-expanded': 'true' });
const nameForm = () => el('form', { class: 'bl-form' }, el('input', { name: 'name' }), el('input', { name: 'note' }), el('button', { type: 'submit' }), el('button', { type: 'button', 'data-bl-cancel': '' }));
const editForm = (name, note, draft) => el('form', { class: 'bl-form bl-edit', 'data-name': name, 'data-note': note, ...(draft ? {} : { hidden: '' }) },
  el('input', { name: 'name', value: draft ? draft.name : name }), el('input', { name: 'note', value: draft ? draft.note : note }), el('button', { type: 'submit' }), el('button', { type: 'button', 'data-bl-cancel': '' }));
// A group's header: the grip, the fold button, then the ⋯ menu (Edit
// group, Remove group) holding the Edit form.
const head = (id, name, note, draft) => el('div', { class: 'bl-head' }, el('span', { class: 'bl-grip', draggable: 'true' }), fold(id),
  el('details', { class: 'bl-menu', id: id + '-m' }, el('summary', { class: 'icon-btn' }),
    el('div', { class: 'bl-pop' }, el('div', { class: 'bl-acts', ...(draft ? { hidden: '' } : {}) }, el('button', { type: 'button', 'data-bl-edit': '' }), el('form', {}, el('button', { type: 'submit' }))),
      editForm(name, note, draft))));
const body = (id, ...kids) => el('div', { class: 'bl-body', id: id + '-b' }, ...kids);
const group = (id, name, members, top, height, rows, opt = {}) => el('div', { class: 'bl-group', id, 'data-bl-fold': '', 'data-bl-group': name, ...(members ? { 'data-bl-members': members } : {}), box: { top, height } },
  head(id, name, opt.note || '', opt.draft), body(id, ...(opt.note ? [el('p', { class: 'bl-note' })] : []), list(name, rows)));
const runMenu = () => el('div', { class: 'bl-pop run-menu', 'data-run-menu-panel': '', hidden: '' },
  el('button', { type: 'button', 'data-bl-move': '' }), el('button', { type: 'button', 'data-bl-add': '' }));

// The Board: the Docket with a running run off it (moe/run) and entries x
// (returnable) and y, and the Backlog with Ungrouped (run u, or empty and
// so not rendered under opt.ungEmpty), group Release (note, runs r1 r2),
// group Web (run w), group Later (empty, no members), the Move form and
// the run menu. opt.win is the window (location, sessionStorage,
// localStorage); opt.draft is a returned edit of Release; opt.noEntries
// empties the Docket.
function board(opt = {}) {
  submitted = [];
  scrolled = [];
  const listeners = {};
  const html = el('html', {}, el('body', {}, docketSection(opt), backlogSection(opt), el('nav', {}, el('a', { class: 'out', href: '/x' }), el('button', { class: 'elsewhere' }))));
  doc = {
    activeElement: null, body: { tag: 'body-stub' },
    addEventListener: (type, fn) => { (listeners[type] ||= []).push(fn); },
    getElementById: id => byId(html, id),
    querySelector: sel => html.querySelector(sel),
    querySelectorAll: sel => html.querySelectorAll(sel),
  };
  install(doc, opt.win);
  const fire = (type, target, extra = {}) => {
    const ev = { type, target, preventDefault() { ev.prevented = true; }, ...extra };
    (listeners[type] || []).forEach(fn => fn(ev));
    return ev;
  };
  const q = sel => html.querySelector(sel);
  const swap = (id, make) => {
    const old = q('#' + id);
    const fresh = make(opt);
    old.after(fresh);
    detach(old);
    return fresh;
  };
  return { html, q, fire, swapBacklog: () => swap('backlog', backlogSection), swapDocket: () => swap('docket', docketSection) };
}

function docketSection(opt) {
  const entries = opt.noEntries ? [] : [
    el('li', { class: 'run-card docket-row', draggable: 'true', 'data-ref': 'moe/x', 'data-returnable': '', box: { top: 0, height: 20 } }, cardBody('moe/x')),
    el('li', { class: 'run-card docket-row', draggable: 'true', 'data-ref': 'moe/y', box: { top: 20, height: 20 } }, cardBody('moe/y')),
  ];
  const others = el('ul', { class: 'run-cards docket-others' }, el('li', { class: 'run-card docket-other', draggable: 'true', 'data-docket-add': 'moe/run', box: { top: -20, height: 20 } }, cardBody('moe/run')));
  return el('section', { id: 'docket', box: { top: -40, height: 100 } }, others, el('ol', { class: 'run-cards docket-rows' }, ...entries),
    el('form', { id: 'docket-move' }, hidden('hash', 'dk-docket'), hidden('action'), hidden('ref'), hidden('before')), runMenu());
}

function backlogSection(opt) {
  const sectionHead = el('div', { class: 'section-head' }, el('span', { class: 'bl-ung-drop', 'data-bl-drop': '', hidden: '' }),
    el('details', { class: 'bl-new', id: 'bl-new' }, el('summary', {}), el('div', { class: 'bl-pop' }, nameForm())));
  const ung = opt.ungEmpty ? [] : [el('div', { class: 'bl-group bl-ung', id: 'bl-ung', 'data-bl-fold': '' },
    el('div', { class: 'bl-head' }, fold('bl-ung')), body('bl-ung', list('', [blRow('moe/u', 100)])))];
  const release = group('blh-release', 'Release', 'mr', 160, 160, [blRow('moe/r1', 220), blRow('moe/r2', 260)], { note: 'Ship it.', draft: opt.draft });
  const web = group('blh-web', 'Web', 'mw', 320, 60, [blRow('moe/w', 340)]);
  const later = group('blh-later', 'Later', '', 400, 40, []);
  // The Move form: one destination per list (Ungrouped, Release, Web,
  // Later), the first marked selected.
  const pick = el('form', { id: 'bl-pick', class: 'bl-pop bl-form', hidden: '' },
    el('input', { name: 'ref', type: 'hidden', value: '' }), el('span', { 'data-bl-pick-ref': '' }), el('select', { name: 'dest' }, ...opts(4)),
    el('button', { type: 'submit' }), el('button', { type: 'button', 'data-bl-cancel': '' }));
  return el('section', { id: 'backlog' }, sectionHead, ...ung, release, web, later, opForm(), pick, runMenu());
}

const row = (b, ref) => b.q(`.run-card[data-bl-ref="${ref}"]`);
const entry = (b, ref) => b.q(`.docket-row[data-ref="${ref}"]`);
const marked = b => b.html.querySelectorAll('.drop-before, .drop-after, .drop-target');
const menuBtn = card => card.querySelector('[data-run-menu]');
const grip = (b, id) => b.q('#' + id + ' > .bl-head > .bl-grip');
const headOf = (b, id) => b.q('#' + id + ' > .bl-head');

// ---- drags ----------------------------------------------------------

test('a run dropped between two cards of another group moves there; one post, indicators cleared', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  assert.ok(row(b, 'moe/u').classList.contains('dragging'));
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(over.prevented);
  assert.ok(marked(b).length === 1 && marked(b)[0] === row(b, 'moe/r2'), 'only moe/r2 is marked');
  assert.ok(row(b, 'moe/r2').classList.contains('drop-before'));
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, [{ action: 'move-run', ref: 'moe/u', group: '', to_group: 'Release', before: 'moe/r2', members: '', ...revs }]);
  none(marked(b));
  assert.ok(!row(b, 'moe/u').classList.contains('dragging'));
});

test('below the last card is the end of the list, marked after it', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('dragover', row(b, 'moe/r2'), { clientY: 295 });
  assert.ok(row(b, 'moe/r2').classList.contains('drop-after'));
  b.fire('drop', row(b, 'moe/r2'), { clientY: 295 });
  assert.deepEqual(submitted.map(s => [s.to_group, s.before]), [['Release', '']]);
});

test('a run released in its own place posts nothing and marks nothing', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/r1'), {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 225 });
  assert.ok(over.prevented, 'the Backlog still accepts the pointer');
  none(marked(b));
  b.fire('drop', row(b, 'moe/r1'), { clientY: 255 });
  assert.deepEqual(submitted, []);
});

test('a run dropped on a group header goes to the end of its list; an empty list takes a drop', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/w'), {});
  b.fire('dragover', headOf(b, 'blh-release'), { clientY: 170 });
  assert.ok(b.q('#blh-release').classList.contains('drop-target'));
  assert.equal(marked(b).length, 1);
  b.fire('drop', headOf(b, 'blh-release'), { clientY: 170 });
  b.fire('dragstart', row(b, 'moe/u'), {});
  const empty = b.q('#blh-later .bl-rows');
  b.fire('dragover', empty, { clientY: 430 });
  assert.ok(empty.classList.contains('drop-target'));
  b.fire('drop', empty, { clientY: 430 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.before]), [
    ['move-run', 'moe/w', 'Release', ''],
    ['move-run', 'moe/u', 'Later', ''],
  ]);
});

test('a group drags by its grip among the groups; a no-op posts nothing', () => {
  const b = board();
  b.fire('dragstart', grip(b, 'blh-later'), {});
  b.fire('dragover', b.q('#blh-release'), { clientY: 170 });
  assert.ok(b.q('#blh-release').classList.contains('drop-before'));
  b.fire('drop', b.q('#blh-release'), { clientY: 170 });
  b.fire('dragstart', grip(b, 'blh-later'), {});
  b.fire('drop', headOf(b, 'blh-later'), { clientY: 430 });
  assert.deepEqual(submitted.map(s => [s.action, s.group, s.to_group, s.before]), [['move-heading', 'Later', '', 'Release']]);
});

test('a group\'s header button is not a drag source: only the grip moves the group', () => {
  const b = board();
  b.fire('dragstart', tog(b, 'blh-release'), {});
  assert.ok(!b.q('#blh-release').classList.contains('dragging'));
  b.fire('drop', b.q('#blh-web'), { clientY: 330 });
  assert.deepEqual(submitted, []);
});

test('a group dropped on the Docket adds its shown runs there with their digest', () => {
  const b = board();
  b.fire('dragstart', grip(b, 'blh-release'), { dataTransfer: { setData() {} } });
  const over = b.fire('dragover', entry(b, 'moe/y'), { clientY: 25 });
  assert.ok(over.prevented);
  assert.ok(entry(b, 'moe/y').classList.contains('drop-before'));
  b.fire('drop', entry(b, 'moe/y'), { clientY: 25 });
  // A group with no runs carries no members and is refused.
  b.fire('dragstart', grip(b, 'blh-later'), {});
  const refused = b.fire('dragover', entry(b, 'moe/y'), { clientY: 25 });
  assert.ok(!refused.prevented);
  b.fire('drop', entry(b, 'moe/y'), { clientY: 25 });
  // The revision is the Docket section's, where the position was read.
  assert.deepEqual(submitted, [{ action: 'docket-group', ref: '', group: 'Release', to_group: '', before: 'moe/y', members: 'mr', ...revs, docket: 'dk-docket' }]);
});

test('only a returnable Docket entry can be dropped into the Backlog', () => {
  const b = board();
  b.fire('dragstart', entry(b, 'moe/x'), {});
  b.fire('drop', row(b, 'moe/r2'), { clientY: 265 });
  b.fire('dragstart', entry(b, 'moe/y'), {});
  const refused = b.fire('dragover', row(b, 'moe/r2'), { clientY: 265 });
  assert.ok(!refused.prevented);
  b.fire('drop', row(b, 'moe/r2'), { clientY: 265 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.before, s.docket]), [['return', 'moe/x', 'Release', 'moe/r2', 'dk-docket']]);
});

test('a drag that starts on a card\'s link, button or form moves nothing; on the card itself it drags', () => {
  const b = board();
  const card = row(b, 'moe/u');
  for (const [what, target, prevent] of [['link', card.querySelector('a.slug'), false], ['copy', card.querySelector('[data-copy]'), true], ['menu', menuBtn(card), true]]) {
    b.fire('pointerdown', target, {});
    // The browser starts the card's drag (or the link's own) from there.
    const start = b.fire('dragstart', what === 'link' ? target : card, {});
    assert.equal(!!start.prevented, prevent, what);
    assert.ok(!card.classList.contains('dragging'), what + ' does not drag the card');
    const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
    assert.ok(!over.prevented, what + ': nothing is dragging');
    b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  }
  assert.deepEqual(submitted, []);
  b.fire('pointerdown', card.querySelector('.run-card-line'), {});
  b.fire('dragstart', card, {});
  assert.ok(card.classList.contains('dragging'));
});

test('a link drag or a lost dragend never replays the previous gesture', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  // No dragend arrives; the next drag starts on a link outside any source.
  b.fire('dragstart', b.q('a.out'), {});
  assert.ok(!row(b, 'moe/u').classList.contains('dragging'));
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(!over.prevented);
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, []);
});

test('a live swap that replaced a section ends the drag; a fresh drag then works', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.swapBacklog();
  // The drop lands before the swap notice: the stale gesture still posts nothing.
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, []);
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.swapDocket();
  b.fire('moe:swapped', b.q('#docket'), {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(!over.prevented, 'the swap ended the drag');
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.before]), [['move-run', 'moe/u', 'moe/r2']]);
});

test('with Ungrouped empty, a run drag shows the header Ungrouped target in place of New group', () => {
  const b = board({ ungEmpty: true });
  const target = b.q('[data-bl-drop]');
  const add = b.q('#bl-new');
  b.fire('dragstart', row(b, 'moe/r1'), {});
  assert.equal(target.hidden, false);
  assert.equal(add.hidden, true);
  const over = b.fire('dragover', target, { clientY: 0 });
  assert.ok(over.prevented);
  assert.ok(target.classList.contains('drop-target'));
  b.fire('drop', target, { clientY: 0 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.before]), [['move-run', 'moe/r1', '', '']]);
  assert.equal(target.hidden, true, 'the drop clears it');
  assert.equal(add.hidden, false);
  // A cancelled drag clears it too, and a returnable entry shows it.
  b.fire('dragstart', entry(b, 'moe/x'), {});
  assert.equal(target.hidden, false);
  b.fire('dragend', entry(b, 'moe/x'), {});
  assert.equal(target.hidden, true);
  // A run that is not in the Backlog, a ranked entry that cannot return
  // and a group do not show it.
  for (const src of [b.q('.docket-other'), entry(b, 'moe/y'), grip(b, 'blh-web')]) {
    b.fire('dragstart', src, {});
    assert.equal(target.hidden, true);
    b.fire('dragend', src, {});
  }
});

test('with Ungrouped shown, the header target stays hidden: Ungrouped is the target', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/r1'), {});
  assert.equal(b.q('[data-bl-drop]').hidden, true);
  assert.equal(b.q('#bl-new').hidden, false);
});

test('a running card dragged over the Backlog is refused there and still lands on the Docket', () => {
  const b = board();
  const running = b.q('.docket-other');
  b.fire('dragstart', running, {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(!over.prevented);
  none(marked(b));
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, []);
  // Over the unranked cards, itself included, it adds nothing.
  const self = b.fire('dragover', running, { clientY: -10 });
  assert.ok(!self.prevented);
  b.fire('drop', running, { clientY: -10 });
  b.fire('drop', entry(b, 'moe/y'), { clientY: 25 });
  assert.deepEqual(submitted, [{ hash: 'dk-docket', action: 'add', ref: 'moe/run', before: 'moe/y' }]);
});

test('a Backlog run dropped on the Docket is added where it lands; an empty Docket takes it first', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('dragover', entry(b, 'moe/x'), { clientY: 5 });
  assert.ok(entry(b, 'moe/x').classList.contains('drop-before'));
  b.fire('drop', entry(b, 'moe/x'), { clientY: 5 });
  assert.deepEqual(submitted, [{ hash: 'dk-docket', action: 'add', ref: 'moe/u', before: 'moe/x' }]);
  const e = board({ noEntries: true });
  e.fire('dragstart', row(e, 'moe/u'), {});
  const over = e.fire('dragover', e.q('#docket'), { clientY: 30 });
  assert.ok(over.prevented);
  assert.ok(e.q('#docket').classList.contains('drop-target'));
  e.fire('drop', e.q('#docket'), { clientY: 30 });
  assert.deepEqual(submitted, [{ hash: 'dk-docket', action: 'add', ref: 'moe/u', before: '' }]);
  assert.ok(!e.q('#docket').classList.contains('drop-target'));
});

test('a ranked entry moves within the Docket only when the order changes', () => {
  const b = board();
  b.fire('dragstart', entry(b, 'moe/x'), {});
  const own = b.fire('dragover', entry(b, 'moe/x'), { clientY: 5 });
  assert.ok(own.prevented);
  none(marked(b));
  b.fire('drop', entry(b, 'moe/x'), { clientY: 5 });
  b.fire('dragstart', entry(b, 'moe/x'), {});
  b.fire('dragover', entry(b, 'moe/y'), { clientY: 35 });
  assert.ok(entry(b, 'moe/y').classList.contains('drop-after'));
  b.fire('drop', entry(b, 'moe/y'), { clientY: 35 });
  assert.deepEqual(submitted, [{ hash: 'dk-docket', action: 'move', ref: 'moe/x', before: '' }]);
});

// ---- panels ---------------------------------------------------------

const panelOf = (b, sec) => b.q('#' + sec + ' [data-run-menu-panel]');

test('a card\'s ⋯ opens the run menu with its actions and focuses the first; a second press closes it', () => {
  const b = board();
  const btn = menuBtn(row(b, 'moe/r2'));
  b.fire('click', btn, {});
  const panel = panelOf(b, 'backlog');
  assert.equal(panel.hidden, false);
  assert.equal(btn.getAttribute('aria-expanded'), 'true');
  assert.equal(panel.querySelector('[data-bl-move]').hidden, false);
  assert.equal(panel.querySelector('[data-bl-add]').hidden, false);
  same(doc.activeElement, panel.querySelector('[data-bl-move]'), 'focus on Move to…');
  b.fire('click', btn, {});
  assert.equal(panel.hidden, true);
  assert.equal(btn.getAttribute('aria-expanded'), 'false');
  same(doc.activeElement, btn, 'focus back on ⋯');
  // A running card off the Docket offers Add to Docket alone.
  const other = menuBtn(b.q('.docket-other'));
  b.fire('click', other, {});
  const dp = panelOf(b, 'docket');
  assert.equal(dp.hidden, false);
  assert.equal(dp.querySelector('[data-bl-move]').hidden, true);
  same(doc.activeElement, dp.querySelector('[data-bl-add]'));
  assert.deepEqual(submitted, []);
});

test('Escape closes a panel and returns focus; an outside click closes it, leaves focus, and still acts', () => {
  const b = board();
  const btn = menuBtn(row(b, 'moe/r1'));
  b.fire('click', btn, {});
  const esc = b.fire('keydown', doc.activeElement, { key: 'Escape' });
  assert.ok(esc.prevented);
  assert.equal(panelOf(b, 'backlog').hidden, true);
  same(doc.activeElement, btn);
  b.fire('click', btn, {});
  doc.activeElement = b.q('button.elsewhere');
  b.fire('click', b.q('button.elsewhere'), {});
  assert.equal(panelOf(b, 'backlog').hidden, true);
  same(doc.activeElement, b.q('button.elsewhere'), 'focus stays where the click put it');
  // A click on another trigger opens that one: one panel at a time.
  b.fire('click', btn, {});
  const summary = b.q('#blh-web-m > summary');
  b.fire('click', summary, {});
  assert.equal(panelOf(b, 'backlog').hidden, true);
  assert.equal(b.q('#blh-web-m').open, true);
  b.fire('click', menuBtn(row(b, 'moe/u')), {});
  assert.equal(b.q('#blh-web-m').open, false);
  assert.equal(panelOf(b, 'backlog').hidden, false);
  assert.deepEqual(submitted, []);
});

test('Move to… replaces the menu with the Move form; Cancel and Escape close it and return focus to ⋯', () => {
  const b = board();
  const btn = menuBtn(row(b, 'moe/r2'));
  b.fire('click', btn, {});
  b.fire('click', panelOf(b, 'backlog').querySelector('[data-bl-move]'), {});
  const pick = b.q('#bl-pick');
  assert.equal(pick.hidden, false);
  assert.equal(panelOf(b, 'backlog').hidden, true, 'the form replaces the menu');
  assert.equal(pick.querySelector('input[name="ref"]').value, 'moe/r2');
  assert.equal(pick.querySelector('[data-bl-pick-ref]').textContent, ' moe/r2');
  same(doc.activeElement, pick.querySelector('select'), 'focus on the destination');
  choose(pick.querySelector('select'), 2);
  b.fire('click', pick.querySelector('[data-bl-cancel]'), {});
  assert.equal(pick.hidden, true);
  assert.ok(pick.querySelector('select').options[0].selected, 'Cancel resets the choice');
  same(doc.activeElement, btn);
  b.fire('click', btn, {});
  b.fire('click', panelOf(b, 'backlog').querySelector('[data-bl-move]'), {});
  b.fire('keydown', pick.querySelector('select'), { key: 'Escape' });
  assert.equal(pick.hidden, true);
  same(doc.activeElement, btn);
  assert.deepEqual(submitted, []);
});

test('the Move form posts for the card it opened on, and is refused once a swap replaced a section', () => {
  const store = session();
  const b = board({ win: { sessionStorage: store, location: { pathname: '/', search: '', hash: '' } } });
  b.fire('click', menuBtn(row(b, 'moe/w')), {});
  b.fire('click', panelOf(b, 'backlog').querySelector('[data-bl-move]'), {});
  const sent = b.fire('submit', b.q('#bl-pick'), {});
  assert.ok(!sent.prevented);
  assert.deepEqual(JSON.parse(store.getItem(landKey)), { ref: 'moe/w', to: 'backlog' });
  const c = board();
  c.fire('click', menuBtn(row(c, 'moe/w')), {});
  c.fire('click', panelOf(c, 'backlog').querySelector('[data-bl-move]'), {});
  const pickRef = c.q('#bl-pick input[name="ref"]');
  c.swapDocket();
  const stale = c.fire('submit', c.q('#bl-pick'), {});
  assert.ok(stale.prevented, 'a replaced Docket invalidates the move');
  assert.equal(pickRef.value, '', 'the close path reset the form');
});

test('Add to Docket posts the same add a drop does, appended, and nothing once a section was replaced', () => {
  const store = session();
  const b = board({ win: { sessionStorage: store, location: { pathname: '/', search: '', hash: '' } } });
  b.fire('click', menuBtn(row(b, 'moe/r1')), {});
  b.fire('click', panelOf(b, 'backlog').querySelector('[data-bl-add]'), {});
  assert.deepEqual(submitted, [{ hash: 'dk-docket', action: 'add', ref: 'moe/r1', before: '' }]);
  assert.deepEqual(JSON.parse(store.getItem(landKey)), { ref: 'moe/r1', to: 'docket' });
  assert.equal(panelOf(b, 'backlog').hidden, true);
  const c = board();
  c.fire('click', menuBtn(c.q('.docket-other')), {});
  const add = panelOf(c, 'docket').querySelector('[data-bl-add]');
  c.swapBacklog();
  c.fire('click', add, {});
  assert.deepEqual(submitted, []);
});

test('a card that can neither move nor add opens no menu', () => {
  const b = board();
  const r = row(b, 'moe/u');
  delete r.attrs['data-docket-add'];
  detach(b.q('#bl-pick'));
  b.fire('click', menuBtn(r), {});
  assert.equal(panelOf(b, 'backlog').hidden, true);
  same(doc.activeElement, null);
});

test('a group\'s ⋯ opens its menu; Edit group replaces it with the form; Cancel restores and returns focus', () => {
  const b = board();
  const menu = b.q('#blh-release-m');
  const summary = menu.querySelector('summary');
  const click = b.fire('click', summary, {});
  assert.ok(click.prevented, 'the script owns the details toggle');
  assert.equal(menu.open, true);
  same(doc.activeElement, menu.querySelector('[data-bl-edit]'), 'focus on the first item');
  b.fire('click', menu.querySelector('[data-bl-edit]'), {});
  const form = menu.querySelector('.bl-edit');
  assert.equal(form.hidden, false);
  assert.equal(menu.querySelector('.bl-acts').hidden, true, 'the form replaces the actions');
  const name = form.querySelector('input[name="name"]');
  same(doc.activeElement, name);
  name.value = 'Release prep';
  form.querySelector('input[name="note"]').value = 'changed';
  b.fire('click', form.querySelector('[data-bl-cancel]'), {});
  assert.equal(menu.open, false);
  assert.equal(form.hidden, true);
  assert.equal(menu.querySelector('.bl-acts').hidden, false);
  assert.equal(name.value, 'Release');
  assert.equal(form.querySelector('input[name="note"]').value, 'Ship it.');
  same(doc.activeElement, summary);
  // Escape from the form does the same.
  b.fire('click', summary, {});
  b.fire('click', menu.querySelector('[data-bl-edit]'), {});
  name.value = 'x';
  b.fire('keydown', name, { key: 'Escape' });
  assert.equal(menu.open, false);
  assert.equal(name.value, 'Release');
  same(doc.activeElement, summary);
  assert.deepEqual(submitted, []);
});

// live.js leaves a region holding an edited field alone. These drive its
// busy() over the Backlog with focus elsewhere, as after the operator
// leaves the section: at rest, and after each way out of a control.
const idle = b => { doc.activeElement = doc.body; return busy(b.q('#backlog'), doc, null); };

test('the Backlog at rest reads as untouched, so a live refresh swaps it', () => {
  const b = board();
  assert.equal(idle(b), false);
  // The negative control: a select rendered with no option marked
  // selected reads as edited at rest, which is why dash.html marks one.
  const bare = el('select', {}, el('option', {}), el('option', {}));
  b.q('#backlog').children.push(bare); bare.parent = b.q('#backlog');
  assert.equal(idle(b), true);
});

test('every way out of a panel rests the section again', () => {
  const b = board();
  const select = b.q('#bl-pick select');
  const outs = [
    () => b.fire('click', b.q('#bl-pick [data-bl-cancel]'), {}),
    () => b.fire('keydown', select, { key: 'Escape' }),
    () => b.fire('click', b.q('button.elsewhere'), {}),
    () => b.fire('click', menuBtn(row(b, 'moe/r1')), {}),
  ];
  for (const out of outs) {
    b.fire('click', menuBtn(row(b, 'moe/u')), {});
    b.fire('click', panelOf(b, 'backlog').querySelector('[data-bl-move]'), {});
    choose(select, 2);
    assert.equal(idle(b), true, 'a chosen destination holds the section');
    out();
    assert.equal(idle(b), false);
    b.fire('click', b.q('button.elsewhere'), {});
  }
  // New group, typed into and dismissed by an outside click.
  const add = b.q('#bl-new');
  b.fire('click', add.querySelector('summary'), {});
  assert.equal(add.open, true);
  same(doc.activeElement, add.querySelector('input[name="name"]'));
  add.querySelector('input[name="name"]').value = 'Half';
  b.fire('click', b.q('button.elsewhere'), {});
  assert.equal(add.open, false);
  assert.equal(add.querySelector('input[name="name"]').value, '');
  assert.equal(idle(b), false);
  assert.deepEqual(submitted, []);
});

test('Cancel on a returned draft restores the saved text as the default and drops the draft from the address', () => {
  const history = { state: null, url: null, replaceState(_s, _t, u) { this.url = u; } };
  const win = { location: { pathname: '/', search: '?backlog=stale&edit_group=Release&draft_name=Release+prep&draft_note=typed', hash: '#backlog' }, history };
  const b = board({ draft: { name: 'Release prep', note: 'typed' }, win });
  const form = b.q('#blh-release-m .bl-edit');
  assert.equal(form.hidden, false, 'a returned draft shows its form');
  assert.equal(b.q('#blh-release-m').open, true, 'its menu is open');
  assert.equal(idle(b), false, 'the draft is the rendered default, so the section still refreshes');
  b.fire('click', form.querySelector('[data-bl-cancel]'), {});
  const name = form.querySelector('input[name="name"]');
  assert.equal(name.value, 'Release');
  assert.equal(name.defaultValue, 'Release');
  assert.equal(form.querySelector('input[name="note"]').defaultValue, 'Ship it.');
  assert.equal(b.q('#blh-release-m').open, false);
  assert.equal(idle(b), false);
  assert.equal(history.url, '/?backlog=stale#backlog', 'a later live URL no longer carries the draft');
});

// ---- landing --------------------------------------------------------

// A tab's sessionStorage.
function session() {
  const m = new Map();
  return { getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), size: () => m.size };
}

test('a committed post lands focus on the group menu or the card it changed', () => {
  const at = hash => { board({ win: { location: { pathname: '/', search: '', hash } } }); return doc.activeElement; };
  const heading = at('#blh-web');
  assert.ok(heading && heading.tag === 'summary' && heading.parent.attrs.id === 'blh-web-m');
  const mover = at('#blr-moe/r2');
  assert.ok(mover && 'data-run-menu' in mover.attrs);
  same(at('#backlog'), null, '#backlog focuses nothing');
  same(at('#blh-gone'), null, 'an unknown group focuses nothing');
});

test('a committed drag lands without focus, so the Backlog keeps refreshing; a menu post still takes focus', () => {
  const store = session();
  const win = hash => ({ sessionStorage: store, location: { pathname: '/', search: '', hash } });
  const held = () => busy(doc.getElementById('backlog'), doc, null);
  const drags = [
    ['#blr-moe/u', b => { b.fire('dragstart', row(b, 'moe/u'), {}); b.fire('drop', row(b, 'moe/r1'), { clientY: 250 }); }],
    ['#blr-moe/x', b => { b.fire('dragstart', entry(b, 'moe/x'), {}); b.fire('drop', row(b, 'moe/r2'), { clientY: 265 }); }],
    ['#blh-web', b => { b.fire('dragstart', grip(b, 'blh-web'), {}); b.fire('drop', b.q('#blh-release'), { clientY: 170 }); }],
  ];
  for (const [hash, gesture] of drags) {
    gesture(board({ win: win('#backlog') }));
    assert.equal(submitted.length, 1, hash);
    board({ win: win(hash) });
    same(doc.activeElement, null, 'a drag landing on ' + hash + ' takes no focus');
    assert.equal(held(), false, 'live.js swaps #backlog after the drag landed on ' + hash);
    assert.equal(store.size(), 0, 'the landing spent the marks');
  }
  board({ win: win('#blr-moe/u') });
  assert.ok(doc.activeElement && 'data-run-menu' in doc.activeElement.attrs);
  assert.equal(held(), true);
});

// tintAt loads the Board after a post recorded rec, at the address the
// server returned to, and reports the tinted elements and the timers.
function tintAt(rec, search, hash, opt = {}) {
  const store = session();
  if (rec) store.setItem(landKey, JSON.stringify(rec));
  const timers = [];
  const win = { sessionStorage: store, localStorage: opt.local, location: { pathname: '/', search, hash }, setTimeout: (fn, ms) => timers.push([fn, ms]) };
  const b = board({ win });
  const tinted = b.html.querySelectorAll('.bl-landed');
  return { b, tinted, timers, store };
}

test('a single-run move tints the card where it landed, once, and fades', () => {
  const { b, tinted, timers, store } = tintAt({ ref: 'moe/u', to: 'backlog' }, '', '#blr-moe/u');
  assert.ok(tinted.length === 1 && tinted[0] === row(b, 'moe/u'));
  assert.equal(store.size(), 0, 'the record is spent');
  assert.equal(timers.length, 1);
  assert.ok(timers[0][1] >= 1000);
  timers[0][0]();
  none(b.html.querySelectorAll('.bl-landed'), 'the tint clears');
  // Never replayed: the same address loaded again tints nothing.
  const again = board({ win: { sessionStorage: store, location: { pathname: '/', search: '', hash: '#blr-moe/u' } } });
  none(again.html.querySelectorAll('.bl-landed'));
});

test('a Docket add or move tints the ranked entry; a refused or other landing tints nothing', () => {
  const ok = tintAt({ ref: 'moe/y', to: 'docket' }, '', '#docket');
  assert.ok(ok.tinted.length === 1 && ok.tinted[0] === entry(ok.b, 'moe/y'));
  none(tintAt({ ref: 'moe/y', to: 'docket' }, '?docket=stale', '#docket').tinted);
  none(tintAt({ ref: 'moe/u', to: 'backlog' }, '?backlog=stale', '#backlog').tinted);
  none(tintAt({ ref: 'moe/u', to: 'backlog' }, '', '#blr-moe/r1').tinted, 'another card is not where this one landed');
  none(tintAt(null, '', '#blr-moe/u').tinted, 'no record, no tint');
});

test('a run landing in a folded group tints the group header instead', () => {
  const store = local();
  store.setItem(foldKey, JSON.stringify(['blh-release']));
  const { b, tinted } = tintAt({ ref: 'moe/r1', to: 'backlog' }, '', '#blr-moe/r1', { local: store });
  assert.ok(tinted.length === 1 && tinted[0] === headOf(b, 'blh-release'));
});

test('a single-run drag or add records its landing; a group post does not', () => {
  const store = session();
  const win = { sessionStorage: store, location: { pathname: '/', search: '', hash: '' } };
  let b = board({ win });
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(JSON.parse(store.getItem(landKey)), { ref: 'moe/u', to: 'backlog' });
  store.removeItem(landKey);
  b = board({ win });
  b.fire('dragstart', entry(b, 'moe/x'), {});
  b.fire('drop', entry(b, 'moe/y'), { clientY: 35 });
  assert.deepEqual(JSON.parse(store.getItem(landKey)), { ref: 'moe/x', to: 'docket' });
  store.removeItem(landKey);
  b = board({ win });
  b.fire('dragstart', grip(b, 'blh-web'), {});
  b.fire('drop', b.q('#blh-release'), { clientY: 170 });
  assert.equal(store.getItem(landKey), null);
});

// ---- folding --------------------------------------------------------

// A browser's localStorage, or one whose every call throws.
function local() {
  const m = new Map();
  return { getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), dump: () => Object.fromEntries(m) };
}
const broken = () => { const f = () => { throw new Error('denied'); }; return { getItem: f, setItem: f, removeItem: f }; };
function tog(b, id) { return b.q('#' + id + ' > .bl-head > .bl-fold'); }
const bodyOf = (b, id) => b.q('#' + id + '-b');
const folded = (b, id) => { const t = tog(b, id); return bodyOf(b, id).hidden === true && t.getAttribute('aria-expanded') === 'false'; };
const expanded = (b, id) => { const t = tog(b, id); return bodyOf(b, id).hidden === false && t.getAttribute('aria-expanded') === 'true'; };
const lists = ['bl-ung', 'blh-release', 'blh-web', 'blh-later'];

test('each list folds from its header button on its own, posts nothing, and comes back on reload and after a swap', () => {
  const store = local();
  const win = { localStorage: store, location: { pathname: '/', search: '', hash: '' } };
  let b = board({ win });
  lists.forEach(id => assert.ok(expanded(b, id), id + ' starts expanded'));
  b.fire('click', tog(b, 'blh-release'), {});
  b.fire('click', tog(b, 'bl-ung'), {});
  assert.ok(folded(b, 'blh-release') && folded(b, 'bl-ung'));
  assert.ok(expanded(b, 'blh-web') && expanded(b, 'blh-later'));
  assert.deepEqual(JSON.parse(store.dump()[foldKey]).sort(), ['bl-ung', 'blh-release']);
  b = board({ win });
  assert.ok(folded(b, 'blh-release') && folded(b, 'bl-ung'));
  b.swapBacklog();
  assert.ok(expanded(b, 'blh-release'), 'a fresh section renders expanded');
  b.fire('moe:swapped', b.q('#backlog'), {});
  assert.ok(folded(b, 'blh-release'), 'the swap takes the folds again');
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(expanded(b, 'blh-release'));
  assert.deepEqual(submitted, []);
});

test('a storage that throws still folds for the page, and a reload starts expanded', () => {
  const win = { localStorage: broken(), location: { pathname: '/', search: '', hash: '' } };
  let b = board({ win });
  b.fire('click', tog(b, 'blh-web'), {});
  assert.ok(folded(b, 'blh-web'));
  b = board({ win });
  assert.ok(expanded(b, 'blh-web'));
});

test('a folded group still takes drops at its end, the group the one marked', () => {
  const b = board();
  b.fire('click', tog(b, 'blh-release'), {});
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('dragover', tog(b, 'blh-release'), { clientY: 170 });
  assert.ok(marked(b).length === 1 && marked(b)[0] === b.q('#blh-release'));
  b.fire('drop', tog(b, 'blh-release'), { clientY: 170 });
  assert.deepEqual(submitted.map(s => [s.ref, s.to_group, s.before]), [['moe/u', 'Release', '']]);
});

test('folding while a panel is open dismisses it without moving focus', () => {
  const b = board();
  b.fire('click', menuBtn(row(b, 'moe/r1')), {});
  doc.activeElement = tog(b, 'blh-release');
  b.fire('click', tog(b, 'blh-release'), {});
  assert.equal(panelOf(b, 'backlog').hidden, true);
  assert.ok(folded(b, 'blh-release'));
  same(doc.activeElement, tog(b, 'blh-release'));
});

test('a post landing in a folded list scrolls to and, unless a drag, focuses the header button', () => {
  const store = local();
  store.setItem(foldKey, JSON.stringify(['blh-release']));
  board({ win: { localStorage: store, location: { pathname: '/', search: '', hash: '#blr-moe/r2' } } });
  assert.ok(doc.activeElement && 'data-bl-toggle' in doc.activeElement.attrs);
  assert.equal(scrolled.length, 1);
  const s = session();
  s.setItem('moe-backlog-pointer', '1');
  board({ win: { localStorage: store, sessionStorage: s, location: { pathname: '/', search: '', hash: '#blr-moe/r2' } } });
  same(doc.activeElement, null);
  assert.equal(scrolled.length, 1);
});
