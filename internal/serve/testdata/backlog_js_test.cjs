const test = require('node:test');
const assert = require('node:assert/strict');
const { install } = require('../static/docket.js');
const { busy } = require('../static/live.js');

// A small element tree with enough of the DOM for docket.js's Backlog
// gestures: closest, querySelector(All) over simple selectors (tag, #id,
// .class, [attr], [attr="v"], :not(.class), descendant and child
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
    else if ((r = /^:not\(\.([\w-]+)\)/.exec(s))) c.not.push(r[1]);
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
  if (c.not.some(k => el.classList.contains(k))) return false;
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
const opForm = () => el('form', { id: 'backlog-op' }, ...['action', 'ref', 'group', 'subgroup', 'to_group', 'to_subgroup', 'before', 'members'].map(n => hidden(n)),
  hidden('layout', 'L'), hidden('docket', 'dk-backlog'), hidden('ungrouped', 'U'));
const revs = { layout: 'L', docket: 'dk-backlog', ungrouped: 'U' };
const blRow = (ref, top) => el('li', { class: 'row bl-row', id: 'blr-' + ref, draggable: 'true', 'data-bl-ref': ref, 'data-docket-add': ref, box: { top, height: 40 } },
  el('a', { class: 'slug' }), el('button', { 'data-bl-move': '' }));
const list = (g, s, rows) => el('ul', { class: 'rows bl-rows', 'data-bl-to-group': g, 'data-bl-to-sub': s, box: rows.length ? undefined : { top: 0, height: 0 } }, ...rows);
// opts renders a destination select as dash.html does: the first option
// marked selected.
const opts = n => Array.from({ length: n }, (_, i) => el('option', i === 0 ? { selected: '' } : {}));
// A list's fold toggle as dash.html renders it: hidden until docket.js
// shows it, controlling the body id-b.
const toggle = id => el('button', { class: 'bl-tog', type: 'button', 'data-bl-toggle': '', 'aria-controls': id + '-b', 'aria-expanded': 'true', hidden: '' });
// A heading: toggle, grip, then the … menu (Edit heading, and New subgroup
// on a group); no Move form.
const head = (id, sub) => el('div', { class: 'bl-head' }, toggle(id), el('span', { class: 'bl-drag', draggable: 'true' }),
  el('details', { class: 'bl-menu', id: id + '-m' }, el('summary', {}), el('button', { 'data-bl-edit': '' }),
    ...(sub ? [] : [el('details', { id: id + '-n' }, el('summary', {}),
      el('form', { class: 'bl-form' }, hidden('action', 'new-subgroup'), el('input', { name: 'name' }), el('input', { name: 'note' }), el('button', { 'data-bl-cancel': '' })))])));
const body = (id, ...kids) => el('div', { class: 'bl-body', id: id + '-b' }, ...kids);
const editForm = (name, note, draft) => el('form', { class: 'bl-form bl-edit', 'data-name': name, 'data-note': note, ...(draft ? {} : { hidden: '' }) },
  el('input', { name: 'name', value: draft ? draft.name : name }), el('input', { name: 'note', value: draft ? draft.note : note }), el('button', { 'data-bl-cancel': '' }));

// The Board: the Docket with entries x (returnable) and y, and the
// Backlog with an ungrouped run u, group Release (note, runs r1 r2,
// subgroup Web with run w), group Later (empty, no members; with
// opt.laterSub an empty subgroup Soon) and the picker. opt.win is the
// window (location, sessionStorage, localStorage); opt.draft and
// opt.webDraft are a returned edit of Release or Web.
function board(opt = {}) {
  submitted = [];
  scrolled = [];
  const listeners = {};
  const entries = [
    el('li', { class: 'docket-row', 'data-ref': 'moe/x', 'data-returnable': '', box: { top: 0, height: 20 } }),
    el('li', { class: 'docket-row', 'data-ref': 'moe/y', box: { top: 20, height: 20 } }),
  ];
  // A running run beside the entries: addable to the Docket, not a Backlog row.
  const others = el('ul', { class: 'rows docket-others' }, el('li', { class: 'row docket-other', draggable: 'true', 'data-docket-add': 'moe/run', box: { top: -20, height: 20 } }));
  const docket = el('section', { id: 'docket' }, others, el('ol', {}, ...entries),
    el('form', { id: 'docket-move' }, hidden('hash', 'dk-docket'), hidden('action'), hidden('ref'), hidden('before')));
  const backlog = backlogSection(opt);
  const html = el('html', {}, el('body', {}, docket, backlog, el('nav', {}, el('a', { class: 'out', href: '/x' }))));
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
  const swapBacklog = () => {
    const old = q('#backlog');
    const fresh = backlogSection({ laterSub: opt.laterSub });
    old.after(fresh);
    detach(old);
    return fresh;
  };
  return { html, q, fire, swapBacklog };
}

// Each list is a container (data-bl-fold) holding its heading, its editor
// and its body: the note, the rows and the subgroups.
function backlogSection(opt) {
  const web = el('div', { class: 'bl-group bl-sub', id: 'blh-web', 'data-bl-fold': '', 'data-bl-group': 'Release', 'data-bl-sub': 'Web', 'data-bl-members': 'mw', box: { top: 300, height: 80 } },
    head('blh-web', true), editForm('Web', '', opt.webDraft), body('blh-web', list('Release', 'Web', [blRow('moe/w', 340)])));
  const release = el('div', { class: 'bl-group', id: 'blh-release', 'data-bl-fold': '', 'data-bl-group': 'Release', 'data-bl-sub': '', 'data-bl-members': 'mr', box: { top: 160, height: 240 } },
    head('blh-release'), editForm('Release', 'Ship it.', opt.draft), body('blh-release', el('p', { class: 'bl-note' }), list('Release', '', [blRow('moe/r1', 220), blRow('moe/r2', 260)]), web));
  const soon = opt.laterSub ? [el('div', { class: 'bl-group bl-sub', id: 'blh-soon', 'data-bl-fold': '', 'data-bl-group': 'Later', 'data-bl-sub': 'Soon', box: { top: 420, height: 20 } },
    head('blh-soon', true), editForm('Soon', ''), body('blh-soon', list('Later', 'Soon', [])))] : [];
  const later = el('div', { class: 'bl-group', id: 'blh-later', 'data-bl-fold': '', 'data-bl-group': 'Later', 'data-bl-sub': '', box: { top: 400, height: 40 } },
    head('blh-later'), editForm('Later', ''), body('blh-later', list('Later', '', []), ...soon));
  // The picker: one destination per list (Ungrouped, Release, Release ›
  // Web, Later), the first marked selected.
  const pick = el('form', { id: 'bl-pick', class: 'bl-form', hidden: '' },
    el('input', { name: 'ref', type: 'hidden', value: '' }), el('span', { 'data-bl-pick-ref': '' }), el('select', { name: 'dest' }, ...opts(4)), el('button', { 'data-bl-cancel': '' }));
  const ung = el('div', { class: 'bl-ung', id: 'bl-ung', 'data-bl-fold': '' },
    el('div', { class: 'bl-head bl-root' }, toggle('bl-ung'), el('span', { class: 'bl-name' })), body('bl-ung', list('', '', [blRow('moe/u', 100)])));
  return el('section', { id: 'backlog' }, ung, release, later, opForm(), pick);
}

const row = (b, ref) => b.q(`.bl-row[data-bl-ref="${ref}"]`);
const marked = b => b.html.querySelectorAll('.drop-before, .drop-after, .drop-target');

test('a run dropped between two rows of another list moves there; one commit-worth post', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(over.prevented);
  assert.ok(marked(b).length === 1 && marked(b)[0] === row(b, 'moe/r2'), 'only moe/r2 is marked');
  assert.ok(row(b, 'moe/r2').classList.contains('drop-before'));
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, [{ action: 'move-run', ref: 'moe/u', group: '', subgroup: '', to_group: 'Release', to_subgroup: '', before: 'moe/r2', members: '', ...revs }]);
  none(marked(b));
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

test('a run dropped on a heading goes to the end of its direct list; an empty list takes a drop', () => {
  const b = board();
  const releaseHead = b.q('.bl-group[data-bl-group="Release"] > .bl-head');
  b.fire('dragstart', row(b, 'moe/w'), {});
  b.fire('dragover', releaseHead, { clientY: 170 });
  assert.ok(b.q('.bl-group[data-bl-group="Release"]').classList.contains('drop-target'));
  b.fire('drop', releaseHead, { clientY: 170 });
  b.fire('dragstart', row(b, 'moe/u'), {});
  const empty = b.q('.bl-group[data-bl-group="Later"] .bl-rows');
  b.fire('dragover', empty, { clientY: 430 });
  assert.ok(empty.classList.contains('drop-target'));
  b.fire('drop', empty, { clientY: 430 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.to_subgroup, s.before]), [
    ['move-run', 'moe/w', 'Release', '', ''],
    ['move-run', 'moe/u', 'Later', '', ''],
  ]);
});

test('a group moves among the groups, a subgroup into another group, and a no-op posts nothing', () => {
  const b = board();
  const laterHead = b.q('.bl-group[data-bl-group="Later"] > .bl-head');
  const releaseGroup = b.q('.bl-group[data-bl-group="Release"]');
  b.fire('dragstart', laterHead.querySelector('.bl-drag'), {});
  b.fire('dragover', releaseGroup, { clientY: 170 });
  assert.ok(releaseGroup.classList.contains('drop-before'));
  b.fire('drop', releaseGroup, { clientY: 170 });
  b.fire('dragstart', laterHead.querySelector('.bl-drag'), {});
  b.fire('drop', laterHead, { clientY: 430 });
  b.fire('dragstart', b.q('.bl-sub > .bl-head > .bl-drag'), {});
  b.fire('drop', laterHead, { clientY: 430 });
  assert.deepEqual(submitted.map(s => [s.action, s.group, s.subgroup, s.to_group, s.before]), [
    ['move-heading', 'Later', '', '', 'Release'],
    ['move-heading', 'Release', 'Web', 'Later', ''],
  ]);
});

test('a heading dropped on the Docket adds its shown runs there with their digest', () => {
  const b = board();
  const entries = b.html.querySelectorAll('.docket-row');
  b.fire('dragstart', b.q('.bl-group[data-bl-group="Release"] > .bl-head > .bl-drag'), { dataTransfer: { setData() {} } });
  const over = b.fire('dragover', entries[1], { clientY: 25 });
  assert.ok(over.prevented);
  assert.ok(entries[1].classList.contains('drop-before'));
  b.fire('drop', entries[1], { clientY: 25 });
  // A heading with no shown runs carries no members and is refused.
  b.fire('dragstart', b.q('.bl-group[data-bl-group="Later"] > .bl-head > .bl-drag'), {});
  const refused = b.fire('dragover', entries[1], { clientY: 25 });
  assert.ok(!refused.prevented);
  b.fire('drop', entries[1], { clientY: 25 });
  // The revision is the Docket section's, where the position was read.
  assert.deepEqual(submitted, [{ action: 'docket-group', ref: '', group: 'Release', subgroup: '', to_group: '', to_subgroup: '', before: 'moe/y', members: 'mr', ...revs, docket: 'dk-docket' }]);
});

test('only a returnable Docket entry can be dropped into the Backlog', () => {
  const b = board();
  const [x, y] = b.html.querySelectorAll('.docket-row');
  b.fire('dragstart', x, {});
  b.fire('drop', row(b, 'moe/r2'), { clientY: 265 });
  b.fire('dragstart', y, {});
  const refused = b.fire('dragover', row(b, 'moe/r2'), { clientY: 265 });
  assert.ok(!refused.prevented);
  b.fire('drop', row(b, 'moe/r2'), { clientY: 265 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.before, s.docket]), [['return', 'moe/x', 'Release', 'moe/r2', 'dk-docket']]);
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

test('a live swap that replaced the section ends the drag; a fresh drag then works', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.swapBacklog();
  // The drop lands before the swap notice: the stale gesture still posts nothing.
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, []);
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.swapBacklog();
  b.fire('moe:swapped', b.q('#backlog'), {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(!over.prevented, 'the swap ended the drag');
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.before]), [['move-run', 'moe/u', 'moe/r2']]);
});

test('Move… opens the picker under the row; Cancel and Escape close it and return focus', () => {
  const b = board();
  const opener = row(b, 'moe/r2').querySelector('[data-bl-move]');
  b.fire('click', opener, {});
  const pick = b.q('#bl-pick');
  assert.equal(pick.hidden, false);
  assert.equal(pick.querySelector('input[name="ref"]').value, 'moe/r2');
  assert.equal(pick.querySelector('[data-bl-pick-ref]').textContent, 'moe/r2');
  same(pick.parent, row(b, 'moe/r2').parent.parent, 'the picker sits beside the row list');
  same(doc.activeElement, pick.querySelector('select'), 'focus on the picker select');
  b.fire('click', pick.querySelector('[data-bl-cancel]'), {});
  assert.equal(pick.hidden, true);
  same(doc.activeElement, opener, 'focus back on the opener');
  b.fire('click', opener, {});
  const esc = b.fire('keydown', pick.querySelector('select'), { key: 'Escape' });
  assert.ok(esc.prevented);
  assert.equal(pick.hidden, true);
  assert.deepEqual(submitted, []);
});

test('Edit heading opens its form; Cancel restores the saved name and note', () => {
  const b = board();
  const group = b.q('.bl-group[data-bl-group="Release"]');
  const menu = group.querySelector('.bl-menu');
  menu.open = true;
  b.fire('click', menu.querySelector('[data-bl-edit]'), {});
  const form = group.querySelector('.bl-edit');
  assert.equal(form.hidden, false);
  assert.equal(menu.open, false);
  const name = form.querySelector('input[name="name"]');
  same(doc.activeElement, name, 'focus on the name field');
  name.value = 'Release prep';
  form.querySelector('input[name="note"]').value = 'changed';
  b.fire('click', form.querySelector('[data-bl-cancel]'), {});
  assert.equal(form.hidden, true);
  assert.equal(name.value, 'Release');
  assert.equal(form.querySelector('input[name="note"]').value, 'Ship it.');
  same(doc.activeElement, menu.querySelector('summary'), 'focus back on the menu');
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

test('the picker chosen and then cancelled, or escaped, rests again', () => {
  const b = board();
  const opener = row(b, 'moe/r2').querySelector('[data-bl-move]');
  const select = b.q('#bl-pick select');
  b.fire('click', opener, {});
  choose(select, 2);
  assert.equal(idle(b), true, 'a choice in progress holds the section');
  b.fire('click', b.q('#bl-pick [data-bl-cancel]'), {});
  assert.equal(idle(b), false);
  b.fire('click', opener, {});
  choose(select, 3);
  b.fire('keydown', select, { key: 'Escape' });
  assert.equal(idle(b), false);
  assert.deepEqual(submitted, []);
});

test('a heading menu closed without submitting drops a half-filled New subgroup', () => {
  const b = board();
  const menu = b.q('#blh-release-m');
  const add = b.q('#blh-release-n');
  menu.open = true; add.open = true;
  add.querySelector('input[name="name"]').value = 'Mobile';
  assert.equal(idle(b), true, 'typed text holds the section');
  menu.open = false;
  b.fire('toggle', menu, {});
  assert.equal(add.querySelector('input[name="name"]').value, '');
  assert.equal(idle(b), false);
  assert.deepEqual(submitted, []);
});

test('Cancel on a returned draft restores the saved text as the default and drops the draft from the address', () => {
  const history = { state: null, url: null, replaceState(_s, _t, u) { this.url = u; } };
  const win = { location: { pathname: '/', search: '?backlog=stale&edit_group=Release&draft_name=Release+prep&draft_note=typed', hash: '#backlog' }, history };
  const b = board({ draft: { name: 'Release prep', note: 'typed' }, win });
  const form = b.q('.bl-group[data-bl-group="Release"] > .bl-edit');
  assert.equal(form.hidden, false, 'a returned draft shows its form');
  assert.equal(idle(b), false, 'the draft is the rendered default, so the section still refreshes');
  b.fire('click', form.querySelector('[data-bl-cancel]'), {});
  const name = form.querySelector('input[name="name"]');
  assert.equal(name.value, 'Release');
  assert.equal(name.defaultValue, 'Release');
  assert.equal(form.querySelector('input[name="note"]').defaultValue, 'Ship it.');
  assert.equal(idle(b), false);
  assert.equal(history.url, '/?backlog=stale#backlog', 'a later live URL no longer carries the draft');
});

test('a committed post lands focus on the heading menu or the row it changed', () => {
  const at = hash => { board({ win: { location: { pathname: '/', search: '', hash } } }); return doc.activeElement; };
  const heading = at('#blh-web');
  assert.ok(heading && heading.tag === 'summary' && heading.parent.classList.contains('bl-menu'));
  assert.equal(heading.parent.parent.parent.attrs.id, 'blh-web');
  const mover = at('#blr-moe/r2');
  assert.ok(mover && 'data-bl-move' in mover.attrs);
  assert.equal(mover.parent.attrs['data-bl-ref'], 'moe/r2');
  same(at('#backlog'), null, '#backlog focuses nothing');
  same(at('#blh-gone'), null, 'an unknown heading focuses nothing');
});

// A tab's sessionStorage: the flag a drag's post leaves for the page it
// returns to.
function session() {
  const m = new Map();
  return { getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), size: () => m.size };
}

test('a committed drag lands without focus, so the Backlog keeps refreshing; a picker or menu post still takes focus', () => {
  const store = session();
  const win = hash => ({ sessionStorage: store, location: { pathname: '/', search: '', hash } });
  const held = () => busy(doc.getElementById('backlog'), doc, null);
  // Each drag action, then the page the server returns to (backlogLanding).
  const drags = [
    ['#blr-moe/u', b => { b.fire('dragstart', row(b, 'moe/u'), {}); b.fire('drop', row(b, 'moe/r1'), { clientY: 250 }); }],
    ['#blr-moe/x', b => { const [x] = b.html.querySelectorAll('.docket-row'); b.fire('dragstart', x, {}); b.fire('drop', row(b, 'moe/r2'), { clientY: 265 }); }],
    ['#blh-web', b => { b.fire('dragstart', b.q('.bl-sub > .bl-head > .bl-drag'), {}); b.fire('drop', b.q('.bl-group[data-bl-group="Later"] > .bl-head'), { clientY: 430 }); }],
  ];
  for (const [hash, gesture] of drags) {
    gesture(board({ win: win('#backlog') }));
    assert.equal(submitted.length, 1, hash);
    assert.equal(store.size(), 1, 'the drag marked its post: ' + hash);
    board({ win: win(hash) });
    same(doc.activeElement, null, 'a drag landing on ' + hash + ' takes no focus');
    assert.equal(held(), false, 'live.js swaps #backlog after the drag landed on ' + hash);
    assert.equal(store.size(), 0, 'the landing spent the mark');
  }
  // The picker and the heading menus post their own forms, unmarked: the
  // landing returns focus to the control, and the section is held while
  // the operator is in it.
  board({ win: win('#blr-moe/u') });
  assert.ok(doc.activeElement && 'data-bl-move' in doc.activeElement.attrs);
  assert.equal(held(), true);
  board({ win: win('#blh-web') });
  assert.equal(doc.activeElement.tag, 'summary');
});

test('a running row dragged over the Backlog is refused there and still lands on the Docket', () => {
  const b = board();
  const running = b.q('.docket-other');
  b.fire('dragstart', running, {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(!over.prevented);
  none(marked(b));
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, []);
  b.fire('dragstart', running, {});
  const [, y] = b.html.querySelectorAll('.docket-row');
  b.fire('drop', y, { clientY: 25 });
  assert.deepEqual(submitted, [{ hash: 'dk-docket', action: 'add', ref: 'moe/run', before: 'moe/y' }]);
});

// Folding. A browser's localStorage, or one whose every call throws.
function local() {
  const m = new Map();
  return { getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), dump: () => Object.fromEntries(m) };
}
const broken = () => { const f = () => { throw new Error('denied'); }; return { getItem: f, setItem: f, removeItem: f }; };
const tog = (b, id) => b.q('#' + id + ' > .bl-head > .bl-tog');
const bodyOf = (b, id) => b.q('#' + id + '-b');
const folded = (b, id) => { const t = tog(b, id); return bodyOf(b, id).hidden === true && t.getAttribute('aria-expanded') === 'false'; };
const open = (b, id) => { const t = tog(b, id); return bodyOf(b, id).hidden === false && t.getAttribute('aria-expanded') === 'true'; };
const lists = ['bl-ung', 'blh-release', 'blh-web', 'blh-later'];

test('each list folds on its own toggle, posts nothing, and a reopened parent keeps its child folded', () => {
  const store = local();
  const b = board({ win: { localStorage: store } });
  for (const id of lists) {
    assert.equal(tog(b, id).hidden, false, id + ': the script shows its toggle');
    assert.ok(open(b, id), id + ' starts expanded');
  }
  b.fire('click', tog(b, 'blh-web'), {});
  assert.ok(folded(b, 'blh-web'));
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(folded(b, 'blh-release'));
  assert.ok(open(b, 'bl-ung') && open(b, 'blh-later'), 'the other lists stay as they were');
  assert.ok(!b.q('#blh-release > .bl-head').hidden, 'the heading stays');
  same(doc.activeElement, tog(b, 'blh-release'), 'focus stays on the toggle');
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(open(b, 'blh-release'));
  assert.ok(folded(b, 'blh-web'), 'Web keeps its own state');
  assert.deepEqual(submitted, [], 'a toggle posts nothing');
  assert.deepEqual(JSON.parse(store.dump()['moe-backlog-folded']), ['blh-web']);
  assert.equal(idle(b), false, 'a folded section still refreshes once focus leaves');
});

test('folds come back on reload and after a live swap; Ungrouped folds under its fixed key', () => {
  const store = local();
  let b = board({ win: { localStorage: store } });
  b.fire('click', tog(b, 'bl-ung'), {});
  b.fire('click', tog(b, 'blh-web'), {});
  b = board({ win: { localStorage: store } });
  assert.ok(folded(b, 'bl-ung') && folded(b, 'blh-web'), 'reload restores both');
  assert.ok(open(b, 'blh-release') && open(b, 'blh-later'));
  const fresh = b.swapBacklog();
  assert.equal(tog(b, 'bl-ung').hidden, true, 'the swapped-in section arrives as rendered');
  b.fire('moe:swapped', fresh, {});
  assert.ok(folded(b, 'bl-ung') && folded(b, 'blh-web'), 'the swap takes the folds again');
  assert.ok(open(b, 'blh-release'));
  assert.deepEqual(JSON.parse(store.dump()['moe-backlog-folded']).sort(), ['bl-ung', 'blh-web']);
});

test('a storage that throws still folds for the page, and a reload starts expanded', () => {
  let b = board({ win: { localStorage: broken(), sessionStorage: broken() } });
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(folded(b, 'blh-release'));
  b.swapBacklog();
  b.fire('moe:swapped', b.q('#backlog'), {});
  assert.ok(folded(b, 'blh-release'), 'page memory survives a live swap');
  b = board({ win: { localStorage: broken() } });
  assert.ok(open(b, 'blh-release'));
  // A window whose localStorage getter itself throws.
  b = board({ win: { get localStorage() { throw new Error('denied'); } } });
  b.fire('click', tog(b, 'blh-later'), {});
  assert.ok(folded(b, 'blh-later'));
});

test('folding over an open picker dismisses it as Cancel does and keeps focus on the toggle', () => {
  const b = board();
  const opener = row(b, 'moe/r2').querySelector('[data-bl-move]');
  b.fire('click', opener, {});
  const pick = b.q('#bl-pick');
  choose(pick.querySelector('select'), 2);
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(folded(b, 'blh-release'));
  assert.equal(pick.hidden, true);
  same(doc.activeElement, tog(b, 'blh-release'));
  assert.equal(idle(b), false, 'its choice was reset, so the section refreshes');
  assert.deepEqual(submitted, []);
});

test('a fold leaves an open editor or typed menu in view until Save or Cancel, then applies', () => {
  const b = board();
  // A subgroup's editor open inside the folding parent.
  const web = b.q('#blh-web');
  const webMenu = b.q('#blh-web-m');
  webMenu.open = true;
  b.fire('click', webMenu.querySelector('[data-bl-edit]'), {});
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(open(b, 'blh-release'), 'the editor keeps Release in view');
  assert.equal(web.querySelector('.bl-edit').hidden, false);
  b.fire('click', web.querySelector('.bl-edit [data-bl-cancel]'), {});
  assert.ok(folded(b, 'blh-release'), 'Cancel lets the fold apply');
  same(doc.activeElement, tog(b, 'blh-release'), 'focus goes to the toggle standing in for the hidden menu');
  // A group's own editor sits outside its body: folding never hides it.
  const releaseMenu = b.q('#blh-release-m');
  releaseMenu.open = true;
  b.fire('click', releaseMenu.querySelector('[data-bl-edit]'), {});
  assert.ok(folded(b, 'blh-release'));
  assert.equal(b.q('#blh-release > .bl-edit').hidden, false, 'Edit heading works on a folded group');
  // A half-filled New subgroup sits in the heading's menu, outside the body.
  const add = b.q('#blh-later-n');
  b.q('#blh-later-m').open = true; add.open = true;
  add.querySelector('input[name="name"]').value = 'Mobile';
  b.fire('click', tog(b, 'blh-later'), {});
  assert.ok(folded(b, 'blh-later'));
  assert.equal(add.open, true);
  assert.equal(add.querySelector('input[name="name"]').value, 'Mobile', 'the typed name survives the fold');
  assert.deepEqual(submitted, []);
});

test('a returned draft shows even under a folded parent', () => {
  const store = local();
  store.setItem('moe-backlog-folded', JSON.stringify(['blh-release']));
  let b = board({ win: { localStorage: store }, draft: { name: 'Release prep', note: 'typed' } });
  assert.ok(folded(b, 'blh-release'));
  assert.equal(b.q('#blh-release > .bl-edit').hidden, false, "the group's own draft shows beside its folded body");
  b = board({ win: { localStorage: store }, webDraft: { name: 'Web 2', note: '' } });
  assert.ok(open(b, 'blh-release'), "a subgroup's draft keeps its parent in view");
  assert.equal(tog(b, 'blh-release').getAttribute('aria-expanded'), 'true');
  b.fire('click', b.q('#blh-web > .bl-edit [data-bl-cancel]'), {});
  assert.ok(folded(b, 'blh-release'), 'once cancelled the saved fold applies');
  assert.equal(idle(b), false);
});

test('a folded heading still takes drops at its end and is the one marked; row drops stay exact', () => {
  const b = board();
  // A run of an open list dropped on the folded Ungrouped heading.
  b.fire('click', tog(b, 'bl-ung'), {});
  const ungHead = b.q('#bl-ung > .bl-head');
  b.fire('dragstart', row(b, 'moe/w'), {});
  b.fire('dragover', ungHead, { clientY: 90 });
  assert.ok(b.q('#bl-ung').classList.contains('drop-target'), 'the folded Ungrouped heading is marked');
  assert.equal(marked(b).length, 1);
  b.fire('drop', ungHead, { clientY: 90 });
  // One dropped on the folded Release heading.
  b.fire('click', tog(b, 'bl-ung'), {});
  b.fire('click', tog(b, 'blh-release'), {});
  const releaseHead = b.q('#blh-release > .bl-head');
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('dragover', releaseHead, { clientY: 170 });
  assert.ok(b.q('#blh-release').classList.contains('drop-target'));
  assert.equal(marked(b).length, 1);
  b.fire('drop', releaseHead, { clientY: 170 });
  // Between two rows of an open list the drop is still exact.
  b.fire('click', tog(b, 'blh-release'), {});
  b.fire('dragstart', row(b, 'moe/u'), {});
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.to_subgroup, s.before]), [
    ['move-run', 'moe/w', '', '', ''],
    ['move-run', 'moe/u', 'Release', '', ''],
    ['move-run', 'moe/u', 'Release', '', 'moe/r2'],
  ]);
});

test('a subgroup dropped on a folded group goes to the end of its subgroups', () => {
  // Open, Later's Soon sits below y=405, so Web lands before it.
  let b = board({ laterSub: true });
  const drop = bb => { bb.fire('dragstart', bb.q('#blh-web > .bl-head > .bl-drag'), {}); bb.fire('dragover', bb.q('#blh-later > .bl-head'), { clientY: 405 }); };
  drop(b);
  assert.ok(b.q('#blh-soon').classList.contains('drop-before'));
  b.fire('drop', b.q('#blh-later > .bl-head'), { clientY: 405 });
  // Folded, the same release appends and marks the visible heading.
  b = board({ laterSub: true });
  b.fire('click', tog(b, 'blh-later'), {});
  drop(b);
  assert.ok(b.q('#blh-later').classList.contains('drop-target'));
  assert.ok(!b.q('#blh-soon').classList.contains('drop-before'));
  b.fire('drop', b.q('#blh-later > .bl-head'), { clientY: 405 });
  assert.deepEqual(submitted.map(s => [s.action, s.group, s.subgroup, s.to_group, s.before]), [['move-heading', 'Release', 'Web', 'Later', '']]);
});

test('a folded child changes nothing a group admits', () => {
  const b = board();
  b.fire('click', tog(b, 'blh-web'), {});
  const entries = b.html.querySelectorAll('.docket-row');
  b.fire('dragstart', b.q('#blh-release > .bl-head > .bl-drag'), {});
  b.fire('drop', entries[1], { clientY: 25 });
  b.fire('click', tog(b, 'blh-release'), {});
  b.fire('dragstart', b.q('#blh-release > .bl-head > .bl-drag'), {});
  b.fire('drop', entries[1], { clientY: 25 });
  const want = { action: 'docket-group', ref: '', group: 'Release', subgroup: '', to_group: '', to_subgroup: '', before: 'moe/y', members: 'mr', ...revs, docket: 'dk-docket' };
  assert.deepEqual(submitted, [want, want]);
});

test('a post landing in a folded list scrolls to and, unless a drag, focuses the visible heading toggle', () => {
  const store = local();
  const sess = session();
  store.setItem('moe-backlog-folded', JSON.stringify(['blh-release', 'blh-web']));
  const at = (hash, pointer) => {
    if (pointer) sess.setItem('moe-backlog-pointer', '1');
    const b = board({ win: { localStorage: store, sessionStorage: sess, location: { pathname: '/', search: '', hash } } });
    return b;
  };
  let b = at('#blr-moe/w');
  same(doc.activeElement, tog(b, 'blh-release'), 'the outermost folded heading stands in');
  assert.ok(scrolled.length === 1 && scrolled[0] === tog(b, 'blh-release'));
  assert.ok(folded(b, 'blh-release') && folded(b, 'blh-web'), 'filing leaves the destination folded');
  b = at('#blh-web');
  same(doc.activeElement, tog(b, 'blh-release'));
  b = at('#blr-moe/r1', true);
  same(doc.activeElement, null, 'a drag takes no focus');
  assert.ok(scrolled.length === 1 && scrolled[0] === tog(b, 'blh-release'), 'but still scrolls to the heading');
  b = at('#blh-release');
  assert.equal(doc.activeElement.tag, 'summary', "a folded group's own landing is its menu");
  same(doc.activeElement.parent, b.q('#blh-release-m'));
  assert.equal(scrolled.length, 0);
  b = at('#blr-moe/u');
  assert.ok('data-bl-move' in doc.activeElement.attrs, 'an open list lands as before');
});

test('a fold held open by an editor waits for a picker opened meanwhile, so no hidden choice holds the section', () => {
  const b = board();
  const webMenu = b.q('#blh-web-m');
  webMenu.open = true;
  b.fire('click', webMenu.querySelector('[data-bl-edit]'), {});
  b.fire('click', tog(b, 'blh-release'), {});
  assert.ok(open(b, 'blh-release'), 'the editor keeps Release in view');
  b.fire('click', row(b, 'moe/r1').querySelector('[data-bl-move]'), {});
  const pick = b.q('#bl-pick');
  choose(pick.querySelector('select'), 2);
  b.fire('click', b.q('#blh-web > .bl-edit [data-bl-cancel]'), {});
  assert.ok(open(b, 'blh-release'), 'the open picker still keeps Release in view');
  assert.equal(pick.hidden, false);
  b.fire('click', pick.querySelector('[data-bl-cancel]'), {});
  assert.ok(folded(b, 'blh-release'), 'Cancel on the picker lets the fold apply');
  assert.equal(idle(b), false);
  assert.deepEqual(submitted, []);
});
