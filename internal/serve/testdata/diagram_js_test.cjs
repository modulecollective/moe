// diagram.js's pure parts and its drawing loop, on a hand-rolled DOM stub
// and a fake Mermaid.
const test = require('node:test');
const assert = require('node:assert/strict');
const d = require('../static/diagram.js');

// A minimal element: children, a class list, a dataset, text.
class El {
  constructor(tag, opts = {}) {
    this.tagName = tag.toUpperCase(); this.children = []; this.parent = null;
    this.dataset = Object.assign({}, opts.dataset || {}); this.text = opts.text || '';
    this.classes = new Set(); this.hidden = false; this.id = opts.id || '';
    this.attrs = opts.attrs || {};
    const self = this;
    this.classList = {
      add: c => self.classes.add(c), remove: c => self.classes.delete(c), contains: c => self.classes.has(c),
    };
    for (const c of opts.children || []) this.append(c);
  }
  set className(v) { this.classes = new Set(v.split(' ')); }
  get className() { return Array.from(this.classes).join(' '); }
  get firstChild() { return this.children[0] || null; }
  get textContent() { return this.text + this.children.map(c => c.textContent).join(''); }
  set textContent(v) { this.text = v; this.children = []; }
  append(c) { c.parent = this; this.children.push(c); }
  insertBefore(c, ref) { c.parent = this; const i = ref ? this.children.indexOf(ref) : -1; if (i < 0) this.children.push(c); else this.children.splice(i, 0, c); }
  remove() { if (this.parent) this.parent.children = this.parent.children.filter(c => c !== this); this.parent = null; }
  walk() { return this.children.flatMap(c => [c, ...c.walk()]); }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  querySelectorAll(sel) {
    if (sel === 'code') return this.walk().filter(e => e.tagName === 'CODE');
    if (sel.startsWith(':scope >')) return this.children.filter(c => c.classes.has('diagram-img') || c.classes.has('diagram-error'));
    if (sel === 'pre[data-diagram="mermaid"]') return this.walk().filter(e => e.tagName === 'PRE' && e.dataset.diagram === 'mermaid');
    return [];
  }
}
function mermaidBlock(source) {
  return new El('pre', { dataset: { diagram: 'mermaid', lines: '3-6' }, children: [new El('code', { text: source })] });
}
function page(theme, ...blocks) {
  const body = new El('body', { children: blocks });
  const events = [];
  const doc = {
    documentElement: { dataset: { theme } }, body,
    querySelectorAll: sel => body.querySelectorAll(sel),
    createElement: tag => new El(tag),
    getElementById: id => body.walk().find(e => e.id === id) || null,
    dispatchEvent: e => events.push(e.type),
  };
  return { doc, body, events };
}
function CustomEvent(type) { this.type = type; }
function fakeMermaid() {
  const m = { renders: [], configs: [] };
  m.initialize = c => m.configs.push(c);
  m.render = async (id, source) => {
    m.renders.push(source);
    if (source.includes('BROKEN')) throw new Error('Parse error on line 2: unexpected BROKEN');
    return { svg: `<svg id="${id}" width="100%" xmlns="http://www.w3.org/2000/svg" style="max-width: 120px;" viewBox="0 0 120.5 40"><text>${source.length}</text></svg>` };
  };
  return m;
}

test('themeOf maps the page theme; keyOf separates theme and source', () => {
  assert.equal(d.themeOf('dark'), 'dark');
  assert.equal(d.themeOf('light'), 'default');
  assert.equal(d.themeOf(undefined), 'default');
  assert.notEqual(d.keyOf('graph TD', 'dark'), d.keyOf('graph TD', 'default'));
  assert.notEqual(d.keyOf('a', 'dark'), d.keyOf('b', 'dark'));
  assert.equal(d.keyOf('a', 'dark'), d.keyOf('a', 'dark'));
});

test('config is strict with plain SVG labels and no error picture', () => {
  const c = d.config('dark');
  assert.equal(c.securityLevel, 'strict');
  assert.equal(c.htmlLabels, false);
  assert.equal(c.flowchart.htmlLabels, false);
  assert.equal(c.startOnLoad, false);
  assert.equal(c.suppressErrorRendering, true);
  assert.equal(c.theme, 'dark');
});

test('sized gives the root its viewBox size and drops the 100% width', () => {
  const s = d.sized('<svg id="x" width="100%" xmlns="http://www.w3.org/2000/svg" style="max-width: 120px;" viewBox="0 0 120.5 40"><g width="3"/></svg>');
  assert.equal(s.width, 121);
  assert.equal(s.height, 40);
  assert.match(s.svg, /^<svg width="121" height="40" id="x" xmlns="http:\/\/www.w3.org\/2000\/svg" viewBox="0 0 120.5 40">/);
  assert.match(s.svg, /<g width="3"\/>/, 'only the root tag changes');
  const none = d.sized('<svg width="100%"></svg>');
  assert.equal(none.width, null);
  assert.equal(none.svg, '<svg width="100%"></svg>');
});

test('dataURL encodes the SVG; altOf names the diagram by its first line', () => {
  assert.equal(d.dataURL('<svg>#</svg>'), 'data:image/svg+xml;charset=utf-8,%3Csvg%3E%23%3C%2Fsvg%3E');
  assert.equal(d.altOf('\n  sequenceDiagram\n  A->>B: hi'), 'Diagram: sequenceDiagram');
});

test('plan skips drawn blocks, applies cached drawings and queues the rest', () => {
  const drawn = mermaidBlock('a'); drawn.dataset.diagramKey = d.keyOf('a', 'default');
  const cached = mermaidBlock('b');
  const fresh = mermaidBlock('c');
  const cache = new Map([[d.keyOf('b', 'default'), { url: 'x' }]]);
  const p = d.plan([drawn, cached, fresh], 'default', cache);
  assert.deepEqual(p.apply.map(i => i.block), [cached]);
  assert.deepEqual(p.draw.map(i => i.block), [fresh]);
  // The same drawn block under the other theme is drawn again.
  assert.deepEqual(d.plan([drawn], 'dark', cache).draw.map(i => i.block), [drawn]);
});

test('no marked block: Mermaid is never loaded', async () => {
  const { doc } = page('light', new El('pre', { children: [new El('code', { text: 'x' })] }));
  let loads = 0;
  const dg = d.createDiagrams({ doc, load: async () => { loads++; return fakeMermaid(); }, CustomEvent });
  dg.scan();
  await dg.idle();
  assert.equal(loads, 0);
});

test('a marked block draws as an image, its source kept but hidden', async () => {
  const block = mermaidBlock('flowchart LR\n  A --> B');
  const { doc, events } = page('light', block);
  const m = fakeMermaid();
  const dg = d.createDiagrams({ doc, load: async () => m, CustomEvent });
  dg.scan();
  await dg.idle();
  const img = block.children[0];
  assert.equal(img.tagName, 'IMG');
  assert.ok(img.src.startsWith('data:image/svg+xml;charset=utf-8,'));
  assert.equal(img.width, 121);
  assert.equal(img.alt, 'Diagram: flowchart LR');
  assert.ok(block.classList.contains('diagram-drawn'));
  const code = block.querySelector('code');
  assert.equal(code.hidden, true);
  assert.equal(code.text, 'flowchart LR\n  A --> B', 'the source stays in the block');
  assert.equal(block.dataset.lines, '3-6', 'the anchor stays on the block');
  assert.ok(events.includes('moe:drawn'));
  assert.equal(m.configs[0].theme, 'default');
});

test('a swapped-in copy of a drawn diagram is drawn in the same task from the cache', async () => {
  const first = mermaidBlock('graph TD\n  X --> Y');
  const { doc, body } = page('light', first);
  const m = fakeMermaid();
  const dg = d.createDiagrams({ doc, load: async () => m, CustomEvent });
  dg.scan();
  await dg.idle();
  assert.equal(m.renders.length, 1);
  // live.js replaces the region with fresh server HTML.
  first.remove();
  const fresh = mermaidBlock('graph TD\n  X --> Y');
  body.append(fresh);
  dg.scan();
  assert.equal(fresh.children[0].tagName, 'IMG', 'drawn synchronously, no flash of source');
  assert.equal(m.renders.length, 1, 'not rendered again');
});

test('a parse error shows the source and Mermaid\'s message', async () => {
  const block = mermaidBlock('flowchart LR\n  BROKEN -->');
  const { doc } = page('light', block);
  const dg = d.createDiagrams({ doc, load: async () => fakeMermaid(), CustomEvent });
  dg.scan();
  await dg.idle();
  const note = block.children[0];
  assert.ok(note.classes.has('diagram-error'));
  assert.match(note.textContent, /Parse error on line 2/);
  assert.equal(block.querySelector('code').hidden, false);
  assert.ok(!block.classList.contains('diagram-drawn'));
});

test('Mermaid failing to load leaves every block as source and stops trying', async () => {
  const a = mermaidBlock('graph TD\n A'); const b = mermaidBlock('graph TD\n B');
  const { doc } = page('light', a, b);
  let loads = 0;
  const dg = d.createDiagrams({ doc, load: async () => { loads++; throw new Error('offline'); }, CustomEvent });
  dg.scan();
  await dg.idle();
  dg.scan();
  await dg.idle();
  assert.equal(loads, 1);
  assert.ok(dg.failed());
  for (const blk of [a, b]) {
    assert.equal(blk.children.length, 1, 'only the code');
    assert.equal(blk.querySelector('code').hidden, false);
  }
});

test('flipping the theme redraws in the other theme', async () => {
  const block = mermaidBlock('graph TD\n  A --> B');
  const { doc } = page('light', block);
  const m = fakeMermaid();
  const dg = d.createDiagrams({ doc, load: async () => m, CustomEvent });
  dg.scan();
  await dg.idle();
  doc.documentElement.dataset.theme = 'dark';
  dg.scan();
  await dg.idle();
  assert.equal(m.renders.length, 2);
  assert.equal(m.configs[1].theme, 'dark');
  assert.equal(block.dataset.diagramKey, d.keyOf('graph TD\n  A --> B', 'dark'));
  assert.equal(block.children.filter(c => c.tagName === 'IMG').length, 1, 'one image, not two');
});
