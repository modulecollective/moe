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

// placeLines: block geometry as plain numbers, the shape measureBlocks
// reads off the page. A phone-width paragraph row is 27px; a code row 20px.
const para = (start, end, top, bottom) => ({ start, end, top, bottom, padTop: 0, padBottom: 0, lh: 27, rows: false, drawn: false, below: null });
const between = (marks, from, to) => marks.filter(m => m.n >= from && m.n <= to);

test('placeLines shows a drawn diagram as its first and last line, inside its box', () => {
  // The screenshot's flowchart: lines 70-82 drawn 90px tall, then a blank
  // line and a paragraph of lines 84-88.
  const diagram = { start: 70, end: 82, top: 1000, bottom: 1090, padTop: 6.4, padBottom: 6.4, lh: 20, rows: false, drawn: true, below: null };
  const marks = canvas.placeLines([para(1, 66, 0, 727), diagram, para(84, 88, 1106, 1241)]);
  const own = between(marks, 70, 82);
  assert.deepEqual(own.map(m => m.n), [70, 82]);
  for (const m of own) assert.ok(m.top >= 1000 && m.top + m.h <= 1090, `line ${m.n} at ${m.top}+${m.h} leaves the box`);
  const m84 = marks.find(m => m.n === 84);
  assert.equal(m84.top, 1106, 'the next paragraph starts at its own top');
  const m83 = marks.find(m => m.n === 83);
  assert.ok(m83.top >= 1090 && m83.top + m83.h <= 1106, 'the blank line sits in the gap');
});

test('placeLines shows only the first line of a picture too short for two', () => {
  // Two 14px numbers 12px apart need 26px; this picture is 25px.
  const diagram = { start: 70, end: 82, top: 1000, bottom: 1025, padTop: 6.4, padBottom: 6.4, lh: 20, rows: false, drawn: true, below: null };
  assert.deepEqual(between(canvas.placeLines([diagram]), 70, 82).map(m => m.n), [70]);
});

test('placeLines shows both lines of a table header row, inside the row', () => {
  // A table's header and |---| lines on one rendered row, as measured in
  // Chrome with style.css and canvas.css: too short to centre each number
  // on a row a pitch apart, tall enough for two numbers a pitch apart.
  const header = { start: 3, end: 4, top: 44.6, bottom: 81.9, padTop: 7.4, padBottom: 7.4, lh: 23.55, rows: false, drawn: false, below: null };
  const body = { start: 5, end: 5, top: 81.9, bottom: 119.2, padTop: 7.4, padBottom: 7.4, lh: 23.55, rows: false, drawn: false, below: null };
  const marks = canvas.placeLines([para(1, 1, 0, 27), header, body]);
  const own = between(marks, 3, 4);
  assert.deepEqual(own.map(m => m.n), [3, 4]);
  for (const m of own) assert.ok(m.top >= 44.6 && m.top + m.h <= 81.9 + 1e-9, `line ${m.n} at ${m.top}+${m.h} leaves the row`);
  assert.ok(own[1].top - own[0].top >= 12 - 1e-9, 'the two numbers sit a pitch apart');
  assert.equal(marks.find(m => m.n === 5).top, 81.9 + 7.4, 'the next row keeps its own top');
});

test('placeLines shows the first and last line of a one-row list item', () => {
  // Three source lines rendered as one 27px row.
  const own = canvas.placeLines([para(1, 3, 100, 127)]);
  assert.deepEqual(own.map(m => m.n), [1, 3]);
  for (const m of own) assert.ok(m.top >= 100 && m.top + m.h <= 127, `line ${m.n} at ${m.top}+${m.h} leaves the item`);
  assert.ok(own[1].top - own[0].top >= 12);
});

test('placeLines gives an undrawn code block one number per row', () => {
  // The same lines as a code block: the fences in the padding, 11 code
  // lines as 20px rows. A paragraph of lines 1-68 sits above it.
  const pre = { start: 70, end: 82, top: 1000, bottom: 1000 + 13 + 11 * 20 + 13, padTop: 13, padBottom: 13, lh: 20, rows: true, drawn: false, below: null };
  const own = between(canvas.placeLines([para(1, 68, 0, 68 * 13), pre]), 70, 82);
  assert.deepEqual(own.map(m => m.n), [70, 71, 72, 73, 74, 75, 76, 77, 78, 79, 80, 81, 82]);
  for (let n = 71; n <= 81; n++) assert.equal(own.find(m => m.n === n).top, 1013 + (n - 71) * 20);
});

test('placeLines spreads a paragraph that has room over its rows', () => {
  // 5 source lines wrapped to 7 rows: one number per row from the top.
  const marks = canvas.placeLines([para(1, 5, 100, 100 + 7 * 27)]);
  assert.deepEqual(marks.map(m => [m.n, m.top, m.h]), [[1, 100, 27], [2, 127, 27], [3, 154, 27], [4, 181, 27], [5, 208, 27]]);
});

test('placeLines shows the ends of a block whose lines would stack', () => {
  // 12 hard-wrapped source lines reflowed to 3 rows: 6.75px apart.
  const marks = canvas.placeLines([para(1, 12, 100, 181)]);
  assert.deepEqual(marks.map(m => [m.n, m.top]), [[1, 100], [12, 181 - 27]]);
});

test('placeLines numbers a blank line below a comment card, not across it', () => {
  // Lines 1-2, a comment slot 120px tall under them, blank line 3, lines 4-5.
  const first = Object.assign(para(1, 2, 0, 54), { below: 54 + 120 });
  const marks = canvas.placeLines([first, para(4, 5, 198, 252)]);
  const m3 = marks.find(m => m.n === 3);
  assert.ok(m3.top >= 174 && m3.top + m3.h <= 198, `line 3 at ${m3.top} is beside the card, not the gap`);
  assert.equal(marks.find(m => m.n === 4).top, 198);
});

test('placeLines numbers only the shown rows of a folded gate and still counts past it', () => {
  // The gate fence on lines 70-82: 11 payload lines, 4 shown. The next
  // paragraph starts at line 84.
  const pre = { start: 70, end: 82, top: 1000, bottom: 1000 + 13 + 4 * 20 + 13, padTop: 13, padBottom: 13, lh: 20, rows: true, drawn: false, below: null, shown: 4 };
  const marks = canvas.placeLines([para(1, 68, 0, 68 * 13), pre, para(84, 84, 1140, 1167)]);
  assert.deepEqual(between(marks, 70, 82).map(m => m.n), [70, 71, 72, 73, 74]);
  for (const m of between(marks, 71, 74)) assert.ok(m.top + m.h <= pre.bottom, `line ${m.n} leaves the clipped block`);
  assert.equal(marks.find(m => m.n === 84).top, 1140, 'the count advances past the whole fence');
  // Opened, every row and the closing fence are numbered again.
  const all = canvas.placeLines([{ ...pre, bottom: 1000 + 13 + 11 * 20 + 13, shown: undefined }]);
  assert.deepEqual(between(all, 70, 82).map(m => m.n), [70, 71, 72, 73, 74, 75, 76, 77, 78, 79, 80, 81, 82]);
});

// A small element tree for the gate preview: enough of the DOM for
// gateBlock and installGate.
function node(tag, attrs = {}, ...kids) {
  const classes = new Set((attrs.class || '').split(/\s+/).filter(Boolean));
  const listeners = {};
  const n = {
    tagName: tag.toUpperCase(), attrs: { ...attrs }, children: [], parentElement: null, style: {}, textContent: '', offsetHeight: 20,
    dataset: Object.fromEntries(Object.entries(attrs).filter(([k]) => k.startsWith('data-')).map(([k, v]) => [k.slice(5).replace(/-(\w)/g, (_, x) => x.toUpperCase()), v])),
    get id() { return this.attrs.id || ''; }, set id(v) { this.attrs.id = v; },
    get className() { return Array.from(classes).join(' '); }, set className(v) { classes.clear(); v.split(' ').forEach(c => classes.add(c)); },
    classList: { add: c => classes.add(c), contains: c => classes.has(c), toggle: (c, on) => (on ? classes.add(c) : classes.delete(c)) },
    setAttribute(k, v) { this.attrs[k] = String(v); }, getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; },
    appendChild(c) { c.parentElement = this; this.children.push(c); return c; },
    before(c) { const p = this.parentElement; c.parentElement = p; p.children.splice(p.children.indexOf(this), 0, c); },
    get previousElementSibling() { const p = this.parentElement; const i = p ? p.children.indexOf(this) : -1; return i > 0 ? p.children[i - 1] : null; },
    closest(sel) { const k = sel.slice(1, -1); for (let a = this; a; a = a.parentElement) if (k in a.attrs) return a; return null; },
    querySelectorAll(sel) { const out = []; const walk = e => e.children.forEach(c => { if (sel === 'pre[data-lines]' ? c.tagName === 'PRE' && 'data-lines' in c.attrs : sel === '.gate-toggle' && c.classList.contains('gate-toggle')) out.push(c); walk(c); }); walk(this); return out; },
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; },
    getBoundingClientRect() { return attrs.rect || { top: 0, bottom: 0 }; },
    addEventListener(t, fn) { (listeners[t] ||= []).push(fn); },
    click() { (listeners.click || []).forEach(fn => fn({})); },
  };
  kids.forEach(k => n.appendChild(k));
  return n;
}
function gatePage(range, pres) {
  const file = node('div', { 'data-canvas-file': '' }, node('h2', { rect: { top: 100, bottom: 130 } }), ...pres);
  const body = node('article', { id: 'canvas-body', ...(range ? { 'data-gate-lines': range } : {}) }, file);
  const listeners = {};
  const doc = {
    getElementById: id => (id === 'canvas-body' ? body : [body, ...walkAll(body)].find(e => e.id === id) || null),
    createElement: t => node(t),
    addEventListener: (t, fn) => { (listeners[t] ||= []).push(fn); },
  };
  const style = { lineHeight: '20px', fontSize: '13px', paddingTop: '12px', paddingBottom: '12px', borderTopWidth: '1px', borderBottomWidth: '1px' };
  const win = { getComputedStyle: () => style, addEventListener() {} };
  return { body, file, doc, win, swapped: () => (listeners['moe:swapped'] || []).forEach(fn => fn()) };
}
function walkAll(e) { return e.children.flatMap(c => [c, ...walkAll(c)]); }
const pre = lines => node('pre', { 'data-lines': lines });

test('gateBlock takes only the one code block whose lines are exactly the named range', () => {
  assert.ok(canvas.gateBlock(gatePage('5-11', [pre('5-11')]).body));
  assert.equal(canvas.gateBlock(gatePage('', [pre('5-11')]).body), null, 'no range, no fold');
  assert.equal(canvas.gateBlock(gatePage('5-11', [pre('5-12')]).body), null, 'a different block stays whole');
  assert.equal(canvas.gateBlock(gatePage('5-11', [pre('5-11'), pre('5-11')]).body), null, 'an ambiguous range folds nothing');
  assert.equal(canvas.gateBlock(gatePage('junk', [pre('5-11')]).body), null);
});

test('the gate folds to four rows behind a Show all button and opens, keeps its state across a swap, and unfolds for a comment', () => {
  const g = gatePage('5-17', [pre('5-17')]);
  const api = canvas.installGate(g.doc, g.win);
  let block = g.file.children[2];
  const bar = g.file.children[1];
  const btn = bar.children[0];
  assert.ok(bar.classList.contains('gate-bar') && bar.classList.contains('on-heading'), 'the button sits outside the block, on the heading row');
  assert.equal(btn.attrs['aria-controls'], 'gate-json');
  assert.equal(block.id, 'gate-json');
  assert.equal(btn.attrs['aria-expanded'], 'false');
  assert.equal(btn.textContent, 'Show all 11 lines');
  assert.ok(block.classList.contains('gate-folded'));
  assert.equal(block.style.maxHeight, (12 + 1 + 1 + 4 * 20) + 'px', 'top padding, borders and four rows: the bottom padding drops while folded');
  assert.equal(block.dataset.rowsShown, '4');
  let moved = 0;
  api.onToggle(() => { moved++; });
  btn.click();
  assert.equal(btn.attrs['aria-expanded'], 'true');
  assert.equal(btn.textContent, 'Show less');
  assert.equal(block.style.maxHeight, '');
  assert.equal(block.dataset.rowsShown, undefined);
  assert.equal(moved, 1, 'the rail and gutter move with the block');
  // A live swap renders the block anew; it stays open.
  const fresh = pre('5-17');
  g.file.children.splice(1, 2, fresh); fresh.parentElement = g.file;
  g.swapped();
  assert.ok(!fresh.classList.contains('gate-folded'));
  assert.equal(g.file.children[1].children[0].textContent, 'Show less');
  g.swapped();
  assert.equal(g.file.children.filter(c => c.classList.contains('gate-bar')).length, 1, 'one button however many swaps');
  // Folded again, a comment shown on it opens it; another block does not.
  g.file.children[1].children[0].click();
  block = g.file.children[2];
  assert.ok(block.classList.contains('gate-folded'));
  api.unfold(g.file.children[0]);
  assert.ok(block.classList.contains('gate-folded'));
  api.unfold(block);
  assert.ok(!block.classList.contains('gate-folded'));
  assert.equal(moved, 3);
});
