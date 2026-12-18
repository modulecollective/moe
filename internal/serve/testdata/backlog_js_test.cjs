const test = require('node:test');
const assert = require('node:assert/strict');
const { install } = require('../static/docket.js');

// A small element tree with enough of the DOM for docket.js's Backlog
// gestures: closest, querySelector(All) over simple selectors (tag, #id,
// .class, [attr], [attr="v"], :not(.class), descendant and child
// combinators, comma lists), dataset from data-* attributes, after(),
// isConnected and focus. Boxes are given per element as {top, height}.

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
    tag, attrs: { ...attrs }, children: [], parent: null, value: attrs.value || '', box: attrs.box,
    hidden: 'hidden' in attrs, open: false, textContent: '',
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
    reset() { this.querySelectorAll('input').forEach(i => { i.value = i.attrs.value || ''; }); },
    submit() { submitted.push(Object.fromEntries(this.querySelectorAll('input').map(i => [i.attrs.name, i.value]))); },
  };
  children.forEach(c => { c.parent = e; e.children.push(c); });
  return e;
}

function detach(n) {
  if (n.parent) n.parent.children.splice(n.parent.children.indexOf(n), 1);
  n.parent = null;
}

let doc, submitted;

const hidden = name => el('input', { name, value: '' });
const opForm = () => el('form', { id: 'backlog-op' }, ...['action', 'ref', 'group', 'subgroup', 'to_group', 'to_subgroup', 'before', 'members'].map(hidden));
const blRow = (ref, top) => el('li', { class: 'row bl-row', draggable: 'true', 'data-bl-ref': ref, 'data-docket-add': ref, box: { top, height: 40 } },
  el('a', { class: 'slug' }), el('button', { 'data-bl-move': '' }));
const list = (g, s, rows) => el('ul', { class: 'rows bl-rows', 'data-bl-to-group': g, 'data-bl-to-sub': s, box: rows.length ? undefined : { top: 0, height: 0 } }, ...rows);
const head = () => el('div', { class: 'bl-head', draggable: 'true' },
  el('details', { class: 'bl-menu' }, el('summary', {}), el('button', { 'data-bl-edit': '' })));
const editForm = (name, note) => el('form', { class: 'bl-form bl-edit', 'data-name': name, 'data-note': note, hidden: '' },
  el('input', { name: 'name', value: name }), el('input', { name: 'note', value: note }), el('button', { 'data-bl-cancel': '' }));

// The Board: the Docket with entries x (returnable) and y, and the
// Backlog with an ungrouped run u, group Release (note, runs r1 r2,
// subgroup Web with run w), group Later (empty, no members) and the
// picker.
function board() {
  submitted = [];
  const listeners = {};
  const entries = [
    el('li', { class: 'docket-row', 'data-ref': 'moe/x', 'data-returnable': '', box: { top: 0, height: 20 } }),
    el('li', { class: 'docket-row', 'data-ref': 'moe/y', box: { top: 20, height: 20 } }),
  ];
  const docket = el('section', { id: 'docket' }, el('ol', {}, ...entries),
    el('form', { id: 'docket-move' }, hidden('action'), hidden('ref'), hidden('before')));
  const backlog = backlogSection();
  const html = el('html', {}, el('body', {}, docket, backlog, el('nav', {}, el('a', { class: 'out', href: '/x' }))));
  doc = {
    activeElement: null,
    addEventListener: (type, fn) => { (listeners[type] ||= []).push(fn); },
    getElementById: id => html.querySelector('#' + id),
    querySelector: sel => html.querySelector(sel),
    querySelectorAll: sel => html.querySelectorAll(sel),
  };
  install(doc);
  const fire = (type, target, extra = {}) => {
    const ev = { type, target, preventDefault() { ev.prevented = true; }, ...extra };
    (listeners[type] || []).forEach(fn => fn(ev));
    return ev;
  };
  const q = sel => html.querySelector(sel);
  const swapBacklog = () => {
    const old = q('#backlog');
    const fresh = backlogSection();
    old.after(fresh);
    detach(old);
    return fresh;
  };
  return { html, q, fire, swapBacklog };
}

function backlogSection() {
  const web = el('div', { class: 'bl-group bl-sub', 'data-bl-group': 'Release', 'data-bl-sub': 'Web', 'data-bl-members': 'mw', box: { top: 300, height: 80 } },
    head(), editForm('Web', ''), list('Release', 'Web', [blRow('moe/w', 340)]));
  const release = el('div', { class: 'bl-group', 'data-bl-group': 'Release', 'data-bl-sub': '', 'data-bl-members': 'mr', box: { top: 160, height: 240 } },
    head(), el('p', { class: 'bl-note' }), editForm('Release', 'Ship it.'), list('Release', '', [blRow('moe/r1', 220), blRow('moe/r2', 260)]), web);
  const later = el('div', { class: 'bl-group', 'data-bl-group': 'Later', 'data-bl-sub': '', box: { top: 400, height: 40 } },
    head(), editForm('Later', ''), list('Later', '', []));
  const pick = el('form', { id: 'bl-pick', class: 'bl-form', hidden: '' },
    el('input', { name: 'ref', value: '' }), el('span', { 'data-bl-pick-ref': '' }), el('select', {}), el('button', { 'data-bl-cancel': '' }));
  return el('section', { id: 'backlog' }, list('', '', [blRow('moe/u', 100)]), release, later, opForm(), pick);
}

const row = (b, ref) => b.q(`.bl-row[data-bl-ref="${ref}"]`);
const marked = b => b.html.querySelectorAll('.drop-before, .drop-after, .drop-target');

test('a run dropped between two rows of another list moves there; one commit-worth post', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/u'), {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 250 });
  assert.ok(over.prevented);
  assert.deepEqual(marked(b), [row(b, 'moe/r2')]);
  assert.ok(row(b, 'moe/r2').classList.contains('drop-before'));
  b.fire('drop', row(b, 'moe/r1'), { clientY: 250 });
  assert.deepEqual(submitted, [{ action: 'move-run', ref: 'moe/u', group: '', subgroup: '', to_group: 'Release', to_subgroup: '', before: 'moe/r2', members: '' }]);
  assert.deepEqual(marked(b), []);
});

test('a run released in its own place posts nothing and marks nothing', () => {
  const b = board();
  b.fire('dragstart', row(b, 'moe/r1'), {});
  const over = b.fire('dragover', row(b, 'moe/r1'), { clientY: 225 });
  assert.ok(over.prevented, 'the Backlog still accepts the pointer');
  assert.deepEqual(marked(b), []);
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
  b.fire('dragstart', laterHead, {});
  b.fire('dragover', releaseGroup, { clientY: 170 });
  assert.ok(releaseGroup.classList.contains('drop-before'));
  b.fire('drop', releaseGroup, { clientY: 170 });
  b.fire('dragstart', laterHead, {});
  b.fire('drop', laterHead, { clientY: 430 });
  b.fire('dragstart', b.q('.bl-sub > .bl-head'), {});
  b.fire('drop', laterHead, { clientY: 430 });
  assert.deepEqual(submitted.map(s => [s.action, s.group, s.subgroup, s.to_group, s.before]), [
    ['move-heading', 'Later', '', '', 'Release'],
    ['move-heading', 'Release', 'Web', 'Later', ''],
  ]);
});

test('a heading dropped on the Docket adds its shown runs there with their digest', () => {
  const b = board();
  const entries = b.html.querySelectorAll('.docket-row');
  b.fire('dragstart', b.q('.bl-group[data-bl-group="Release"] > .bl-head'), { dataTransfer: { setData() {} } });
  const over = b.fire('dragover', entries[1], { clientY: 25 });
  assert.ok(over.prevented);
  assert.ok(entries[1].classList.contains('drop-before'));
  b.fire('drop', entries[1], { clientY: 25 });
  // A heading with no shown runs carries no members and is refused.
  b.fire('dragstart', b.q('.bl-group[data-bl-group="Later"] > .bl-head'), {});
  const refused = b.fire('dragover', entries[1], { clientY: 25 });
  assert.ok(!refused.prevented);
  b.fire('drop', entries[1], { clientY: 25 });
  assert.deepEqual(submitted, [{ action: 'docket-group', ref: '', group: 'Release', subgroup: '', to_group: '', to_subgroup: '', before: 'moe/y', members: 'mr' }]);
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
  assert.deepEqual(submitted.map(s => [s.action, s.ref, s.to_group, s.before]), [['return', 'moe/x', 'Release', 'moe/r2']]);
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
  assert.equal(pick.parent, row(b, 'moe/r2').parent.parent, 'the picker sits beside the row list');
  assert.equal(doc.activeElement, pick.querySelector('select'));
  b.fire('click', pick.querySelector('[data-bl-cancel]'), {});
  assert.equal(pick.hidden, true);
  assert.equal(doc.activeElement, opener);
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
  assert.equal(doc.activeElement, name);
  name.value = 'Release prep';
  form.querySelector('input[name="note"]').value = 'changed';
  b.fire('click', form.querySelector('[data-bl-cancel]'), {});
  assert.equal(form.hidden, true);
  assert.equal(name.value, 'Release');
  assert.equal(form.querySelector('input[name="note"]').value, 'Ship it.');
  assert.equal(doc.activeElement, menu.querySelector('summary'));
  assert.deepEqual(submitted, []);
});
