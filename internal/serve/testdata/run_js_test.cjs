const test = require('node:test');
const assert = require('node:assert/strict');
const { dismiss, escape, wire } = require('../static/run.js');

// A hand-rolled run header: #run-more holding a summary and a row, a
// disabled direct control outside it, and an unrelated field below.
function page() {
  const node = (name, parent) => {
    const n = { name, parent, focused: false, attrs: {}, focus() { doc.active = n; n.focused = true; } };
    n.contains = other => { for (let x = other; x; x = x.parent) if (x === n) return true; return false; };
    n.closest = sel => {
      for (let x = n; x; x = x.parent) if (x.matches && x.matches(sel)) return x;
      return null;
    };
    return n;
  };
  const listeners = {};
  const doc = {
    active: null,
    addEventListener(type, fn) { (listeners[type] = listeners[type] || []).push(fn); },
    fire(type, event) { for (const fn of listeners[type] || []) fn(event); },
    getElementById: id => (id === 'run-more' ? more : null),
  };
  const actions = node('actions', null);
  const more = node('more', actions);
  more.open = false;
  const summary = node('summary', more);
  more.querySelector = sel => (sel === 'summary' ? summary : null);
  const row = node('row', more);
  const undocket = node('undocket', actions);
  undocket.matches = sel => sel === '#actions [aria-disabled="true"]';
  const input = node('input', null);
  return { doc, more, summary, row, undocket, input };
}

test('More closes on a click or focus outside it, never inside', () => {
  const p = page();
  assert.equal(dismiss(p.doc, p.input), false, 'closed More stays closed');
  p.more.open = true;
  assert.equal(dismiss(p.doc, p.row), false);
  assert.equal(p.more.open, true);
  assert.equal(dismiss(p.doc, p.input), true);
  assert.equal(p.more.open, false);
});

test('Escape inside an open More closes it and focuses the summary', () => {
  const p = page();
  p.more.open = true;
  let prevented = false;
  const key = (k, target) => ({ key: k, target, preventDefault() { prevented = true; } });
  assert.equal(escape(p.doc, key('Enter', p.row)), false);
  assert.equal(escape(p.doc, key('Escape', p.input)), false, 'Escape elsewhere is not ours');
  assert.equal(p.more.open, true);
  assert.equal(escape(p.doc, key('Escape', p.row)), true);
  assert.equal(p.more.open, false);
  assert.equal(p.doc.active, p.summary);
  assert.ok(prevented);
});

test('the delegated listeners act on the region present at event time', () => {
  const p = page();
  wire(p.doc);
  p.more.open = true;
  p.doc.fire('focusin', { target: p.row });
  assert.equal(p.more.open, true);
  p.doc.fire('focusin', { target: p.input });
  assert.equal(p.more.open, false);
  p.more.open = true;
  p.doc.fire('click', { target: p.undocket });
  assert.equal(p.more.open, false, 'a click on a direct control closes More');
  assert.equal(p.doc.active, p.undocket, 'a tap on a disabled control focuses it for its reason');
  p.more.open = true;
  p.doc.fire('keydown', { key: 'Escape', target: p.row, preventDefault() {} });
  assert.equal(p.more.open, false);
  assert.equal(p.doc.active, p.summary);
});
