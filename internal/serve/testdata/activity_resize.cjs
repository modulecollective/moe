const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {script, payload, widths, frames} = JSON.parse(readFileSync(0, 'utf8'));

class Element {
  children = [];
  className = '';
  append(child) { this.children.push(child); }
  setAttribute() {}
  replaceWith(next) {
    assert.equal(this, output);
    output = next;
  }
}

const fallback = new Element();
let output = fallback;
let width = 0;
const measure = {getBoundingClientRect: () => ({width: 8})};
const chart = {
  getBoundingClientRect: () => ({width}),
  querySelector: selector => ({
    'script[type="application/json"]': {textContent: payload},
    '.activity-measure': measure,
    '.banner-art': fallback,
  })[selector],
};
const document = {
  querySelector: selector => selector === '.activity-chart' ? chart : null,
  createElement: () => new Element(),
};
let resized;
const observed = [];
class ResizeObserver {
  constructor(callback) { resized = callback; }
  observe(el) { observed.push(el); }
}

const run = new Function('document', 'ResizeObserver', script);
run(document, undefined);
assert.equal(output, fallback, 'unsupported observer keeps fallback');
run(document, ResizeObserver);
assert.equal(output, fallback, 'unmeasurable chart keeps fallback');
assert.deepEqual(observed, [chart, measure]);

for (const [i, columns] of widths.entries()) {
  width = columns * 8;
  const previous = output;
  resized();
  const {cells, caption} = frames[i];
  assert.equal(output.className, 'banner-art');
  const label = output.children.at(-1);
  assert.equal(label.className, 'activity-caption');
  assert.equal(label.textContent, caption);
  if (i > 0 && frames[i - 1].caption === caption) assert.equal(output, previous);
  if (!cells) {
    assert.deepEqual(output.children, [label]);
    continue;
  }
  const [bars] = output.children;
  assert.equal(bars.className, 'activity-bars');
  assert.deepEqual(bars.children.map(column => {
    assert.equal(column.className, 'activity-column');
    return column.children.map(el => el.className ?
      {glyph: el.textContent, class: el.className} : {glyph: el.textContent});
  }), cells);
}
