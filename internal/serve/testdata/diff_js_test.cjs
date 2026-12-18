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

// Drive the shipped script with independently controlled body, live status
// and search responses. Fetch can complete even after cancellation.
function diffPage({ storage = memoryStorage(), boxes = [], bodyBoxes = () => [] } = {}) {
  const vm = require('node:vm');
  const address = new URL('https://moe.test/run/p/r/canvas/build/diff?full=one&full=two&view=split');
  const pair = base => base + '..head';
  let active, held = false, body, status;
  const requests = [], timers = new Map();
  let timerID = 0;
  const listeners = () => {
    const handlers = new Map();
    return {
      addEventListener(event, fn) {
        if (!handlers.has(event)) handlers.set(event, []);
        handlers.get(event).push(fn);
      },
      emit(event, detail = {}) { return Promise.all((handlers.get(event) || []).map(fn => fn(detail))); },
    };
  };
  function element({ children = [], ...props } = {}) {
    const attrs = new Map();
    return {
      ...listeners(), ...props, children,
      classList: { add() {} },
      setAttribute(name, value) { attrs.set(name, value); },
      getAttribute(name) { return attrs.get(name); },
      hasAttribute(name) { return attrs.has(name); },
      removeAttribute(name) { attrs.delete(name); },
      appendChild(node) { children.push(node); },
      replaceChildren() { children.length = 0; },
      focus() { active = this; },
      select() {},
      scrollIntoView() {},
      querySelector() { return null; },
      querySelectorAll() { return []; },
    };
  }
  const field = element({ value: '' });
  const form = element({ action: address.origin + address.pathname });
  const results = element({ id: 'diff-find-results', hidden: true });
  const message = element({ textContent: '' });
  const moved = element({ hidden: true });
  const layout = element({ dataset: { comments: 'open' } });
  const views = element();
  const toggle = element(), scroll = element(), opener = element();
  const mainStyle = new Map();
  const main = { style: { setProperty(name, value) { mainStyle.set(name, value); } } };
  const index = element({ dataset: { readRun: 'p/r' }, parentElement: main });
  const addButton = { getBoundingClientRect: () => ({ width: 30 }) };
  const observers = [];
  let railPage, placed = 0;
  const note = element({ hidden: true });
  const win = listeners();
  form.querySelector = () => field;
  form.querySelectorAll = () => form.children.filter(e => e.type === 'hidden').map(e => {
    e.remove = () => form.children.splice(form.children.indexOf(e), 1);
    return e;
  });
  results.querySelectorAll = () => results.children.map(li => li.children[0]);
  index.querySelector = selector => ({
    '.diff-find': form, '.diff-find-results': results, '.diff-find-message': message,
    '.diff-files-toggle': toggle, '.diff-index-scroll': scroll,
  })[selector];
  const makeBody = identity => {
    const cards = bodyBoxes(identity);
    const made = element({ dataset: { identity, view: 'split' }, parentElement: layout, cards, files: [] });
    made.querySelectorAll = selector => selector === 'input[data-read]' ? cards : selector === '.diff-file' ? made.files : [];
    made.getBoundingClientRect = () => ({ right: 800 });
    return made;
  };
  body = makeBody(pair('A'));
  status = element({ dataset: { identity: pair('A') } });
  const doc = {
    ...listeners(),
    getElementById: id => ({
      'diff-layout': layout, 'diff-body': body, 'diff-status': status, 'diff-moved': moved, 'diff-views': views,
      'diff-read-note': note, 'diff-index-scroll': scroll, 'comment-add': addButton,
    })[id],
    querySelector: () => index,
    querySelectorAll: selector => selector === 'input[data-read]' ? boxes.concat(body.cards) : [],
    createElement: () => element(),
    importNode: node => node,
  };
  vm.runInNewContext(fs.readFileSync(require.resolve('../static/diff.js'), 'utf8'), {
    document: doc, location: address, URL, URLSearchParams, AbortController,
    addEventListener: win.addEventListener,
    get localStorage() { if (storage instanceof Error) throw storage; return storage; },
    DOMParser: class { parseFromString(identity) { return { getElementById: () => makeBody(identity) }; } },
    ResizeObserver: class {
      constructor(fn) { this.fn = fn; }
      observe(el) { observers.push([el, this.fn]); }
    },
    matchMedia: () => ({ matches: true, addEventListener() {} }),
    getSelection: () => null,
    moeRail: { createRail: made => {
      railPage = made;
      return { isOpen: () => held, start() {}, place() { placed++; }, swapBody: (_, next) => { body = next; }, refresh() {} };
    } },
    setTimeout(fn) { timers.set(++timerID, fn); return timerID; },
    clearTimeout(id) { timers.delete(id); },
    fetch(url, { signal } = {}) {
      const query = new URL(url, address).searchParams;
      return new Promise((resolve, reject) => requests.push({
        query, signal, reject,
        reply: (base, paths, error) => resolve({ ok: true, json: async () => ({ base, paths, error }) }),
        body: (base, head = 'head') => resolve({ ok: true, text: async () => base + '..' + head }),
      }));
    },
  });
  const click = (selector, button) => doc.emit('click', {
    target: { closest: key => key === selector ? button : null },
    preventDefault() {},
  });
  return {
    field, form, results, message, moved, requests, note, doc, win, scroll, mainStyle,
    get rail() { return railPage; },
    get placed() { return placed; },
    get body() { return body; },
    get cards() { return body.cards; },
    resize: el => { for (const [seen, fn] of observers) if (seen === el) fn(); },
    get focus() { return active; },
    opener,
    open: () => click('[data-find-file]', opener),
    close: () => form.emit('keydown', { key: 'Escape', preventDefault() {}, stopPropagation() {} }),
    refreshBody: () => click('[data-diff-refresh]', element()),
    draft: value => { held = value; },
    status: async (base, head = 'head') => {
      status = element({ dataset: { identity: base && base + '..' + head } });
      await doc.emit('moe:swapped');
    },
    get displayed() { return body.dataset.identity; },
    type: async value => { field.value = value; await form.emit('input'); },
    async arrow() { await form.emit('keydown', { target: field, key: 'ArrowDown', preventDefault() {} }); },
    async flush() {
      const pending = Array.from(timers.values());
      timers.clear();
      for (const fn of pending) fn();
      await new Promise(resolve => setImmediate(resolve));
    },
    searches: () => requests.filter(req => req.query.has('find')),
    paths: () => results.children.map(li => li.children[0].textContent),
  };
}

for (const bodyFirst of [true, false]) {
  test('finder reconciles when ' + (bodyFirst ? 'the body' : 'status') + ' arrives first', async () => {
    const page = diffPage();
    await page.open();
    await page.type('two');
    await page.flush();
    page.searches()[0].reply('A', ['two.txt']);
    await page.flush();
    assert.deepEqual(page.paths(), ['two.txt']);
    await page.arrow();
    assert.equal(page.field.getAttribute('aria-activedescendant'), 'diff-find-option-0');

    if (bodyFirst) {
      const refresh = page.refreshBody();
      page.requests.at(-1).body('B');
      await refresh;
    } else {
      await page.status('B');
    }
    assert.deepEqual(page.paths(), []);
    assert.equal(page.field.getAttribute('aria-activedescendant'), undefined);
    assert.equal(page.field.getAttribute('aria-expanded'), 'false');
    assert.match(page.message.textContent, /Waiting/);
    await page.flush();
    assert.equal(page.searches().length, 1);
    assert.equal(page.focus, page.field);
    assert.equal(page.field.value, 'two');
    assert.deepEqual(page.form.children.filter(input => input.name === 'full').map(input => input.value), ['one', 'two']);

    if (bodyFirst) {
      await page.status('B');
    } else {
      page.requests.at(-1).body('B');
    }
    await page.flush();
    await page.status('B');
    await page.flush();
    assert.equal(page.searches().length, 2, 'one search on convergence');
    assert.equal(page.searches().at(-1).query.get('find'), 'two');
    page.searches().at(-1).reply('B', []);
    await page.flush();
    assert.equal(page.message.textContent, 'No matching files.');
    await page.type('moved');
    await page.flush();
    page.searches().at(-1).reply('B', ['moved.txt']);
    await page.flush();
    const link = new URL(page.results.children[0].children[0].href);
    assert.equal(link.searchParams.get('file'), 'moved.txt');
    assert.equal(link.searchParams.get('view'), 'split');
    assert.deepEqual(link.searchParams.getAll('full'), ['one', 'two']);
    await page.status('B', 'next-head');
    page.requests.at(-1).body('B', 'next-head');
    await page.flush();
    assert.equal(page.displayed, 'B..next-head');
    assert.equal(page.searches().length, 3, 'head-only move retains results');
    assert.deepEqual(page.paths(), ['moved.txt']);
  });
}

test('finder drops old replies through a held draft, a return to the same base and dismissal', async () => {
  const page = diffPage();
  await page.open();
  await page.type('two');
  await page.flush();
  const staleMatch = page.searches()[0];
  await page.type('two.txt');
  await page.flush();
  const stale = page.searches()[1];
  page.draft(true);
  await page.status('B');
  assert.equal(page.displayed, 'A..head');
  assert.equal(page.moved.hidden, false);
  assert.match(page.message.textContent, /Refresh/);
  assert.equal(stale.signal.aborted, true);
  await page.flush();
  assert.equal(page.searches().length, 2);
  staleMatch.reply('A', ['Late result from A']);
  await page.flush();
  assert.deepEqual(page.paths(), []);
  assert.match(page.message.textContent, /Refresh/);
  const refresh = page.refreshBody();
  page.requests.at(-1).body('B');
  await refresh;
  await page.flush();
  page.searches().at(-1).reply('A', [], 'Error from another base');
  await page.flush();
  assert.equal(page.message.textContent, '');
  await page.status('A');
  const back = page.refreshBody();
  page.requests.at(-1).body('A');
  await back;
  await page.flush();
  const current = page.searches().at(-1);
  stale.reject(new Error('late A failure'));
  await page.flush();
  assert.equal(page.message.textContent, '');
  current.reply('A', ['two.txt']);
  await page.flush();
  assert.deepEqual(page.paths(), ['two.txt']);
  await page.type('late');
  await page.flush();
  const dismissed = page.searches().at(-1);
  await page.close();
  dismissed.reply('A', ['late.txt']);
  await page.flush();
  assert.equal(dismissed.signal.aborted, true);
  assert.equal(page.focus, page.opener);
  assert.deepEqual(page.paths(), []);
  assert.equal(page.message.textContent, '');
});

// memoryStorage is a localStorage stand-in that records every write.
function memoryStorage({ refuse = false } = {}) {
  const items = new Map();
  const writes = [];
  return {
    items, writes,
    getItem: key => (items.has(key) ? items.get(key) : null),
    setItem(key, value) {
      if (refuse) throw new Error('QuotaExceededError');
      writes.push(['set', key]); items.set(key, String(value));
    },
    removeItem(key) {
      if (refuse) throw new Error('QuotaExceededError');
      writes.push(['remove', key]); items.delete(key);
    },
  };
}

// readBox is a row's or card's Read box inside its hidden label, as the
// server renders it.
function readBox(id) {
  const label = { hidden: true };
  const box = { dataset: { read: id }, checked: false, defaultChecked: false, parentElement: label };
  box.closest = selector => (selector === 'input[data-read]' ? box : null);
  return box;
}

test('Read marks: only a toggle writes, per run and row revision, and a refresh restores them', async () => {
  const storage = memoryStorage();
  storage.items.set('moe-read:1:p/r:kept', '1');
  storage.items.set('moe-read:1:other/run:fresh', '1');
  const kept = readBox('kept'), fresh = readBox('fresh');
  const page = diffPage({ storage, boxes: [kept, fresh] });
  assert.equal(kept.parentElement.hidden, false, 'boxes show once storage works');
  assert.equal(page.note.hidden, true);
  assert.deepEqual([kept.checked, kept.defaultChecked], [true, true], 'a saved mark restores on load');
  assert.equal(fresh.checked, false, 'a mark from another run does not apply');

  // Clicks, the finder, a live swap and a back-forward restore write nothing.
  await page.open();
  await page.type('two');
  await page.flush();
  await page.status('A');
  await page.win.emit('pageshow', { persisted: true });
  await page.doc.emit('change', { target: { closest: () => null } });
  assert.deepEqual(storage.writes, []);
  const fetches = page.requests.length;

  fresh.checked = true;
  await page.doc.emit('change', { target: fresh });
  assert.deepEqual(storage.writes, [['set', 'moe-read:1:p/r:fresh']]);
  assert.equal(fresh.defaultChecked, true, 'defaultChecked follows so live.js still swaps the list');
  kept.checked = false;
  await page.doc.emit('change', { target: kept });
  assert.equal(storage.items.has('moe-read:1:p/r:kept'), false, 'unchecking removes the key');
  assert.equal(page.requests.length, fetches, 'a toggle sends nothing to the server');

  // A live swap brings new boxes for the same and different revisions.
  const again = readBox('fresh'), changed = readBox('fresh-but-changed');
  page.doc.querySelectorAll = selector => (selector === 'input[data-read]' ? [changed, again] : []);
  await page.status('A');
  assert.deepEqual([again.checked, again.defaultChecked, changed.checked], [true, true, false]);
  assert.deepEqual([again.parentElement.hidden, changed.parentElement.hidden], [false, false]);
});

for (const [name, storage] of [['denied', new Error('SecurityError')], ['refusing writes', memoryStorage({ refuse: true })]]) {
  test('Read marks with storage ' + name + ' claim no save and keep the page usable', async () => {
    const box = readBox('row');
    const page = diffPage({ storage, boxes: [box] });
    if (storage instanceof Error) {
      assert.equal(box.parentElement.hidden, true, 'no inert box without storage');
      assert.equal(page.note.hidden, false);
      return;
    }
    assert.equal(box.parentElement.hidden, false);
    box.checked = true;
    await page.doc.emit('change', { target: box });
    assert.deepEqual([box.checked, box.defaultChecked, box.parentElement.hidden, page.note.hidden], [false, false, true, false]);
    await page.open();
    await page.type('two');
    await page.flush();
    assert.equal(page.searches().length, 1, 'the finder still works');
  });
}

// states is what a box shows: [checked, defaultChecked, hidden].
const states = box => [box.checked, box.defaultChecked, box.parentElement.hidden];
const READ = [true, true, false], UNREAD = [false, false, false], HIDDEN = [false, false, true];

test('A row and its card share one mark, in both directions, at one write each', async () => {
  const storage = memoryStorage();
  const row = readBox('one'), other = readBox('two');
  const page = diffPage({ storage, boxes: [row, other], bodyBoxes: () => [readBox('one'), readBox('two')] });
  const [card, otherCard] = page.cards;
  assert.deepEqual([row, card].map(states), [UNREAD, UNREAD]);
  const fetches = page.requests.length;

  card.checked = true;
  await page.doc.emit('change', { target: card });
  assert.deepEqual([row, card].map(states), [READ, READ], 'the card marks the row');
  assert.deepEqual([other, otherCard].map(states), [UNREAD, UNREAD], 'and no other file');
  row.checked = false;
  await page.doc.emit('change', { target: row });
  assert.deepEqual([row, card].map(states), [UNREAD, UNREAD], 'the row clears the card');
  assert.deepEqual(storage.writes, [['set', 'moe-read:1:p/r:one'], ['remove', 'moe-read:1:p/r:one']]);
  assert.equal(page.requests.length, fetches, 'no toggle reaches the server');
});

test('A replaced body repaints from storage with no live event, and a held card keeps its own revision', async () => {
  const storage = memoryStorage();
  storage.items.set('moe-read:1:p/r:A-file', '1');
  const boxes = [readBox('A-file')];
  const page = diffPage({ storage, boxes, bodyBoxes: identity => [readBox(identity[0] + '-file')] });
  assert.deepEqual([boxes[0], page.cards[0]].map(states), [READ, READ], 'both restore on load');

  const same = page.cards[0];
  const again = page.refreshBody();
  page.requests.at(-1).body('A');
  await again;
  assert.notEqual(page.cards[0], same);
  assert.deepEqual(states(page.cards[0]), READ, 'the new card restores by itself');

  // An open draft holds the old card while Files moves to a new revision.
  page.draft(true);
  boxes[0] = readBox('B-file');
  await page.status('B');
  const row = boxes[0], held = page.cards[0];
  assert.deepEqual([row, held].map(states), [UNREAD, READ]);
  row.checked = true;
  await page.doc.emit('change', { target: row });
  held.checked = false;
  await page.doc.emit('change', { target: held });
  assert.deepEqual([row, held].map(states), [READ, UNREAD], 'each revision keeps its own mark');

  const refresh = page.refreshBody();
  page.requests.at(-1).body('B');
  await refresh;
  assert.deepEqual([row, page.cards[0]].map(states), [READ, READ]);
  assert.deepEqual(storage.writes, [['set', 'moe-read:1:p/r:B-file'], ['remove', 'moe-read:1:p/r:A-file']]);

  // The back-forward cache can restore boxes another page has changed.
  storage.items.delete('moe-read:1:p/r:B-file');
  await page.win.emit('pageshow', { persisted: true });
  assert.deepEqual([row, page.cards[0]].map(states), [UNREAD, UNREAD]);
});

test('Storage failing on load, on a toggle or under a new body hides every eye', async () => {
  const boxes = () => [readBox('one'), readBox('two')];
  const denied = diffPage({ storage: new Error('SecurityError'), boxes: boxes(), bodyBoxes: boxes });
  assert.deepEqual(denied.cards.map(states), [HIDDEN, HIDDEN]);
  assert.equal(denied.note.hidden, false);

  const rows = boxes();
  const refusing = diffPage({ storage: memoryStorage({ refuse: true }), boxes: rows, bodyBoxes: boxes });
  const [card] = refusing.cards;
  assert.deepEqual(states(card), UNREAD);
  card.checked = true;
  await refusing.doc.emit('change', { target: card });
  assert.deepEqual(rows.concat(refusing.cards).map(states), [HIDDEN, HIDDEN, HIDDEN, HIDDEN]);
  assert.equal(refusing.note.hidden, false);

  // Reads that stop working partway through a replacement's boxes.
  const storage = memoryStorage();
  const shown = boxes();
  const page = diffPage({ storage, boxes: shown, bodyBoxes: boxes });
  const read = storage.getItem;
  let left = 1;
  storage.getItem = key => { if (left-- > 0) return read(key); throw new Error('SecurityError'); };
  const refresh = page.refreshBody();
  page.requests.at(-1).body('A');
  await refresh;
  assert.deepEqual(shown.concat(page.cards).map(states), [HIDDEN, HIDDEN, HIDDEN, HIDDEN]);
  assert.equal(page.note.hidden, false);
});

test('The Files scrollbar insets the cards, and folding Files keeps the last width', () => {
  const page = diffPage();
  const size = (offsetWidth, clientWidth, hidden = false) => {
    Object.assign(page.scroll, { offsetWidth, clientWidth, hidden });
    page.resize(page.scroll);
    return page.mainStyle.get('--files-scrollbar');
  };
  assert.equal(size(700, 700), undefined, 'the stylesheet starts at none');
  const before = page.placed;
  assert.equal(size(700, 690), '10px');
  assert.equal(page.placed, before + 1, 'comments follow a header that rewraps');
  assert.equal(size(0, 0, true), '10px');
  assert.equal(size(700, 700), '0px');
});

test('The whole-file button sits left of a visible eye, and every other address keeps its place', () => {
  const page = diffPage();
  let eye = { getBoundingClientRect: () => ({ left: 700 }) };
  const head = { querySelector: selector => (selector === '.diff-read:not([hidden])' ? eye : null) };
  page.body.files.push({ dataset: { f: '0', path: 'a.go' }, querySelector: () => head });
  const outer = { left: 100 };
  const whole = { row: '0:file', path: 'a.go', side: '', start: 0, end: 0 };
  assert.equal(page.rail.addLeft(outer, whole), 700 - 100 - 30 - 4);
  assert.equal(page.rail.addLeft(outer, Object.assign({}, whole, { row: '0:n:3', start: 3, end: 3 })), 800 - 100 - 38);
  eye = null;
  assert.equal(page.rail.addLeft(outer, whole), 800 - 100 - 38, 'a header with no eye');
});
