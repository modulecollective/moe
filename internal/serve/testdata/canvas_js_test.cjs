// canvas.js's pure parts: block choice, stacking, keys.
const test = require('node:test');
const assert = require('node:assert/strict');
const canvas = require('../static/canvas.js');

test('parseLines reads a data-lines range and nothing else', () => {
  assert.deepEqual(canvas.parseLines('12-14'), [12, 14]);
  assert.equal(canvas.parseLines('12'), null);
  assert.equal(canvas.parseLines(undefined), null);
});

test('plainWords drops markdown marks and folds whitespace', () => {
  assert.equal(canvas.plainWords('  **The** `cache`\n expires  '), 'The cache expires');
});

const blocks = [
  { start: 1, end: 1, text: 'Design' },
  { start: 3, end: 4, text: 'The cache expires hourly.' },
  { start: 6, end: 6, text: 'Risks' },
  { start: 8, end: 8, text: 'The cache expires hourly.' },
];

test('pickBlock follows the quote to the nearest block that still holds it', () => {
  assert.equal(canvas.pickBlock(blocks, 3, 'expires hourly'), 1);
  // The same text twice: the block nearest the recorded lines wins, so a
  // comment stays beside its passage after an insertion above it.
  assert.equal(canvas.pickBlock(blocks, 9, 'expires hourly'), 3);
});

test('pickBlock falls back to the lines when the quote is gone', () => {
  assert.equal(canvas.pickBlock(blocks, 6, 'text that was rewritten'), 2);
  assert.equal(canvas.pickBlock(blocks, 5, 'gone'), 1, 'between blocks: the last one starting before');
  assert.equal(canvas.pickBlock(blocks, 99, 'gone'), 3);
  assert.equal(canvas.pickBlock([], 3, 'x'), -1);
});

test('stackTops keeps each card at its block unless the one above overlaps', () => {
  const tops = canvas.stackTops([
    { want: 0, height: 50 }, { want: 20, height: 30 }, { want: 200, height: 10 },
  ], 8);
  assert.deepEqual(tops, [0, 58, 200]);
});

test('drafts are kept per run and stage; Ctrl or Cmd with Enter saves', () => {
  assert.equal(canvas.draftKey('alpha/fix-it', 'design'), 'moe-comment-draft:alpha/fix-it:design');
  assert.notEqual(canvas.draftKey('alpha/fix-it', 'design'), canvas.draftKey('alpha/fix-it', 'build'));
  assert.ok(canvas.saveKey({ key: 'Enter', ctrlKey: true }));
  assert.ok(canvas.saveKey({ key: 'Enter', metaKey: true }));
  assert.ok(!canvas.saveKey({ key: 'Enter' }));
  assert.ok(!canvas.saveKey({ key: 's', ctrlKey: true }));
});

test('the rail stacks in passage order whatever order comments were made', () => {
  // #9 was made last on the first passage; #4 and #6 sit lower down.
  const order = canvas.railOrder([
    { id: 4, want: 900, height: 120 }, { id: 6, want: 500, height: 100 },
    { id: 9, want: 40, height: 140 }, { id: 3, want: 500, height: 60 },
  ]);
  assert.deepEqual(order.map(o => o.id), [9, 3, 6, 4]);
  assert.deepEqual(canvas.stackTops(order, 8), [40, 500, 568, 900]);
});
