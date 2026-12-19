const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const scripts = Object.fromEntries(['rail', 'diff', 'canvas'].map(name => [
  name, fs.readFileSync(path.join(__dirname, '../static', name + '.js'), 'utf8'),
]));

function events() {
  const handlers = new Map();
  return {
    addEventListener(type, listener) {
      if (!handlers.has(type)) handlers.set(type, []);
      handlers.get(type).push(listener);
    },
    fire(type, target, key) {
      const event = { target, key, preventDefault() {} };
      for (const listener of handlers.get(type) || []) listener(event);
    },
  };
}

function element({ classes = [], dataset = {}, ...props } = {}) {
  const names = new Set(classes);
  return {
    ...events(),
    dataset,
    classList: {
      add: name => names.add(name),
      remove: name => names.delete(name),
      contains: name => names.has(name),
      toggle: (name, on) => on ? names.add(name) : names.delete(name),
    },
    children: [],
    style: {},
    hidden: true,
    getBoundingClientRect: () => ({ top: 0, left: 0, right: 0, bottom: 0 }),
    getClientRects: () => [],
    querySelector: () => null,
    querySelectorAll: () => [],
    closest: () => null,
    appendChild(child) {
      if (!this.children.includes(child)) this.children.push(child);
    },
    prepend(child) { this.children.unshift(child); },
    replaceChildren() { this.children.length = 0; },
    setAttribute() {},
    scrollIntoView() { this.scrolled = true; },
    ...props,
  };
}

// Evaluate the two shipped scripts together. The DOM fixture supplies the
// reader marker and comment data the server renders; the actual rail starts,
// places and activates the card, and the page decides whether to navigate.
function loadPage({ search = '', reader = false, patch = false, placed = false, canvas = false, linked = true } = {}) {
  const route = 'http://moe.test/run/alpha/fix-it/canvas/build/diff';
  const dest = route + '?file=wide.txt&locate=1#comment-1';
  const navigations = [];
  const location = new URL(route + search + '#comment-1');
  location.assign = href => navigations.push(href);
  const passage = element({ dataset: { lines: '1-1' }, textContent: 'passage' });
  const file = element({
    dataset: { f: 'base', oldPath: 'wide.txt' },
    querySelector: selector => selector === '[data-o="1"]' ? passage : null,
    querySelectorAll: selector => selector === '[data-lines]' ? [passage] : [],
  });
  const body = element({
    hasAttribute: name => name === 'data-patch' && patch,
    querySelector: selector => selector === '[data-base-file]' && reader ? file : null,
    querySelectorAll(selector) {
      if (selector === '[data-canvas-file]' && canvas) return [file];
      if (selector === '.diff-file' && (reader || patch)) return [file];
      return [];
    },
  });
  const card = element({
    classes: ['comment'],
    dataset: {
      id: '1', start: '1', end: '1', quote: '',
      ...(canvas ? { file: 'content.md' } :
        placed ? { path: 'wide.txt', side: 'base', row: 'base:o:1' } : {}),
    },
    querySelector: selector => selector === '[data-open-base-file]' && linked ? { href: dest } : null,
  });
  file.dataset.canvasFile = 'content.md';
  const number = element();
  const fileLink = element();
  for (const target of [card, number, fileLink]) {
    target.closest = selector => selector.startsWith('#comment-rail') ? card :
      target === fileLink && selector.startsWith('button, textarea') ? fileLink : null;
  }
  const controls = element();
  const box = element({ querySelector: () => controls });
  const aside = element();
  const layout = element({
    dataset: { run: 'alpha/fix-it', comments: 'closed', stage: 'build' },
    querySelector: selector => selector === '.comment-rail' ? aside : null,
  });
  const list = element();
  if (placed || canvas) list.appendChild(card);
  const page = canvas ? 'canvas' : 'diff';
  const ids = {
    [page + '-layout']: layout, [page + '-body']: body,
    'comment-1': card, 'comment-rail': element({ querySelector: () => list }),
    'comment-box': box, 'comment-box-text': element(), 'comment-add': element(),
  };
  const document = {
    ...events(),
    getElementById: id => ids[id] || null,
    querySelector: () => null,
    querySelectorAll: selector => selector === '.is-shown'
      ? [card, passage].filter(el => el.classList.contains('is-shown')) : [],
    createElement: () => element(),
    createElementNS: () => element(),
  };
  const context = vm.createContext({
    ...events(), document, location, URL, URLSearchParams,
    matchMedia: () => ({ matches: true, ...events() }),
    setTimeout: () => 1, clearTimeout() {}, setInterval() {},
  });
  for (const name of ['rail', page]) vm.runInContext(scripts[name], context, { filename: name + '.js' });
  return { card, passage, number, fileLink, document, layout, navigations, dest };
}

for (const search of ['?file=other.txt&locate=1', '?file=wide.txt&line=5001&window=1&locate=1', '?file=empty']) {
  test('an unplaced startup fragment stays in the reader at ' + search, () => {
    const page = loadPage({ search, reader: true });
    assert.ok(page.card.classList.contains('is-target'));
    assert.deepEqual(page.navigations, []);
    page.document.fire('moe:swapped');
    assert.deepEqual(page.navigations, []);

    page.layout.fire('click', page.card);
    page.layout.fire('click', page.number);
    page.layout.fire('keydown', page.card, 'Enter');
    assert.deepEqual(page.navigations, Array(3).fill(page.dest));

    page.layout.fire('click', page.fileLink);
    assert.equal(page.navigations.length, 3, 'the rendered file link is native');
  });
}

for (const patch of [false, true]) {
  test('a bare Diff fragment follows the link once, with patch = ' + patch, () => {
    const page = loadPage({ patch });
    assert.deepEqual(page.navigations, [page.dest]);
    page.document.fire('moe:swapped');
    assert.deepEqual(page.navigations, [page.dest]);
  });
}

test('an unplaced comment with no link stays local on startup and on activation', () => {
  const page = loadPage({ linked: false });
  page.layout.fire('click', page.card);
  page.layout.fire('keydown', page.card, 'Enter');
  assert.deepEqual(page.navigations, []);
});

test('an unplaced comment at its file link does not navigate to itself on activation', () => {
  const page = loadPage({ search: '?file=wide.txt&locate=1', reader: true });
  page.layout.fire('click', page.card);
  page.layout.fire('keydown', page.card, 'Enter');
  assert.deepEqual(page.navigations, []);
});

for (const canvas of [false, true]) {
  test((canvas ? 'Canvas' : 'Diff') + ' reveals a placed comment on startup and on Enter', () => {
    const page = loadPage({ reader: !canvas, placed: true, canvas, search: '?file=wide.txt&locate=1' });
    for (const activate of [false, true]) {
      if (activate) {
        page.passage.scrolled = false;
        page.passage.classList.remove('is-shown');
        page.layout.fire('keydown', page.card, 'Enter');
      }
      assert.ok(page.passage.scrolled);
      assert.ok(page.passage.classList.contains('is-shown'));
      assert.ok(page.card.classList.contains('is-shown'));
    }
    assert.deepEqual(page.navigations, []);
  });
}

// foldedPage is a writable Diff page over a DOM tree real enough for
// placement: parents, siblings and slots. The textarea takes focus only when
// no folded card hides it, as in a browser, and counts each focus it takes.
function foldedPage({ wide = false, base = false } = {}) {
  const slots = [];
  const node = (props = {}) => {
    const el = Object.defineProperties(element(), Object.getOwnPropertyDescriptors({
      nodeType: 1, hidden: false, parentNode: null,
      get nextElementSibling() {
        const all = this.parentNode.children;
        return all[all.indexOf(this) + 1] || null;
      },
      get parentElement() { return this.parentNode; },
      insert(child, before) {
        child.remove();
        child.parentNode = this;
        this.children.splice(before ? this.children.indexOf(before) : this.children.length, 0, child);
      },
      appendChild(child) { this.insert(child); },
      prepend(child) { this.insert(child, this.children[0]); },
      after(child) { this.parentNode.insert(child, this.nextElementSibling); },
      remove() {
        if (!this.parentNode) return;
        this.parentNode.children.splice(this.parentNode.children.indexOf(this), 1);
        this.parentNode = null;
      },
      contains(other) {
        for (; other; other = other.parentNode) if (other === this) return true;
        return false;
      },
      closest(selector) {
        for (let at = this; at; at = at.parentNode) if (selector.split(', ').some(s => at.is === s || at.also === s)) return at;
        return null;
      },
      hasAttribute: () => false,
    }));
    return Object.assign(el, props);
  };
  const card = (f, path) => {
    const head = node({ is: '.diff-file-head' });
    head.classList.add('diff-file-head');
    const file = node({
      is: '.diff-file', also: 'details', open: true,
      dataset: base ? { f, oldPath: path, path, base: 'c0', blob: 'b0' } : { f, path, status: 'M' },
      hasAttribute: name => base && name === 'data-base-file',
      querySelector: selector => selector === '.diff-file-head' ? head : null,
    });
    file.appendChild(head);
    return { file, head };
  };
  const body = node();
  const first = card('0', 'mod.go'), second = card('1', 'other.go');
  const reader = node({ is: '.diff-reader', querySelector: () => first.file });
  const button = node({ is: '[data-base-comment]' });
  reader.appendChild(button);
  reader.appendChild(first.file);
  body.appendChild(reader);
  body.appendChild(second.file);
  body.querySelectorAll = selector => selector === '.diff-file' ? [first.file, second.file] : [];

  const focused = [];
  const text = node({
    value: '',
    focus(options) {
      const details = this.closest('details');
      if (!details || details.open) focused.push(options);
    },
  });
  const controls = element();
  const box = node({ hidden: true, querySelector: () => controls });
  box.appendChild(text);
  const aside = node();
  aside.appendChild(box);
  const list = node();
  const layout = node({
    dataset: { run: 'alpha/fix-it', comments: 'open' },
    querySelector: selector => selector === '.comment-rail' ? aside : null,
  });
  const add = node(), quote = node(), error = node({ hidden: true });
  const ids = {
    'diff-layout': layout, 'diff-body': body, 'comment-rail': node({ querySelector: () => list }),
    'comment-box': box, 'comment-box-text': text, 'comment-box-quote': quote, 'comment-box-error': error, 'comment-add': add,
  };
  const document = {
    ...events(),
    getElementById: id => ids[id] || null,
    querySelector: () => null,
    querySelectorAll: selector => selector === '.comment-slot' ? slots.filter(slot => slot.parentNode) : [],
    createElement() {
      const el = node();
      Object.defineProperty(el, 'className', { set(name) { el.classList.add(name); if (name === 'comment-slot') slots.push(el); } });
      return el;
    },
    createElementNS: () => node(),
  };
  const context = vm.createContext({
    ...events(), document, location: new URL('http://moe.test/diff' + (base ? '?file=mod.go' : '')), URL, URLSearchParams,
    matchMedia: () => ({ matches: wide, ...events() }), getSelection: () => null,
    setTimeout: () => 1, clearTimeout() {}, setInterval() {},
  });
  for (const name of ['rail', 'diff']) vm.runInContext(scripts[name], context, { filename: name + '.js' });
  return {
    file: first.file, other: second.file, box, text, quote, error, aside, focused,
    place: () => document.fire('moe:swapped'),
    toggled: () => layout.fire('toggle', first.file),
    comment(action) {
      if (action === 'button') { document.fire('click', button); return; }
      document.fire('mouseover', first.head);
      assert.equal(add.hidden, false);
      add.fire('click', add);
    },
  };
}

for (const { base, action } of [{ base: false, action: 'header' }, { base: true, action: 'header' }, { base: true, action: 'button' }]) {
  const name = (base ? 'Base ' : 'patch ') + action;
  test('commenting on a folded file opens its card under the header: ' + name, () => {
    const page = foldedPage({ base });
    page.file.open = page.other.open = false;
    page.comment(action);
    assert.ok(page.file.contains(page.box), 'the box sits in the card');
    assert.equal(page.file.open, true);
    assert.equal(page.focused.length, 1, 'the textarea took focus');
    assert.equal(page.other.open, false, 'another folded card stays folded');
    assert.equal(page.quote.textContent, 'mod.go' + (base ? ' (base)' : '') + ' — the whole file');
  });

  test('commenting on a folded file leaves it folded beside the rail: ' + name, () => {
    const page = foldedPage({ base, wide: true });
    page.file.open = false;
    page.comment(action);
    assert.ok(page.aside.contains(page.box), 'the box sits in the rail');
    assert.equal(page.file.open, false);
    assert.equal(page.focused.length, 1, 'the textarea took focus');
  });
}

test('only a return to the draft reopens a card folded over it', () => {
  const page = foldedPage({ base: true });
  page.comment('button');
  page.text.value = 'half a thought';
  page.file.open = false;
  page.toggled();
  page.place();
  assert.equal(page.file.open, false, 'placement leaves the fold alone');

  page.comment('button');
  assert.equal(page.file.open, true);
  assert.equal(page.focused.length, 2);
  assert.ok(!page.focused[1].preventScroll, 'a newly opened editor may scroll into view');
  assert.equal(page.text.value, 'half a thought');
  assert.match(page.error.textContent, /Save or cancel this draft/);
  assert.equal(page.error.hidden, false);

  page.comment('button');
  assert.equal(page.focused[2].preventScroll, true, 'a visible draft does not jump');
});
