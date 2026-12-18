const test = require('node:test');
const assert = require('node:assert/strict');
const { dropBefore, moveTarget, dropTarget, install } = require('../static/docket.js');

test('the drop point is the first row whose midpoint is below the pointer, else the end', () => {
  const rows = [{ ref: 'a', top: 100, height: 40 }, { ref: 'b', top: 140, height: 40 }, { ref: 'c', top: 180, height: 40 }];
  assert.equal(dropBefore(rows, 10), 'a');
  assert.equal(dropBefore(rows, 119), 'a');
  assert.equal(dropBefore(rows, 121), 'b');
  assert.equal(dropBefore(rows, 199), 'c');
  assert.equal(dropBefore(rows, 201), '');
  assert.equal(dropBefore(rows, 900), '');
  assert.equal(dropBefore([], 0), '');
});

test('an add lands where it is released; a move only when the order changes', () => {
  const refs = ['a/1', 'a/2'];
  assert.equal(dropTarget(refs, { ref: 'b/9', add: true }, 'a/2'), 'a/2');
  assert.equal(dropTarget(refs, { ref: 'b/9', add: true }, ''), '');
  assert.equal(dropTarget([], { ref: 'b/9', add: true }, ''), '');
  assert.equal(dropTarget(refs, { ref: 'a/1', add: false }, 'a/2'), null);
  assert.equal(dropTarget(refs, { ref: 'a/2', add: false }, 'a/1'), 'a/1');
});

test('a drop that leaves the order unchanged posts nothing', () => {
  const refs = ['a/1', 'a/2', 'b/1'];
  assert.equal(moveTarget(refs, 'a/2', 'a/2'), null);
  assert.equal(moveTarget(refs, 'a/2', 'b/1'), null);
  assert.equal(moveTarget(refs, 'b/1', ''), null);
  assert.equal(moveTarget(refs, 'ghost/1', 'a/1'), null);
  assert.equal(moveTarget(refs, 'b/1', 'a/1'), 'a/1');
  assert.equal(moveTarget(refs, 'a/1', ''), '');
  assert.equal(moveTarget(refs, 'a/1', 'b/1'), 'b/1');
});

// A hand-rolled document: a #docket section holding a heading, rows with
// data-ref and known boxes (40px each from y=100), and the hidden move form
// whose inputs record their values; a Backlog row carrying data-docket-add
// and one element outside the section. The script installs delegated
// listeners.
function classList() {
  const classes = new Set();
  return { add: c => classes.add(c), remove: (...cs) => cs.forEach(c => classes.delete(c)), has: c => classes.has(c) };
}

function stubDoc(refs) {
  const listeners = {};
  const submitted = [];
  const inputs = { action: { value: 'move' }, ref: { value: '' }, before: { value: '' } };
  const form = {
    querySelector: sel => inputs[/name="(\w+)"/.exec(sel)[1]],
    submit: () => submitted.push({ action: inputs.action.value, ref: inputs.ref.value, before: inputs.before.value }),
  };
  const section = { classList: classList(), closest: sel => (sel === '#docket' ? section : null) };
  const heading = { closest: sel => (sel === '#docket' ? section : null) };
  const outside = { closest: () => null };
  const idea = { dataset: { docketAdd: 'beta/idea' }, classList: classList() };
  idea.closest = sel => (sel.includes('[data-docket-add]') ? idea : null);
  // A running run off the docket: its row sits in the section's
  // .docket-others list, above the entries, and drags as an add.
  const othersList = {};
  const other = { dataset: { docketAdd: 'beta/running' }, classList: classList() };
  other.closest = sel => (sel.includes('[data-docket-add]') ? other : sel === '.docket-others' ? othersList : sel === '#docket' ? section : null);
  const rows = refs.map((ref, i) => {
    const row = {
      dataset: { ref },
      classList: classList(),
      getBoundingClientRect: () => ({ top: 100 + i * 40, height: 40 }),
    };
    row.closest = sel => (sel.includes('.docket-row') ? row : sel === '#docket' ? section : null);
    return row;
  });
  const doc = {
    addEventListener: (type, fn) => { listeners[type] = fn; },
    getElementById: id => (id === 'docket-move' ? form : id === 'docket' ? section : null),
    querySelectorAll: sel => {
      if (sel === '.docket-row') return rows;
      if (sel.startsWith('.drop-before')) return [...rows, section].filter(r => r.classList.has('drop-before') || r.classList.has('drop-after') || r.classList.has('drop-target'));
      return [];
    },
  };
  const fire = (type, target, extra = {}) => {
    const ev = { target, preventDefault() { ev.prevented = true; }, ...extra };
    listeners[type](ev);
    return ev;
  };
  return { doc, rows, section, heading, outside, idea, other, submitted, fire };
}

test('a Backlog idea dropped between two entries is added there', () => {
  const { doc, rows, idea, submitted, fire } = stubDoc(['a', 'b']);
  install(doc);
  fire('dragstart', idea, { dataTransfer: { setData() {} } });
  assert.ok(idea.classList.has('dragging'));
  fire('dragover', rows[0], { clientY: 130 });
  assert.ok(rows[1].classList.has('drop-before'));
  fire('drop', rows[0], { clientY: 130 });
  assert.deepEqual(submitted, [{ action: 'add', ref: 'beta/idea', before: 'b' }]);
  fire('dragend', idea, {});
  assert.ok(!idea.classList.has('dragging'));
});

test('an idea dropped on an empty docket is its first entry', () => {
  const { doc, section, idea, submitted, fire } = stubDoc([]);
  install(doc);
  fire('dragstart', idea, {});
  const over = fire('dragover', section, { clientY: 50 });
  assert.ok(over.prevented);
  assert.ok(section.classList.has('drop-target'), 'the empty section shows it takes the drop');
  fire('drop', section, { clientY: 50 });
  assert.deepEqual(submitted, [{ action: 'add', ref: 'beta/idea', before: '' }]);
  assert.ok(!section.classList.has('drop-target'));
});

test('releasing below the last row, over the section but no row, moves to the end', () => {
  const { doc, rows, section, submitted, fire } = stubDoc(['a', 'b', 'c']);
  install(doc);
  fire('dragstart', rows[0], { dataTransfer: { setData() {} } });
  assert.ok(rows[0].classList.has('dragging'));
  const over = fire('dragover', section, { clientY: 230 });
  assert.ok(over.prevented, 'dragover below the last row must allow the drop');
  assert.ok(rows[2].classList.has('drop-after'));
  assert.ok(!rows[2].classList.has('drop-before'));
  const drop = fire('drop', section, { clientY: 230 });
  assert.ok(drop.prevented);
  assert.deepEqual(submitted, [{ action: 'move', ref: 'a', before: '' }]);
  assert.ok(!rows[2].classList.has('drop-after'), 'the indicator clears on drop');
});

test('releasing above the first row, over the heading, moves to the head', () => {
  const { doc, rows, heading, submitted, fire } = stubDoc(['a', 'b', 'c']);
  install(doc);
  fire('dragstart', rows[2], {});
  const over = fire('dragover', heading, { clientY: 60 });
  assert.ok(over.prevented);
  assert.ok(rows[0].classList.has('drop-before'));
  fire('drop', heading, { clientY: 60 });
  assert.deepEqual(submitted, [{ action: 'move', ref: 'c', before: 'a' }]);
});

test('releasing between two rows goes between them; one indicator at a time', () => {
  const { doc, rows, submitted, fire } = stubDoc(['a', 'b', 'c']);
  install(doc);
  fire('dragstart', rows[2], {});
  fire('dragover', rows[0], { clientY: 110 });
  assert.ok(rows[0].classList.has('drop-before'));
  fire('dragover', rows[0], { clientY: 130 });
  assert.ok(!rows[0].classList.has('drop-before'));
  assert.ok(rows[1].classList.has('drop-before'));
  fire('drop', rows[0], { clientY: 130 });
  assert.deepEqual(submitted, [{ action: 'move', ref: 'c', before: 'b' }]);
});

test('a drop back in its own place, outside the section, or with no drag submits nothing', () => {
  const { doc, rows, section, outside, submitted, fire } = stubDoc(['a', 'b', 'c']);
  install(doc);
  fire('drop', section, { clientY: 230 });
  fire('dragstart', rows[0], {});
  const own = fire('dragover', rows[1], { clientY: 135 });
  assert.ok(own.prevented);
  assert.ok(rows.every(r => !r.classList.has('drop-before') && !r.classList.has('drop-after')), 'no indicator for a no-op');
  fire('drop', rows[1], { clientY: 135 });
  fire('dragstart', rows[0], {});
  const away = fire('dragover', outside, { clientY: 500 });
  assert.ok(!away.prevented, 'outside the section the browser refuses the drop');
  fire('drop', outside, { clientY: 500 });
  fire('dragend', rows[0], {});
  fire('drop', section, { clientY: 230 });
  assert.deepEqual(submitted, []);
});

test('an undocketed row released over the undocketed rows, itself included, adds nothing', () => {
  const { doc, rows, other, submitted, fire } = stubDoc(['a', 'b']);
  install(doc);
  fire('dragstart', other, {});
  const over = fire('dragover', other, { clientY: 60 });
  assert.ok(!over.prevented, 'over the undocketed rows the browser refuses the drop');
  assert.ok(rows.every(r => !r.classList.has('drop-before') && !r.classList.has('drop-after')), 'no indicator over the undocketed rows');
  fire('drop', other, { clientY: 60 });
  assert.deepEqual(submitted, []);
  // The same drag carried onto the entries still adds where it lands.
  const onEntry = fire('dragover', rows[0], { clientY: 130 });
  assert.ok(onEntry.prevented);
  fire('drop', rows[0], { clientY: 130 });
  assert.deepEqual(submitted, [{ action: 'add', ref: 'beta/running', before: 'b' }]);
});
