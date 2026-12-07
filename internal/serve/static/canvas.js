// canvas.js: the canvas page's half of comments; the rail is rail.js.
//
// Each rendered block carries data-lines (its source lines) inside a
// [data-canvas-file] container, which is the address a comment is written
// against. Hovering or focusing a block, or selecting text inside one,
// shows the rail's one affordance; activating it opens the comment box at
// the block. Drafts are kept per run and stage. This file supplies block
// addressing, the keyboard walk over blocks, showing a comment's passage
// and the line-number gutter. Without script none of this runs and the
// canvas is read-only.
(function (root) {
  'use strict';

  // plainWords drops markdown punctuation and collapses whitespace, the
  // comparison the server's changed-text check makes too.
  function plainWords(s) {
    return String(s || '').replace(/[*_`#|>[\]]/g, '').replace(/\s+/g, ' ').trim();
  }
  // parseLines reads a data-lines value ("12-14") into [start, end].
  function parseLines(v) {
    const m = /^(\d+)-(\d+)$/.exec(v || '');
    return m ? [Number(m[1]), Number(m[2])] : null;
  }
  // pickBlock chooses the block a comment belongs beside: the one whose
  // text still holds the quote, nearest its lines; else the one whose lines
  // hold its start; else the last block that starts before it; else -1.
  // blocks is [{start, end, text}].
  function pickBlock(blocks, start, quote) {
    const q = plainWords(quote);
    let best = -1, bestDist = Infinity;
    if (q) {
      blocks.forEach((b, i) => {
        if (!plainWords(b.text).includes(q) && !q.includes(plainWords(b.text) || '\u0000')) return;
        const d = Math.abs(b.start - start);
        if (d < bestDist) { best = i; bestDist = d; }
      });
      if (best >= 0) return best;
    }
    for (let i = 0; i < blocks.length; i++) if (blocks[i].start <= start && start <= blocks[i].end) return i;
    for (let i = blocks.length - 1; i >= 0; i--) if (blocks[i].start <= start) return i;
    return blocks.length ? 0 : -1;
  }
  // placeLines places every source line of one canvas file in the gutter:
  // [{n, top, h}], tops in the same coordinates as the blocks. blocks is
  // [{start, end, top, bottom, padTop, padBottom, lh, rows, drawn, below}]
  // in source order, measured by the page: rows marks a code block whose
  // lines are its rows, drawn a diagram shown as a picture, below the
  // bottom of a comment slot that follows the block.
  //
  // Rendered text does not keep source lines, so a block's lines are
  // spread over its height, a code block's are its rows, and the blank
  // lines between two blocks are spread over the gap. A picture has no
  // rows, and a block whose lines would sit closer than one number's
  // pitch cannot show each: either shows its first line at its top and
  // its last at its bottom, or only the first when there is no room for
  // both, so no number leaves its block's box. The gap after a block
  // starts below any comment slot under it, so a blank line's number
  // stays beside the gap and not beside the comment.
  const markH = 14, pitch = 12;
  function placeLines(blocks) {
    const marks = [];
    const spread = (from, to, top, bottom) => {
      const count = to - from + 1;
      if (count <= 0) return;
      const step = Math.max(0, bottom - top) / count;
      for (let k = 0; k < count; k++) marks.push({ n: from + k, top: top + k * step + (step - markH) / 2, h: markH });
    };
    let next = 1;
    let floor = blocks.length ? Math.max(0, blocks[0].top - markH) : 0;
    for (const bl of blocks) {
      spread(next, bl.start - 1, floor, bl.top);
      const rowsTop = bl.top + bl.padTop;
      const rowsBottom = bl.bottom - bl.padBottom;
      const count = bl.end - bl.start + 1;
      const step = Math.min(bl.lh, (rowsBottom - rowsTop) / count);
      if (bl.rows) {
        // Fence lines sit in the padding; the code lines are the rows.
        marks.push({ n: bl.start, top: Math.max(bl.top, rowsTop - bl.lh), h: bl.lh });
        for (let n = bl.start + 1; n < bl.end; n++) marks.push({ n, top: rowsTop + (n - bl.start - 1) * bl.lh, h: bl.lh });
        if (bl.end > bl.start) marks.push({ n: bl.end, top: Math.min(bl.bottom - bl.lh, rowsTop + (bl.end - bl.start - 1) * bl.lh), h: bl.lh });
      } else if (bl.drawn || (count > 1 && step < pitch)) {
        // The first number on the first row and the last on the last row
        // when those sit a pitch apart. A shorter box that still holds two
        // numbers a pitch apart (a table's header row, a one-row list
        // item) gets the two a pitch apart, the first as near its row as
        // the box allows. A box too short for two shows the first alone.
        const first = { n: bl.start, top: rowsTop, h: bl.lh };
        const last = rowsBottom - bl.lh;
        if (bl.end === bl.start) marks.push(first);
        else if (last - rowsTop >= pitch) marks.push(first, { n: bl.end, top: last, h: bl.lh });
        else if (bl.bottom - bl.top >= markH + pitch) {
          const top = Math.max(bl.top, Math.min(rowsTop + (bl.lh - markH) / 2, bl.bottom - markH - pitch));
          marks.push({ n: bl.start, top, h: markH }, { n: bl.end, top: top + pitch, h: markH });
        } else marks.push(first);
      } else {
        for (let k = 0; k < count; k++) marks.push({ n: bl.start + k, top: rowsTop + k * step, h: Math.max(step, markH) });
      }
      next = bl.end + 1;
      floor = bl.below > bl.bottom ? bl.below : bl.bottom;
    }
    // Never stack two numbers on each other.
    for (let i = 1; i < marks.length; i++) {
      const min = marks[i - 1].top + Math.min(marks[i - 1].h, markH) - 2;
      if (marks[i].top < min) marks[i].top = min;
    }
    return marks;
  }
  const shared = typeof module !== 'undefined' && module.exports ? require('./rail.js') : root.moeRail;
  const { stackTops, railOrder, draftKey, saveKey } = shared;
  const exported = { plainWords, parseLines, pickBlock, placeLines, stackTops, railOrder, draftKey, saveKey };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (!root.document) return;

  const doc = root.document;
  const layout = doc.getElementById('canvas-layout');
  if (!layout || !layout.dataset.comments) return;
  const stage = layout.dataset.stage;
  const file = layout.dataset.file || '';
  const open = layout.dataset.comments === 'open';
  const wide = root.matchMedia('(min-width: 72rem)');
  const body = () => doc.getElementById('canvas-body');

  function blockOf(node) {
    const el = node && (node.nodeType === 1 ? node : node.parentElement);
    const block = el && el.closest('[data-lines]');
    return block && body() && body().contains(block) ? block : null;
  }
  function addressOf(block, quote) {
    const lines = parseLines(block.dataset.lines);
    const file = block.closest('[data-canvas-file]');
    if (!lines || !file) return null;
    return { file: file.dataset.canvasFile, start: lines[0], end: lines[1], quote: quote || '', selection: !!quote };
  }
  function findBlock(file, start, quote) {
    const container = body() && Array.from(body().querySelectorAll('[data-canvas-file]')).find(c => c.dataset.canvasFile === file);
    if (!container) return null;
    const els = Array.from(container.querySelectorAll('[data-lines]'));
    const i = pickBlock(els.map(el => { const l = parseLines(el.dataset.lines) || [0, 0]; return { start: l[0], end: l[1], text: el.textContent }; }), start, quote);
    return i >= 0 ? els[i] : container;
  }
  function lineText(a) {
    const block = findBlock(a.file, a.start, '');
    return block ? block.textContent.trim().slice(0, 240) : 'Lines ' + a.start + '–' + a.end;
  }

  const rail = shared.createRail({
    layout, scope: file ? stage + '/' + file : stage, body, blockOf, addressOf,
    // A selection inside one block comments on that block, quoting it.
    selectionAddress(sel) {
      const a = blockOf(sel.anchorNode), f = blockOf(sel.focusNode);
      if (!a || a !== f) return null;
      const text = sel.toString().trim();
      return text ? addressOf(a, text) : null;
    },
    fields: a => ({ stage, file: a.file, start: a.start, end: a.end }),
    addressOfComment: li => ({ file: li.dataset.file, start: Number(li.dataset.start), end: Number(li.dataset.end), quote: li.dataset.quote }),
    elementFor: a => findBlock(a.file, a.start, a.quote),
    label: lineText,
    show: showPassage,
    wide: () => wide.matches,
    addLeft(outer) { return Math.min(body().getBoundingClientRect().right, outer.right - 36) - outer.left + 6; },
    afterPlace: numberLines,
  });

  // Keyboard: every block takes focus while comments are open; Enter or
  // `c` on a focused block opens the box.
  function focusable() {
    if (!open || !body()) return;
    for (const b of body().querySelectorAll('[data-lines]')) if (!b.hasAttribute('tabindex')) b.tabIndex = 0;
  }
  doc.addEventListener('focusin', e => {
    const block = blockOf(e.target);
    if (block && e.target === block) rail.showAdd(block.getBoundingClientRect(), addressOf(block));
  });
  doc.addEventListener('keydown', e => {
    const block = blockOf(e.target);
    if (!block || e.target !== block || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === 'Enter' || e.key === 'c') { e.preventDefault(); rail.open(addressOf(block)); }
  });

  // ---- line numbers ---------------------------------------------------
  // Every source line's number, in a quiet gutter left of the prose. An
  // overlay, not text in the blocks: copying, selection quotes and the
  // rail's quote matching never see the numbers. placeLines does the
  // arithmetic; a file in a directory-form canvas counts from 1 again.
  function numberLines() {
    const b = body();
    if (!b) return;
    const old = b.querySelector(':scope > .line-gutter');
    if (old) old.remove();
    const gutter = doc.createElement('div');
    gutter.className = 'line-gutter';
    gutter.setAttribute('aria-hidden', 'true');
    const origin = b.getBoundingClientRect().top;
    const files = b.querySelectorAll('[data-canvas-file]');
    for (const file of (files.length ? files : [b])) {
      for (const m of placeLines(measureBlocks(file, origin))) {
        const n = doc.createElement('span');
        n.textContent = m.n;
        n.dataset.n = m.n;
        n.dataset.file = file.dataset.canvasFile || '';
        n.style.top = m.top + 'px';
        n.style.height = n.style.lineHeight = m.h + 'px';
        gutter.appendChild(n);
      }
    }
    b.appendChild(gutter);
  }
  // measureBlocks reads one canvas file's blocks for placeLines, tops
  // relative to origin.
  function measureBlocks(file, origin) {
    const blocks = [];
    for (const el of file.querySelectorAll('[data-lines]')) {
      const lines = parseLines(el.dataset.lines);
      if (!lines || !el.getClientRects().length) continue;
      const prev = blocks[blocks.length - 1];
      if (prev && lines[0] <= prev.end) continue; // inside a block already placed
      const box = el.tagName === 'TR' && el.firstElementChild ? el.firstElementChild : el;
      const cs = root.getComputedStyle(box);
      const r = el.getBoundingClientRect();
      const slot = el.nextElementSibling;
      const drawn = el.tagName === 'PRE' && el.classList.contains('diagram-drawn');
      blocks.push({
        start: lines[0], end: lines[1], rows: el.tagName === 'PRE' && !drawn, drawn,
        lh: parseFloat(cs.lineHeight) || parseFloat(cs.fontSize) * 1.5,
        top: r.top - origin, bottom: r.bottom - origin,
        padTop: parseFloat(cs.paddingTop) + parseFloat(cs.borderTopWidth),
        padBottom: parseFloat(cs.paddingBottom) + parseFloat(cs.borderBottomWidth),
        below: slot && slot.classList.contains('comment-slot') ? slot.getBoundingClientRect().bottom - origin : null,
      });
    }
    return blocks;
  }

  // ---- showing a comment's passage --------------------------------------
  // Clicking a comment brings its passage into view and marks it: the
  // block, its line numbers, and the quoted words where the browser can
  // highlight a range.
  let shownTimer = 0;
  function clearShown() {
    root.clearTimeout(shownTimer);
    for (const el of doc.querySelectorAll('.is-shown')) el.classList.remove('is-shown');
    if (root.CSS && CSS.highlights) CSS.highlights.delete('comment-quote');
  }
  function showPassage(li) {
    clearShown();
    const block = findBlock(li.dataset.file, Number(li.dataset.start), li.dataset.quote);
    if (!block || block === body()) return;
    const still = root.matchMedia && root.matchMedia('(prefers-reduced-motion: reduce)').matches;
    block.scrollIntoView({ block: 'center', behavior: still ? 'auto' : 'smooth' });
    block.classList.add('is-shown');
    li.classList.add('is-shown');
    const lines = parseLines(block.dataset.lines) || [0, 0];
    const from = Math.min(Number(li.dataset.start), lines[0]), to = Math.max(Number(li.dataset.end), lines[1]);
    for (const n of doc.querySelectorAll('.line-gutter span')) {
      if (n.dataset.file === li.dataset.file && Number(n.dataset.n) >= from && Number(n.dataset.n) <= to) n.classList.add('is-shown');
    }
    const range = quoteRange(block, li.dataset.quote);
    if (range && root.Highlight && CSS.highlights) CSS.highlights.set('comment-quote', new Highlight(range));
    shownTimer = root.setTimeout(clearShown, 4000);
  }
  // quoteRange finds the quoted words in a block's text, ignoring
  // whitespace and markdown marks, as a DOM Range; null when absent.
  function quoteRange(block, quote) {
    const want = plainWords(quote);
    if (!want) return null;
    const flat = [], at = [];
    const walker = doc.createTreeWalker(block, 4);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const text = node.nodeValue;
      for (let i = 0; i < text.length; i++) {
        let c = text[i];
        if (/[*_`#|>[\]]/.test(c)) continue;
        if (/\s/.test(c)) { if (!flat.length || flat[flat.length - 1] === ' ') continue; c = ' '; }
        flat.push(c); at.push([node, i]);
      }
    }
    const i = flat.join('').indexOf(want);
    if (i < 0) return null;
    const range = doc.createRange();
    const a = at[i], z = at[i + want.length - 1];
    range.setStart(a[0], a[1]);
    range.setEnd(z[0], z[1] + 1);
    return range;
  }
  doc.addEventListener('moe:swapped', focusable);
  wide.addEventListener('change', rail.place);
  focusable();
  rail.start();
})(globalThis);
