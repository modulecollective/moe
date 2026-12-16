// diff.js's pure parts: splitting coloured HTML by line, the address of a
// run of rows, and the row key the server also writes.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const diff = require('../static/diff.js');

// The vendored highlight.js, loaded as the page loads it.
function hljs() {
  const m = { exports: {} };
  const src = fs.readFileSync(path.join(__dirname, '../static/third_party/highlight-11.12.0.min.js'), 'utf8');
  new Function('module', 'exports', src)(m, m.exports);
  return m.exports;
}
// text is HTML's text content, entities decoded as a browser would.
function text(html) {
  return html.replace(/<[^>]*>/g, '').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&quot;/g, '"').replace(/&#x27;/g, "'").replace(/&amp;/g, '&');
}

test('splitHighlighted keeps each line\'s text and colours a comment spanning lines on each', () => {
  const lines = [
    'func f() {',
    '\t/* a comment',
    '\t   over two lines */',
    '\treturn "x<y"',
    '}',
  ];
  const html = hljs().highlight(lines.join('\n'), { language: 'go', ignoreIllegals: true }).value;
  const out = diff.splitHighlighted(html);
  assert.equal(out.length, lines.length);
  out.forEach((row, i) => assert.equal(text(row), lines[i]));
  for (const i of [1, 2]) assert.match(out[i], /^(<span class="[^"]*">)*.*hljs-comment/s, 'row ' + i + ' is coloured as a comment');
  // Every row's spans balance, so a row is HTML on its own.
  for (const row of out) assert.equal((row.match(/<span /g) || []).length, (row.match(/<\/span>/g) || []).length);
  assert.match(out[0], /hljs-keyword/);
});

test('rangeAddress takes the run side over any added or unchanged row, else the base side', () => {
  assert.deepEqual(diff.rangeAddress([{ kind: 'del', o: 4, n: 0 }, { kind: 'add', o: 0, n: 5 }, { kind: 'ctx', o: 6, n: 7 }]), { side: '', start: 5, end: 7 });
  assert.deepEqual(diff.rangeAddress([{ kind: 'del', o: 4, n: 0 }, { kind: 'del', o: 5, n: 0 }]), { side: 'base', start: 4, end: 5 });
  assert.deepEqual(diff.rangeAddress([{ kind: 'ctx', o: 9, n: 12 }]), { side: '', start: 12, end: 12 });
  assert.equal(diff.rangeAddress([]), null);
});

test('rowKey names a side and line as the server does', () => {
  assert.equal(diff.rowKey('3', '', 58), '3:n:58');
  assert.equal(diff.rowKey('1', 'base', 3), '1:o:3');
});

test('neutral reader rows address the original file', () => {
  assert.deepEqual(diff.rangeAddress([{ kind: 'base', o: 5001 }, { kind: 'base', o: 5002 }]), { side: 'base', start: 5001, end: 5002 });
});
