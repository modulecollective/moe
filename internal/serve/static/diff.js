// diff.js: the Diff page's half of comments, views and colour; the rail is
// rail.js.
//
// Each row carries its line numbers (data-o on the base side, data-n on
// the run's side) inside a .diff-file section carrying its paths. An added
// or unchanged row is a line of the run's file at its new number; a
// removed row and every row in the base reader use the old number. A selection
// inside one row quotes the selection; one across rows takes the run's
// side when it touches any added or unchanged row, else the base side,
// and the writer quotes the lines.
//
// Each file's rows are one tab stop: Up and Down move a cursor, Shift
// extends it, Enter or `c` opens the box on it. The body is refetched only
// when the diff's identity (its pair of commits) moves, and not while the
// box is open. Colour comes from highlight.js, one hunk side at a time;
// within-line marks are CSS highlights over the server's offsets, so a
// row's text stays plain text.
(function (root) {
  'use strict';

  // splitHighlighted cuts highlight.js HTML for several lines into one
  // HTML string per line, closing the spans open at each line end and
  // reopening them on the next, so a string or comment spanning lines is
  // coloured on each.
  function splitHighlighted(html) {
    const lines = [''];
    const open = [];
    const re = /<span class="([^"]*)">|<\/span>|[^<]+/g;
    let m;
    while ((m = re.exec(html))) {
      if (m[1] !== undefined) { open.push(m[1]); lines[lines.length - 1] += m[0]; continue; }
      if (m[0] === '</span>') { open.pop(); lines[lines.length - 1] += m[0]; continue; }
      const parts = m[0].split('\n');
      parts.forEach((part, i) => {
        if (i > 0) {
          lines[lines.length - 1] += '</span>'.repeat(open.length);
          lines.push(open.map(c => '<span class="' + c + '">').join(''));
        }
        lines[lines.length - 1] += part;
      });
    }
    return lines;
  }
  // rangeAddress is the address of a run of rows, each {kind, o, n}: the
  // run's side from the first added or unchanged row to the last, else the
  // base side over removed rows or the base reader's rows.
  function rangeAddress(rows) {
    const run = rows.filter(r => r.kind !== 'del' && r.n).map(r => r.n);
    if (run.length) return { side: '', start: Math.min(...run), end: Math.max(...run) };
    const base = rows.filter(r => (r.kind === 'del' || r.kind === 'base') && r.o).map(r => r.o);
    if (base.length) return { side: 'base', start: Math.min(...base), end: Math.max(...base) };
    return null;
  }
  // rowKey names a row the way the server names a comment's: file index,
  // side (o or n) and line.
  function rowKey(f, side, line) { return f + ':' + (side === 'base' ? 'o' : 'n') + ':' + line; }

  // createReadMarks keeps the Read boxes on the Files rows and the file
  // cards: the operator's own checklist in this browser's storage, one key
  // per run and file revision (the server's data-read), set by checking and
  // removed by unchecking. Nothing else writes one. A row and a card match
  // on that id alone, never on path: under an open draft an old card can
  // sit beside a newer row. paint restores every box in scope from storage,
  // defaultChecked with checked so live.js still swaps the list; without
  // storage every box is hidden and the note shows instead.
  // env: doc, storage() (may throw), run, note.
  function createReadMarks(env) {
    const prefix = 'moe-read:1:' + env.run + ':';
    let store = null;
    try {
      store = env.storage();
      store.getItem(prefix);
    } catch (_) { store = null; }
    const boxesIn = scope => Array.from(scope.querySelectorAll('input[data-read]'));
    function show(box, on) {
      box.checked = box.defaultChecked = on;
      box.parentElement.hidden = !store;
    }
    // refuse hides every box rather than show a mark storage did not keep.
    function refuse(boxes) {
      store = null;
      for (const box of boxes.concat(boxesIn(env.doc))) show(box, false);
      if (env.note) env.note.hidden = false;
    }
    function paint(scope) {
      const boxes = boxesIn(scope);
      try {
        const saved = boxes.map(box => store.getItem(prefix + box.dataset.read) === '1');
        boxes.forEach((box, i) => show(box, saved[i]));
      } catch (_) { refuse(boxes); return; }
      if (env.note) env.note.hidden = !!store;
    }
    // toggle saves box's state once, then shows it on every box for the
    // same revision.
    function toggle(box) {
      const on = box.checked;
      try {
        if (on) store.setItem(prefix + box.dataset.read, '1');
        else store.removeItem(prefix + box.dataset.read);
      } catch (_) { refuse([box]); return false; }
      for (const same of boxesIn(env.doc)) if (same.dataset.read === box.dataset.read) show(same, on);
      return true;
    }
    return { paint, toggle };
  }

  const exported = { splitHighlighted, rangeAddress, rowKey, createReadMarks };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (!root.document) return;

  const doc = root.document;
  const layout = doc.getElementById('diff-layout');
  if (!layout) return;
  const open = layout.dataset.comments === 'open';
  const wide = root.matchMedia('(min-width: 72rem)');
  const roomy = root.matchMedia('(min-width: 64rem)');
  const body = () => doc.getElementById('diff-body');
  const view = () => (body() && body().dataset.view) || 'inline';
  const fileIndex = doc.querySelector('[data-diff-index]');
  const readMarks = fileIndex && createReadMarks({
    doc, run: fileIndex.dataset.readRun, note: doc.getElementById('diff-read-note'), storage: () => root.localStorage,
  });
  const query = () => new URLSearchParams(root.location.search);
  const readerPath = query().get('file');

  // ---- addressing ------------------------------------------------------
  // A unit is what a row of the keyboard walk is: a .drow inline, a .dpair
  // side by side. A cell is what hover and selection address: a .drow, or
  // a non-empty .dcell.
  function cellOf(node) {
    const el = node && (node.nodeType === 1 ? node : node.parentElement);
    const cell = el && el.closest('.drow, .dcell:not(.empty)');
    return cell && body() && body().contains(cell) ? cell : null;
  }
  function unitOf(cell) { return cell.closest('.dpair') || cell; }
  function kindOf(cell) { return cell.classList.contains('base-row') ? 'base' : cell.classList.contains('del') ? 'del' : cell.classList.contains('add') ? 'add' : 'ctx'; }
  function rowOf(cell) { return { kind: kindOf(cell), o: Number(cell.dataset.o) || 0, n: Number(cell.dataset.n) || 0 }; }
  function cellsOf(unit) { return unit.classList.contains('dpair') ? Array.from(unit.querySelectorAll('.dcell:not(.empty)')) : [unit]; }
  function addressOfCells(cells, quote) {
    if (!cells.length) return null;
    const file = cells[0].closest('.diff-file');
    const a = rangeAddress(cells.map(rowOf));
    if (!file || !a) return null;
    a.path = a.side === 'base' ? file.dataset.oldPath : file.dataset.path;
    if (!a.path) return null;
    a.f = file.dataset.f;
    a.row = rowKey(a.f, a.side, a.start);
    if (file.hasAttribute('data-base-file')) Object.assign(a, { base: file.dataset.base, blob: file.dataset.blob });
    a.quote = quote || '';
    a.selection = !!quote;
    return a;
  }
  // A file's header bar addresses the file as a whole: lines 0-0, no
  // quote. Base reader headers and deleted files address the base side.
  function headOf(node) {
    const el = node && (node.nodeType === 1 ? node : node.parentElement);
    const head = el && el.closest('.diff-file-head');
    return head && body() && body().contains(head) ? head : null;
  }
  function blockOf(node) { return cellOf(node) || headOf(node); }
  function fileAddress(file) {
    const baseFile = file.hasAttribute('data-base-file');
    if (baseFile && !file.dataset.blob) return null;
    const side = baseFile || file.dataset.status === 'D' ? 'base' : '';
    const path = side ? file.dataset.oldPath : file.dataset.path;
    if (!path) return null;
    return { f: file.dataset.f, row: file.dataset.f + ':file', path, side, start: 0, end: 0, quote: '', selection: false, base: file.dataset.base, blob: file.dataset.blob };
  }
  function addressOf(el, quote) {
    if (el.classList.contains('diff-file-head')) return fileAddress(el.closest('.diff-file'));
    return addressOfCells([el], quote);
  }
  function selectionAddress(sel) {
    const a = cellOf(sel.anchorNode), f = cellOf(sel.focusNode);
    if (!a || !f) return null;
    const text = sel.toString();
    if (a === f) return text.trim() ? addressOf(a, text.trim()) : null;
    const file = a.closest('.diff-file');
    if (file !== f.closest('.diff-file')) return null;
    const range = sel.getRangeAt(0);
    const cells = Array.from(file.querySelectorAll('.drow, .dcell:not(.empty)')).filter(c => range.intersectsNode(c));
    return addressOfCells(cells, '');
  }
  function fileFor(a) {
    const files = body() ? Array.from(body().querySelectorAll('.diff-file')) : [];
    if (a.row) {
      const f = a.row.split(':')[0];
      const byIndex = files.find(el => el.dataset.f === f);
      if (byIndex && (a.side === 'base' ? byIndex.dataset.oldPath : byIndex.dataset.path) === a.path) return byIndex;
    }
    return files.find(el => (a.side === 'base' ? el.dataset.oldPath : el.dataset.path) === a.path) || null;
  }
  function cellFor(a, line) {
    const file = fileFor(a);
    if (!file) return null;
    return file.querySelector(a.side === 'base' ? '[data-o="' + line + '"]' : '[data-n="' + line + '"]');
  }
  function elementFor(a) {
    if (a.start === 0) {
      const file = fileFor(a);
      return file && file.querySelector('.diff-file-head');
    }
    const cell = cellFor(a, a.start);
    return cell ? unitOf(cell) : null;
  }
  function addressOfComment(li) {
    return { row: li.dataset.row, path: li.dataset.path, side: li.dataset.side || '', start: Number(li.dataset.start), end: Number(li.dataset.end), quote: li.dataset.quote };
  }
  function label(a) {
    if (a.start === 0) return a.path + (a.side === 'base' ? ' (base)' : '') + ' — the whole file';
    const lines = [];
    for (let n = a.start; n <= a.end && lines.length < 6; n++) {
      const cell = cellFor(a, n);
      const tx = cell && cell.querySelector('.tx');
      if (tx) lines.push(tx.textContent);
    }
    return lines.length ? lines.join('\n') : a.path + ' L' + a.start + (a.end !== a.start ? '–' + a.end : '');
  }

  // spanOf is the first and last row a comment covers.
  function spanOf(a) {
    if (a.start === 0) { const head = elementFor(a); return [head, head]; }
    const first = cellFor(a, a.start), last = cellFor(a, a.end) || first;
    return [first && unitOf(first), last && unitOf(last)];
  }

  // ---- showing a comment's lines ---------------------------------------
  // As on the canvas: the rows tint, and the quoted words highlight where
  // the browser can mark a range.
  let shownTimer = 0;
  function clearShown() {
    root.clearTimeout(shownTimer);
    for (const el of doc.querySelectorAll('.is-shown')) el.classList.remove('is-shown');
    if (root.CSS && CSS.highlights) CSS.highlights.delete('comment-quote');
  }
  // quoteRanges finds the quote in the shown rows' text, whitespace
  // collapsed: within one row, or the quote's lines row by row.
  function quoteRanges(cells, quote) {
    const out = [];
    const lines = String(quote || '').split('\n').map(l => l.trim()).filter(Boolean);
    if (!lines.length) return out;
    for (const cell of cells) {
      const tx = cell.querySelector('.tx');
      if (!tx) continue;
      for (const line of lines) {
        const at = tx.textContent.indexOf(line);
        if (at < 0) continue;
        const range = textRange(tx, at, at + line.length);
        if (range) out.push(range);
        break;
      }
    }
    return out;
  }
  function show(li, cause) {
    clearShown();
    if (!li.dataset.path || !li.dataset.row) {
      // The mounted reader already reflects the requested file and window.
      if (cause === 'fragment' && body()?.querySelector('[data-base-file]')) return;
      const link = li.querySelector('[data-open-base-file]');
      if (link && new URL(link.href).search !== root.location.search) root.location.assign(link.href);
      return;
    }
    const a = addressOfComment(li);
    const first = elementFor(a);
    if (!first) return;
    const file = first.closest('details');
    if (file && !file.open) file.open = true;
    const still = root.matchMedia('(prefers-reduced-motion: reduce)').matches;
    first.scrollIntoView({ block: 'center', behavior: still ? 'auto' : 'smooth' });
    li.classList.add('is-shown');
    if (a.start === 0) {
      first.classList.add('is-shown');
      shownTimer = root.setTimeout(clearShown, 4000);
      return;
    }
    const cells = [];
    for (let n = a.start; n <= a.end; n++) {
      const cell = cellFor(a, n);
      if (!cell) continue;
      cells.push(cell);
      unitOf(cell).classList.add('is-shown');
    }
    li.classList.add('is-shown');
    const ranges = quoteRanges(cells, li.dataset.quote);
    if (ranges.length && root.Highlight && CSS.highlights) CSS.highlights.set('comment-quote', new Highlight(...ranges));
    shownTimer = root.setTimeout(clearShown, 4000);
  }

  const rail = open || layout.dataset.comments ? root.moeRail.createRail({
    layout, scope: readerPath === null ? 'diff' : 'diff:file:' + readerPath, body, blockOf, addressOf, selectionAddress,
    fields: a => ({ path: a.path, side: a.side, start: a.start, end: a.end, expect_base: a.base || '', expect_blob: a.blob || '' }),
    tick: worktreeStatus,
    refreshPassage: async a => {
      if (!await reloadBody(true)) return null;
      const file = fileFor(a);
      if (!file || !file.dataset.blob || (a.start && (!cellFor(a, a.start) || !cellFor(a, a.end)))) return null;
      return Object.assign({}, a, { base: file.dataset.base, blob: file.dataset.blob, quote: '', selection: false });
    },
    addressOfComment, elementFor, spanOf, label, show,
    wide: () => wide.matches && (view() === 'inline' || readerPath !== null),
    // A file header's button sits just left of its eye; diff.css keeps
    // that space clear.
    addLeft(outer, address) {
      const head = address.start === 0 && elementFor(address);
      const eye = head && head.querySelector('.diff-read:not([hidden])');
      if (eye) return eye.getBoundingClientRect().left - outer.left - doc.getElementById('comment-add').getBoundingClientRect().width - 4;
      return body().getBoundingClientRect().right - outer.left - 38;
    },
  }) : null;

  // ---- the keyboard walk -----------------------------------------------
  let cursor = null; // {rows, units, at, from, cell}
  function units(rows) { return Array.from(rows.querySelectorAll('.drow, .dpair')); }
  function paintCursor(scroll = true) {
    for (const el of doc.querySelectorAll('.is-cursor')) el.classList.remove('is-cursor');
    if (!cursor) return;
    const lo = Math.min(cursor.at, cursor.from), hi = Math.max(cursor.at, cursor.from);
    for (let i = lo; i <= hi; i++) cursor.units[i].classList.add('is-cursor');
    const el = cursor.units[cursor.at];
    if (scroll) el.scrollIntoView({ block: 'nearest' });
    if (rail) rail.showAdd(el.getBoundingClientRect(), cursorAddress());
  }
  function cursorAddress() {
    if (cursor.cell) return addressOf(cursor.cell);
    const lo = Math.min(cursor.at, cursor.from), hi = Math.max(cursor.at, cursor.from);
    return addressOfCells(cursor.units.slice(lo, hi + 1).flatMap(cellsOf), '');
  }
  function pointCursor(e) {
    const cell = cellOf(e.target);
    if (!cell) return false;
    const rows = cell.closest('.diff-rows');
    const list = cursor && cursor.rows === rows ? cursor.units : units(rows);
    const at = list.indexOf(unitOf(cell));
    if (at < 0) return false;
    cursor = { rows, units: list, at, from: at, cell };
    return true;
  }
  // Pointer focus can enter the keyboard walk before click. Seed it with
  // the addressed cell, including its side in a paired row.
  doc.addEventListener('pointerdown', e => {
    if (e.isPrimary && e.button === 0) pointCursor(e);
  });
  doc.addEventListener('click', e => {
    const selection = root.getSelection();
    if ((!selection || selection.isCollapsed) && pointCursor(e)) paintCursor(false);
  });
  doc.addEventListener('focusin', e => {
    const rows = e.target.classList && e.target.classList.contains('diff-rows') ? e.target : null;
    if (!rows) return;
    if (!cursor || cursor.rows !== rows) {
      const list = units(rows);
      if (!list.length) return;
      cursor = { rows, units: list, at: 0, from: 0 };
    }
    paintCursor(!cursor.cell);
  });
  doc.addEventListener('focusout', e => {
    if (cursor && e.target === cursor.rows && !(e.relatedTarget && e.relatedTarget.closest && e.relatedTarget.closest('#comment-add'))) {
      for (const el of doc.querySelectorAll('.is-cursor')) el.classList.remove('is-cursor');
    }
  });
  doc.addEventListener('keydown', e => {
    if (!cursor || e.target !== cursor.rows || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      cursor.cell = null;
      cursor.at = Math.max(0, Math.min(cursor.units.length - 1, cursor.at + (e.key === 'ArrowDown' ? 1 : -1)));
      if (!e.shiftKey) cursor.from = cursor.at;
      paintCursor();
    } else if ((e.key === 'Enter' || e.key === 'c') && rail) {
      e.preventDefault();
      rail.open(cursorAddress());
    }
  });

  // ---- colour and marks ------------------------------------------------
  function colourFile(file) {
    const hljs = root.hljs;
    const lang = file.dataset.lang;
    if (!hljs || !lang || !hljs.getLanguage(lang)) return;
    for (const hunk of file.querySelectorAll('.diff-hunk')) {
      // Each side is coloured as one text, unchanged lines included, so a
      // construct spanning them parses; a row takes its own side's
      // result. Inline, an unchanged row is the run side's; side by side
      // each cell is its column's.
      const sides = { o: [], n: [] };
      for (const cell of hunk.querySelectorAll('.drow, .dcell:not(.empty)')) {
        const kind = kindOf(cell);
        const tx = cell.querySelector('.tx');
        if (cell.classList.contains('dcell')) {
          (cell.previousElementSibling ? sides.n : sides.o).push({ tx, own: true });
        } else if (kind === 'del' || kind === 'base') sides.o.push({ tx, own: true });
        else if (kind === 'add') sides.n.push({ tx, own: true });
        else { sides.o.push({ tx, own: false }); sides.n.push({ tx, own: true }); }
      }
      for (const items of [sides.o, sides.n]) {
        if (!items.some(it => it.own)) continue;
        let html;
        try { html = hljs.highlight(items.map(it => it.tx.textContent).join('\n'), { language: lang, ignoreIllegals: true }).value; } catch (_) { continue; }
        const lines = splitHighlighted(html);
        if (lines.length !== items.length) continue;
        items.forEach((it, i) => { if (it.own) it.tx.innerHTML = lines[i]; });
      }
    }
  }
  function textRange(el, from, to) {
    const walker = doc.createTreeWalker(el, 4);
    const range = doc.createRange();
    let at = 0, started = false;
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const len = node.nodeValue.length;
      if (!started && from <= at + len) { range.setStart(node, from - at); started = true; }
      if (started && to <= at + len) { range.setEnd(node, to - at); return range; }
      at += len;
    }
    return null;
  }
  function paintMarks() {
    if (!root.Highlight || !root.CSS || !CSS.highlights) return;
    const add = new Highlight(), del = new Highlight();
    for (const tx of doc.querySelectorAll('#diff-body .tx[data-mark]')) {
      const [from, to] = tx.dataset.mark.split(',').map(Number);
      const range = textRange(tx, from, to);
      if (range) (tx.parentElement.classList.contains('del') ? del : add).add(range);
    }
    CSS.highlights.set('diff-mark-add', add);
    CSS.highlights.set('diff-mark-del', del);
  }
  function decorate(scope) {
    for (const file of scope.querySelectorAll('.diff-file')) colourFile(file);
    paintMarks();
  }

  // ---- swapping the body -----------------------------------------------
  function liveQuery(extra) {
    const params = query();
    if (!roomy.matches) params.set('view', 'inline');
    for (const [k, v] of Object.entries(extra || {})) params.set(k, v);
    const q = params.toString();
    return root.location.pathname + (q ? '?' + q : '');
  }
  async function fetchPage(url) {
    const r = await root.fetch(url, { cache: 'no-store' });
    if (!r.ok) throw new Error('HTTP ' + r.status);
    return new DOMParser().parseFromString(await r.text(), 'text/html');
  }
  function closedPaths() {
    return new Set(Array.from(doc.querySelectorAll('#diff-body details.diff-file:not([open])')).map(d => d.dataset.path));
  }
  function replaceValues(target, source, key) {
    target.delete(key);
    for (const value of source.getAll(key)) target.append(key, value);
  }
  function navigationURL(href, params) {
    const target = new URL(href, root.location.href);
    // Each link owns its destination and comment or window selector.
    // Only the view and expanded paths are edited in place.
    for (const key of ['view', 'full']) replaceValues(target.searchParams, params, key);
    return target;
  }
  function syncNavigation() {
    const params = query();
    for (const link of doc.querySelectorAll('#diff-status a, #diff-index-rows .diff-index-row a, [data-diff-navigation], [data-open-base-file], [data-reviewed-diff]')) {
      if (link.getAttribute('href').startsWith('#')) continue;
      link.href = navigationURL(link.href, params);
    }
    for (const link of doc.querySelectorAll('[data-diff-whole]')) {
      const path = link.closest('.diff-file').dataset.path;
      const target = navigationURL(link.href, params);
      target.searchParams.delete('full', path);
      if (!params.getAll('full').includes(path)) target.searchParams.append('full', path);
      link.href = target;
    }
    if (finder) finder.syncNavigation(params);
  }
  function syncView() {
    doc.getElementById('diff-views').hidden = !body().hasAttribute('data-patch');
    for (const b of doc.querySelectorAll('[data-diff-view]')) b.setAttribute('aria-pressed', String(b.dataset.diffView === view()));
  }
  let bodyRequest = 0;
  async function reloadBody(allowMoved = false) {
    const request = ++bodyRequest;
    const url = liveQuery();
    const page = await fetchPage(url);
    if (request !== bodyRequest || url !== liveQuery()) return false;
    const fresh = page.getElementById('diff-body');
    const old = body();
    const moved = doc.getElementById('diff-moved');
    if (!allowMoved && rail && rail.isOpen() && fresh?.dataset.identity !== old?.dataset.identity) {
      moved.hidden = false;
      return false;
    }
    if (!fresh || !old) { root.location.reload(); return false; }
    const closed = closedPaths();
    for (const d of fresh.querySelectorAll('details.diff-file')) if (closed.has(d.dataset.path)) d.open = false;
    cursor = null;
    const node = doc.importNode(fresh, true);
    // Before it goes in: a header is laid out around its visible eye.
    if (readMarks) readMarks.paint(node);
    old.parentElement.dataset.view = fresh.dataset.view;
    if (rail) rail.swapBody(old, node);
    else old.replaceWith(node);
    reconcileFinderBase();
    moved.hidden = true;
    decorate(node);
    syncView();
    syncNavigation();
    if (rail) await rail.refresh();
    return true;
  }
  doc.addEventListener('click', async e => {
    const fileButton = e.target.closest && e.target.closest('[data-base-comment]');
    if (fileButton && rail) {
      e.preventDefault();
      rail.open(fileAddress(fileButton.closest('.diff-reader').querySelector('[data-base-file]')));
      return;
    }
    const viewBtn = e.target.closest && e.target.closest('[data-diff-view]');
    if (viewBtn) {
      const v = viewBtn.dataset.diffView;
      doc.cookie = 'moe-diff-view=' + v + '; path=/; max-age=31536000; samesite=lax';
      const target = new URL(root.location.href);
      target.searchParams.set('view', v);
      root.history.replaceState(root.history.state, '', target);
      syncNavigation();
      await reloadBody();
      return;
    }
    const whole = e.target.closest && e.target.closest('[data-diff-whole]');
    if (whole) {
      if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      const path = whole.closest('.diff-file').dataset.path;
      const target = new URL(whole.href);
      target.hash = root.location.hash;
      root.history.replaceState(root.history.state, '', target);
      syncNavigation();
      const focused = doc.activeElement === whole;
      if (await reloadBody() && focused && doc.activeElement === doc.body) {
        const file = Array.from(body().querySelectorAll('.diff-file')).find(d => d.dataset.path === path);
        file?.querySelector('[data-diff-whole]')?.focus({ preventScroll: true });
      }
      return;
    }
    if (e.target.closest && e.target.closest('[data-diff-refresh]')) await reloadBody(true);
  });

  // Read marks: a toggle is the one write; every list and body the page
  // shows, swapped or restored from the back-forward cache, repaints from
  // storage (reloadBody paints its own).
  if (readMarks) {
    doc.addEventListener('change', e => {
      const box = e.target.closest && e.target.closest('input[data-read]');
      if (box) readMarks.toggle(box);
    });
    root.addEventListener('pageshow', () => readMarks.paint(doc));
    readMarks.paint(doc);
  }

  // The live refresh swaps the status line and the rail; the body follows
  // only when the identity they carry moves, and never under an open box.
  doc.addEventListener('moe:swapped', () => {
    if (readMarks) readMarks.paint(doc);
    reconcileFinderBase();
    syncNavigation();
    const st = doc.getElementById('diff-status');
    const b = body();
    if (!st || !b || st.dataset.identity === b.dataset.identity) return;
    if (rail && rail.isOpen()) {
      const moved = doc.getElementById('diff-moved');
      if (moved) moved.hidden = false;
      return;
    }
    reloadBody().catch(() => {});
  });
  // Below the width two columns fit the page is inline; above it, the
  // cookie's view returns.
  roomy.addEventListener('change', () => {
    const chosen = query().get('view') || (/(?:^|; )moe-diff-view=split/.test(doc.cookie) ? 'split' : 'inline');
    const want = roomy.matches ? chosen : 'inline';
    if (want !== view()) reloadBody().catch(() => {});
  });
  wide.addEventListener('change', () => { if (rail) rail.place(); });

  // The existing visible-page tick also checks working-tree status.
  // Keep its last confirmed warning until a check for this pair succeeds.
  let checking = false;
  async function worktreeStatus() {
    const status = doc.getElementById('diff-status');
    const warning = doc.getElementById('diff-dirty');
    if (checking || !warning || !status || !status.hasAttribute('data-worktree')) return;
    const pair = body().dataset.identity;
    if (status.dataset.identity !== pair) { warning.hidden = true; return; }
    const address = root.location.href;
    checking = true;
    try {
      const response = await root.fetch(liveQuery({ worktree: '1' }), { cache: 'no-store' });
      if (!response.ok) return;
      const result = await response.json();
      if (root.location.href === address && body().dataset.identity === pair && result.pair === pair &&
          doc.getElementById('diff-status').dataset.identity === pair) {
        warning.textContent = result.dirty ? 'Uncommitted changes in the working tree are not shown.' : '';
        warning.hidden = !result.dirty;
      }
    } catch (_) {
      // Status is optional and the page continues to show committed data.
    } finally { checking = false; }
  }

  // A body fetch and a live status swap can arrive in either order.
  function reconcileFinderBase() {
    const statusBase = doc.getElementById('diff-status')?.dataset.identity?.split('..')[0];
    const bodyBase = body()?.dataset.identity?.split('..')[0];
    finder?.setBase(statusBase && statusBase === bodyBase ? statusBase : '');
  }

  function setupFinder(index) {
    if (!index) return null;
    const form = index.querySelector('.diff-find');
    const field = form.querySelector('input[name="file"]');
    const list = index.querySelector('.diff-find-results');
    const message = index.querySelector('.diff-find-message');
    const toggle = index.querySelector('.diff-files-toggle');
    const scroll = index.querySelector('.diff-index-scroll');
    let base = '', opener, timer, request, active = -1, generation = 0;
    let navigation = '';
    form.hidden = true;
    index.classList.add('is-enhanced');
    field.setAttribute('role', 'combobox');
    field.setAttribute('aria-controls', list.id);
    field.setAttribute('aria-autocomplete', 'list');
    field.setAttribute('aria-expanded', 'false');
    list.setAttribute('role', 'listbox');
    function searchURL(params = query()) {
      const url = new URL(form.action);
      for (const key of ['at', 'full', 'view']) replaceValues(url.searchParams, params, key);
      if (params.get('at')) replaceValues(url.searchParams, params, 'comment');
      return url;
    }
    function syncNavigation(params) {
      const url = searchURL(params);
      if (url.href === navigation) return;
      navigation = url.href;
      for (const input of form.querySelectorAll('input[type="hidden"]')) input.remove();
      for (const [name, value] of url.searchParams) {
        const input = doc.createElement('input');
        input.type = 'hidden';
        input.name = name;
        input.value = value;
        form.appendChild(input);
      }
      for (const option of list.querySelectorAll('a')) {
        const target = new URL(url);
        target.searchParams.set('file', option.textContent);
        option.href = target;
      }
    }
    function clear() {
      generation++;
      root.clearTimeout(timer);
      request?.abort();
      request = undefined;
      active = -1;
      list.replaceChildren();
      list.hidden = true;
      field.setAttribute('aria-expanded', 'false');
      field.removeAttribute('aria-activedescendant');
      message.textContent = '';
    }
    function close() {
      clear();
      form.hidden = true;
      if (opener) opener.focus();
    }
    function schedule() {
      clear();
      if (!field.value || form.hidden) return;
      if (!base) {
        message.textContent = rail?.isOpen()
          ? 'Use Refresh to update file suggestions. Exact paths still work.'
          : 'Waiting for the displayed base. Exact paths still work.';
        return;
      }
      const expected = generation;
      const requestedBase = base;
      const query = field.value;
      timer = root.setTimeout(async () => {
        request = new AbortController();
        const target = searchURL();
        target.searchParams.set('find', query);
        try {
          const response = await root.fetch(target, { signal: request.signal, cache: 'no-store' });
          if (!response.ok) throw new Error();
          const result = await response.json();
          if (expected !== generation || form.hidden || result.base !== requestedBase) return;
          if (result.error) { message.textContent = result.error; return; }
          for (const [i, path] of result.paths.entries()) {
            const li = doc.createElement('li');
            li.setAttribute('role', 'presentation');
            const a = doc.createElement('a');
            const href = searchURL();
            href.searchParams.set('file', path);
            a.href = href;
            a.textContent = path;
            a.className = 'mono';
            a.id = 'diff-find-option-' + i;
            a.setAttribute('role', 'option');
            a.setAttribute('aria-selected', 'false');
            a.tabIndex = -1;
            li.appendChild(a);
            list.appendChild(li);
          }
          list.hidden = !result.paths.length;
          field.setAttribute('aria-expanded', String(!list.hidden));
          message.textContent = result.more ? 'More matches. Refine the search.' :
            result.paths.length ? result.paths.length + ' matching files.' : 'No matching files.';
        } catch (_) {
          if (expected === generation && !form.hidden) message.textContent = 'File suggestions are unavailable. Exact paths still work.';
        }
      }, 150);
    }
    doc.addEventListener('click', e => {
      const find = e.target.closest && e.target.closest('[data-find-file]');
      if (find) {
        e.preventDefault();
        opener = find;
        form.hidden = false;
        field.focus();
        field.select();
        schedule();
      }
      if (e.target.closest && e.target.closest('[data-find-close]')) close();
    });
    toggle.addEventListener('click', () => {
      scroll.hidden = !scroll.hidden;
      toggle.setAttribute('aria-expanded', String(!scroll.hidden));
    });
    form.addEventListener('input', schedule);
    form.addEventListener('keydown', e => {
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); close(); return; }
      if (e.target !== field || list.hidden) return;
      const options = Array.from(list.querySelectorAll('[role="option"]'));
      if (e.key === 'Enter' && active >= 0) {
        e.preventDefault();
        root.location.assign(options[active].href);
        return;
      }
      if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
      e.preventDefault();
      active = e.key === 'ArrowDown' ? (active + 1) % options.length : (active < 0 ? options.length - 1 : (active - 1 + options.length) % options.length);
      options.forEach((option, i) => option.setAttribute('aria-selected', String(i === active)));
      field.setAttribute('aria-activedescendant', options[active].id);
      options[active].scrollIntoView({ block: 'nearest' });
    });
    const selected = scroll.querySelector('.is-selected');
    if (selected) scroll.scrollTop = selected.offsetTop - scroll.offsetTop;
    return {
      syncNavigation,
      setBase(value) {
        if (base === value) return;
        base = value;
        schedule();
      },
    };
  }
  const finder = setupFinder(fileIndex);
  reconcileFinderBase();
  syncNavigation();
  // The cards' eyes line up under the Files list's, which a scrollbar
  // shifts left: diff.css insets them by its width. Folding Files keeps the
  // last one.
  if (fileIndex) {
    const scroll = doc.getElementById('diff-index-scroll');
    let scrollbar = 0;
    new ResizeObserver(() => {
      const width = scroll.offsetWidth - scroll.clientWidth;
      if (scroll.hidden || width === scrollbar) return;
      scrollbar = width;
      fileIndex.parentElement.style.setProperty('--files-scrollbar', width + 'px');
      if (rail) rail.place();
    }).observe(scroll);
  }
  if (rail && fileIndex) new ResizeObserver(() => rail.place()).observe(fileIndex);

  if (!roomy.matches && view() === 'split') reloadBody().catch(() => {});
  else decorate(body());
  if (rail) rail.start();
  if (!root.location.hash && (!rail || !rail.isOpen())) {
    const title = doc.getElementById('base-file-title');
    if (title) title.focus();
  }
  worktreeStatus();
})(globalThis);
