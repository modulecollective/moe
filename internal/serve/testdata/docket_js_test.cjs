const test = require('node:test');
const assert = require('node:assert/strict');
const { moveTarget, install } = require('../static/docket.js');

test('a drop names the entry the dragged one now goes before, or the end', () => {
  const refs = ['a/1', 'a/2', 'b/1', 'c/1'];
  assert.equal(moveTarget(refs, 'c/1', 'a/1', true), 'a/1');
  assert.equal(moveTarget(refs, 'a/1', 'b/1', false), 'c/1');
  assert.equal(moveTarget(refs, 'a/1', 'c/1', false), '');
  assert.equal(moveTarget(refs, 'b/1', 'a/2', true), 'a/2');
});

test('a drop that leaves the order unchanged posts nothing', () => {
  const refs = ['a/1', 'a/2', 'b/1'];
  assert.equal(moveTarget(refs, 'a/2', 'a/2', true), null);
  assert.equal(moveTarget(refs, 'a/2', 'b/1', true), null);
  assert.equal(moveTarget(refs, 'a/2', 'a/1', false), null);
  assert.equal(moveTarget(refs, 'a/2', 'ghost/1', true), null);
});

// A hand-rolled document: rows with data-ref, a hidden move form whose
// inputs record their values, and delegated listeners the script installs.
function stubDoc(refs) {
  const listeners = {};
  const submitted = [];
  const inputs = { ref: { value: '' }, before: { value: '' } };
  const form = {
    querySelector: sel => inputs[/name="(\w+)"/.exec(sel)[1]],
    submit: () => submitted.push({ ref: inputs.ref.value, before: inputs.before.value }),
  };
  const rows = refs.map((ref, i) => {
    const classes = new Set();
    const row = {
      dataset: { ref },
      classList: { add: c => classes.add(c), remove: c => classes.delete(c), has: c => classes.has(c) },
      getBoundingClientRect: () => ({ top: i * 40, height: 40 }),
    };
    row.closest = sel => (sel === '.docket-row' ? row : null);
    return row;
  });
  const doc = {
    addEventListener: (type, fn) => { listeners[type] = fn; },
    getElementById: id => (id === 'docket-move' ? form : null),
    querySelectorAll: sel => (sel === '.docket-row' ? rows : sel === '.docket-row.drop-before' ? rows.filter(r => r.classList.has('drop-before')) : []),
  };
  const fire = (type, row, extra = {}) => {
    const ev = { target: row, preventDefault() { ev.prevented = true; }, ...extra };
    listeners[type](ev);
    return ev;
  };
  return { doc, rows, submitted, fire };
}

test('dragging a row onto another submits the move form once', () => {
  const { doc, rows, submitted, fire } = stubDoc(['a/1', 'a/2', 'b/1']);
  install(doc);
  fire('dragstart', rows[2], { dataTransfer: { setData() {} } });
  assert.ok(rows[2].classList.has('dragging'));
  const over = fire('dragover', rows[0]);
  assert.ok(over.prevented, 'dragover must allow the drop');
  assert.ok(rows[0].classList.has('drop-before'));
  const drop = fire('drop', rows[0], { clientY: 5 });
  assert.ok(drop.prevented);
  assert.deepEqual(submitted, [{ ref: 'b/1', before: 'a/1' }]);
  assert.ok(!rows[0].classList.has('drop-before'));
});

test('a drop on the lower half of the last row moves to the end', () => {
  const { doc, rows, submitted, fire } = stubDoc(['a/1', 'a/2', 'b/1']);
  install(doc);
  fire('dragstart', rows[0], {});
  fire('drop', rows[2], { clientY: 100 });
  assert.deepEqual(submitted, [{ ref: 'a/1', before: '' }]);
});

test('a drop back where it started, or with no drag, submits nothing', () => {
  const { doc, rows, submitted, fire } = stubDoc(['a/1', 'a/2']);
  install(doc);
  fire('drop', rows[1], { clientY: 50 });
  fire('dragstart', rows[1], {});
  fire('drop', rows[1], { clientY: 50 });
  fire('dragstart', rows[0], {});
  fire('dragend', rows[0], {});
  fire('drop', rows[1], { clientY: 60 });
  assert.deepEqual(submitted, []);
});
