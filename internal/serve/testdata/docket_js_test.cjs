const test = require('node:test');
const assert = require('node:assert/strict');
const { dropBefore, moveTarget, dropTarget } = require('../static/docket.js');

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

// The drags these feed, on the Docket and the Backlog, are driven through
// install() on a DOM stub in backlog_js_test.cjs.
