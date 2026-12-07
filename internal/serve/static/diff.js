// diff.js: the Diff page's half of comments, views and colour; the rail is
// rail.js.
//
// Each row carries its line numbers (data-o on the base side, data-n on
// the run's side) inside a .diff-file section carrying its paths. An added
// or unchanged row is a line of the run's file at its new number; a
// removed row is a line of the base file at its old number. A selection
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
  // base side over the removed rows.
  function rangeAddress(rows) {
    const run = rows.filter(r => r.kind !== 'del' && r.n).map(r => r.n);
    if (run.length) return { side: '', start: Math.min(...run), end: Math.max(...run) };
    const base = rows.filter(r => r.kind === 'del' && r.o).map(r => r.o);
    if (base.length) return { side: 'base', start: Math.min(...base), end: Math.max(...base) };
    return null;
  }
  // rowKey names a row the way the server names a comment's: file index,
  // side (o or n) and line.
  function rowKey(f, side, line) { return f + ':' + (side === 'base' ? 'o' : 'n') + ':' + line; }

  const exported = { splitHighlighted, rangeAddress, rowKey };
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
  function kindOf(cell) { return cell.classList.contains('del') ? 'del' : cell.classList.contains('add') ? 'add' : 'ctx'; }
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
    a.quote = quote || '';
    a.selection = !!quote;
    return a;
  }
  // A file's header bar addresses the file as a whole: lines 0-0, no
  // quote, on the base side only for a deleted file.
  function headOf(node) {
    const el = node && (node.nodeType === 1 ? node : node.parentElement);
    const head = el && el.closest('.diff-file-head');
    return head && body() && body().contains(head) ? head : null;
  }
  function blockOf(node) { return cellOf(node) || headOf(node); }
  function fileAddress(file) {
    const side = file.dataset.status === 'D' ? 'base' : '';
    const path = side ? file.dataset.oldPath : file.dataset.path;
    if (!path) return null;
    return { f: file.dataset.f, row: file.dataset.f + ':file', path, side, start: 0, end: 0, quote: '', selection: false };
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
  function show(li) {
    clearShown();
    if (!li.dataset.path) return;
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
    layout, scope: 'diff', body, blockOf, addressOf, selectionAddress,
    fields: a => ({ path: a.path, side: a.side, start: a.start, end: a.end }),
    addressOfComment, elementFor, spanOf, label, show,
    wide: () => wide.matches && view() === 'inline',
    addLeft(outer) { return body().getBoundingClientRect().right - outer.left - 38; },
  }) : null;

  // ---- the keyboard walk -----------------------------------------------
  let cursor = null; // {file, units, at, from}
  function units(rows) { return Array.from(rows.querySelectorAll('.drow, .dpair')); }
  function paintCursor() {
    for (const el of doc.querySelectorAll('.is-cursor')) el.classList.remove('is-cursor');
    if (!cursor) return;
    const lo = Math.min(cursor.at, cursor.from), hi = Math.max(cursor.at, cursor.from);
    for (let i = lo; i <= hi; i++) cursor.units[i].classList.add('is-cursor');
    const el = cursor.units[cursor.at];
    el.scrollIntoView({ block: 'nearest' });
    if (rail) rail.showAdd(el.getBoundingClientRect(), cursorAddress());
  }
  function cursorAddress() {
    const lo = Math.min(cursor.at, cursor.from), hi = Math.max(cursor.at, cursor.from);
    return addressOfCells(cursor.units.slice(lo, hi + 1).flatMap(cellsOf), '');
  }
  doc.addEventListener('focusin', e => {
    const rows = e.target.classList && e.target.classList.contains('diff-rows') ? e.target : null;
    if (!rows) return;
    if (!cursor || cursor.rows !== rows) {
      const list = units(rows);
      if (!list.length) return;
      cursor = { rows, units: list, at: 0, from: 0 };
    }
    paintCursor();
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
        } else if (kind === 'del') sides.o.push({ tx, own: true });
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
    const params = new URLSearchParams(root.location.search);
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
  function swapIn(fresh, closed) {
    for (const d of fresh.querySelectorAll('details.diff-file')) if (closed.has(d.dataset.path)) d.open = false;
  }
  async function reloadBody(extra) {
    const page = await fetchPage(liveQuery(extra));
    const fresh = page.getElementById('diff-body');
    const old = body();
    if (!fresh || !old) { root.location.reload(); return; }
    swapIn(fresh, closedPaths());
    cursor = null;
    old.replaceWith(doc.importNode(fresh, true));
    const moved = doc.getElementById('diff-moved');
    if (moved) moved.hidden = true;
    decorate(body());
    for (const b of doc.querySelectorAll('[data-diff-view]')) b.setAttribute('aria-pressed', String(b.dataset.diffView === view()));
    if (rail) await rail.refresh();
  }
  doc.addEventListener('click', async e => {
    const viewBtn = e.target.closest && e.target.closest('[data-diff-view]');
    if (viewBtn) {
      const v = viewBtn.dataset.diffView;
      doc.cookie = 'moe-diff-view=' + v + '; path=/; max-age=31536000; samesite=lax';
      if (v !== view()) await reloadBody();
      return;
    }
    const whole = e.target.closest && e.target.closest('[data-diff-whole]');
    if (whole) {
      e.preventDefault();
      const file = whole.closest('.diff-file');
      const href = whole.getAttribute('href');
      const target = new URL(href, root.location.href);
      if (!roomy.matches) target.searchParams.set('view', 'inline');
      const page = await fetchPage(target.pathname + target.search);
      const fresh = Array.from(page.querySelectorAll('.diff-file')).find(d => d.dataset.path === file.dataset.path);
      root.history.replaceState(root.history.state, '', href);
      if (!fresh) { await reloadBody(); return; }
      if (cursor && file.contains(cursor.rows)) cursor = null;
      const node = doc.importNode(fresh, true);
      file.replaceWith(node);
      colourFile(node);
      paintMarks();
      if (rail) rail.place();
      return;
    }
    if (e.target.closest && e.target.closest('[data-diff-refresh]')) await reloadBody();
  });

  // The live refresh swaps the status line and the rail; the body follows
  // only when the identity they carry moves, and never under an open box.
  doc.addEventListener('moe:swapped', () => {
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
    const want = roomy.matches && /(?:^|; )moe-diff-view=split/.test(doc.cookie) ? 'split' : 'inline';
    if (want !== view()) reloadBody().catch(() => {});
  });
  wide.addEventListener('change', () => { if (rail) rail.place(); });

  if (!roomy.matches && view() === 'split') reloadBody().catch(() => {});
  else decorate(body());
  if (rail) rail.start();
})(globalThis);
