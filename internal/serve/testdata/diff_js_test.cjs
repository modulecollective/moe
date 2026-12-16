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
function diffPage() {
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
  const toggle = element(), scroll = element(), index = element(), opener = element();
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
  const makeBody = identity => element({ dataset: { identity, view: 'split' }, parentElement: layout });
  body = makeBody(pair('A'));
  status = element({ dataset: { identity: pair('A') } });
  const doc = {
    ...listeners(),
    getElementById: id => ({
      'diff-layout': layout, 'diff-body': body, 'diff-status': status, 'diff-moved': moved, 'diff-views': views,
    })[id],
    querySelector: () => index,
    querySelectorAll: () => [],
    createElement: () => element(),
    importNode: node => node,
  };
  vm.runInNewContext(fs.readFileSync(require.resolve('../static/diff.js'), 'utf8'), {
    document: doc, location: address, URL, URLSearchParams, AbortController,
    DOMParser: class { parseFromString(identity) { return { getElementById: () => makeBody(identity) }; } },
    ResizeObserver: class { observe() {} },
    matchMedia: () => ({ matches: true, addEventListener() {} }),
    getSelection: () => null,
    moeRail: { createRail: () => ({
      isOpen: () => held, start() {}, swapBody: (_, next) => { body = next; }, refresh() {},
    }) },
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
    field, form, results, message, moved, requests,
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
