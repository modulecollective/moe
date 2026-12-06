// canvas.js: comments on the canvas page.
//
// Each rendered block carries data-lines (its source lines) inside a
// [data-canvas-file] container, which is the address a comment is written
// against. Hovering or focusing a block, or selecting text inside one,
// shows one affordance; activating it opens the comment box at the block.
// Ctrl/Cmd-Enter saves: the comment is written to the run's input record
// at once, held. The rail's one Send button releases every held comment to
// the agent. Text in an open box is kept in localStorage per run and stage
// until it is saved or discarded, so a reload restores it.
//
// Wide screens align each comment beside its block in a right-hand rail;
// below that width a comment sits directly under its block. The page
// refetches its live regions (live.js) while visible, so the canvas and the
// rail follow the agent; the box sits outside both regions and is never
// swapped. Without script none of this runs and the canvas is read-only.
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
  // stackTops turns each item's wanted top into a top that does not overlap
  // the one before it. items is [{want, height}], in rail order.
  function stackTops(items, gap) {
    let floor = 0;
    return items.map(it => {
      const top = Math.max(it.want, floor);
      floor = top + it.height + gap;
      return top;
    });
  }
  // railOrder sorts rail items by the top their passage wants, comment id
  // breaking ties, so stacking never pushes a card below a later passage.
  function railOrder(items) {
    return items.slice().sort((a, b) => (a.want - b.want) || (a.id - b.id));
  }
  function draftKey(run, stage) { return 'moe-comment-draft:' + run + ':' + stage; }
  // saveKey says whether a keydown saves the box: Ctrl- or Cmd-Enter.
  function saveKey(e) { return e.key === 'Enter' && (e.ctrlKey || e.metaKey); }

  const exported = { plainWords, parseLines, pickBlock, stackTops, railOrder, draftKey, saveKey };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (!root.document) return;

  const doc = root.document;
  const layout = doc.getElementById('canvas-layout');
  if (!layout || !layout.dataset.comments) return;
  const runRef = layout.dataset.run;
  const stage = layout.dataset.stage;
  const open = layout.dataset.comments === 'open';
  const base = '/run/' + runRef + '/comments';
  const aside = layout.querySelector('.comment-rail');
  const box = doc.getElementById('comment-box');
  const boxText = doc.getElementById('comment-box-text');
  const boxQuote = doc.getElementById('comment-box-quote');
  const boxError = doc.getElementById('comment-box-error');
  const add = doc.getElementById('comment-add');
  const wide = root.matchMedia('(min-width: 72rem)');
  const storage = (() => { try { return root.localStorage; } catch (_) { return null; } })();
  aside.hidden = false;
  const headSlot = doc.getElementById('comment-head-slot');
  if (headSlot) headSlot.hidden = false;
  layout.appendChild(add);

  const body = () => doc.getElementById('canvas-body');
  const rail = () => doc.getElementById('comment-rail');
  const status = text => { const s = doc.getElementById('comment-status'); if (s) s.textContent = text; };

  // The address under the affordance and in the open box:
  // {file, start, end, quote, selection, mode: 'new'|'edit', id}.
  let target = null;
  let current = null;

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

  // ---- the affordance ------------------------------------------------
  function showAdd(rect, address) {
    if (!open || !address || !box.hidden) { add.hidden = true; return; }
    target = address;
    const outer = layout.getBoundingClientRect();
    const prose = body().getBoundingClientRect();
    add.hidden = false;
    add.style.top = (rect.top - outer.top) + 'px';
    add.style.left = (Math.min(prose.right, outer.right - 36) - outer.left + 6) + 'px';
  }
  function hideAdd() { add.hidden = true; }
  function onSelection() {
    const sel = root.getSelection();
    if (!sel || sel.isCollapsed || !sel.rangeCount) return false;
    const a = blockOf(sel.anchorNode), f = blockOf(sel.focusNode);
    if (!a || a !== f) return false;
    const text = sel.toString().trim();
    if (!text) return false;
    const rect = sel.getRangeAt(0).getBoundingClientRect();
    showAdd(rect, addressOf(a, text));
    return true;
  }
  doc.addEventListener('mouseup', () => root.setTimeout(onSelection, 0));
  doc.addEventListener('keyup', e => { if (e.shiftKey) onSelection(); });
  doc.addEventListener('mouseover', e => {
    if (!open || !box.hidden) return;
    const sel = root.getSelection();
    if (sel && !sel.isCollapsed) return;
    const block = blockOf(e.target);
    if (block) showAdd(block.getBoundingClientRect(), addressOf(block));
  });
  layout.addEventListener('mouseleave', e => { if (e.relatedTarget !== add) hideAdd(); });
  // Keyboard: every block takes focus while comments are open; Enter or
  // `c` on a focused block opens the box.
  function focusable() {
    if (!open || !body()) return;
    for (const b of body().querySelectorAll('[data-lines]')) if (!b.hasAttribute('tabindex')) b.tabIndex = 0;
  }
  doc.addEventListener('focusin', e => {
    const block = blockOf(e.target);
    if (block && e.target === block) showAdd(block.getBoundingClientRect(), addressOf(block));
  });
  doc.addEventListener('keydown', e => {
    const block = blockOf(e.target);
    if (!block || e.target !== block || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === 'Enter' || e.key === 'c') { e.preventDefault(); openBox(addressOf(block)); }
  });
  add.addEventListener('mousedown', e => e.preventDefault());
  add.addEventListener('click', () => { if (target) openBox(target); });

  // ---- the box -------------------------------------------------------
  function persist() {
    if (!storage || !current) return;
    try {
      if (boxText.value.trim()) storage.setItem(draftKey(runRef, stage), JSON.stringify(Object.assign({}, current, { text: boxText.value })));
      else storage.removeItem(draftKey(runRef, stage));
    } catch (_) {}
  }
  function forget() { try { if (storage) storage.removeItem(draftKey(runRef, stage)); } catch (_) {} }
  function openBox(address, text) {
    if (!open || !address) return;
    current = Object.assign({ mode: 'new' }, address);
    hideAdd();
    boxQuote.textContent = current.mode === 'edit' ? 'Editing #' + current.id : (current.quote || lineText(current));
    boxText.value = text || '';
    boxError.hidden = true;
    box.hidden = false;
    place();
    boxText.focus();
    persist();
  }
  function lineText(a) {
    const block = findBlock(a.file, a.start, '');
    return block ? block.textContent.trim().slice(0, 240) : 'Lines ' + a.start + '–' + a.end;
  }
  function closeBox() {
    box.hidden = true; current = null; boxText.value = '';
    forget();
    place();
  }
  boxText.addEventListener('input', persist);
  box.addEventListener('keydown', e => {
    if (saveKey(e)) { e.preventDefault(); save(); }
    else if (e.key === 'Escape') {
      e.preventDefault();
      if (!boxText.value.trim()) closeBox();
    }
  });
  box.addEventListener('submit', e => { e.preventDefault(); save(); });
  box.querySelector('[data-comment-cancel]').addEventListener('click', closeBox);

  async function post(url, fields) {
    const form = new FormData();
    for (const [k, v] of Object.entries(fields || {})) form.append(k, v);
    const r = await root.fetch(url, { method: 'POST', body: form, headers: { Accept: 'application/json' } });
    let data = {};
    try { data = await r.json(); } catch (_) { data = { error: r.statusText }; }
    if (!r.ok) throw new Error(data.error || ('HTTP ' + r.status));
    return data;
  }
  let saving = false;
  async function save() {
    if (saving || !current) return;
    const text = boxText.value;
    if (!text.trim()) { boxError.textContent = 'Write a comment first.'; boxError.hidden = false; return; }
    saving = true;
    try {
      const done = current.mode === 'edit'
        ? await post(base + '/' + current.id + '/edit', { text })
        : await post(base, { stage, file: current.file, start: current.start, end: current.end, quote: current.selection ? current.quote : '', text });
      closeBox();
      status('Saved #' + done.id + '. ' + (done.held === 1 ? '1 comment waits' : done.held + ' comments wait') + ' for Send.');
      await refresh();
    } catch (err) {
      boxError.textContent = err.message;
      boxError.hidden = false;
    } finally { saving = false; }
  }

  // ---- rail actions --------------------------------------------------
  doc.addEventListener('click', async e => {
    const btn = e.target.closest && e.target.closest('[data-comment-send], [data-comment-edit], [data-comment-withdraw]');
    if (!btn || !(layout.contains(btn) || (headSlot && headSlot.contains(btn)))) return;
    const li = btn.closest('.comment');
    try {
      if (btn.hasAttribute('data-comment-send')) {
        btn.disabled = true;
        const done = await post(base + '/send');
        status(done.sent && done.sent.length ? 'Sent ' + done.sent.length + ' to the agent.' : 'Nothing was waiting to send.');
      } else if (btn.hasAttribute('data-comment-edit')) {
        const id = Number(li.dataset.id);
        openBox({ mode: 'edit', id, file: li.dataset.file, start: Number(li.dataset.start), end: Number(li.dataset.end), quote: li.dataset.quote }, li.querySelector('[data-comment-text]').textContent);
        return;
      } else {
        await post(base + '/' + li.dataset.id + '/withdraw');
        status('Withdrew #' + li.dataset.id + '.');
      }
      await refresh();
    } catch (err) {
      status(err.message);
      btn.disabled = false;
    }
  });

  // ---- placement -----------------------------------------------------
  // restore puts every comment and the box back in the rail; place then
  // aligns them beside (wide) or under (narrow) their blocks.
  function restore() {
    const list = rail();
    for (const slot of Array.from(doc.querySelectorAll('.comment-slot'))) {
      for (const child of Array.from(slot.children)) {
        if (child === box) aside.appendChild(box);
        else if (list && child.moeRail === list) list.querySelector('.comments').appendChild(child);
        else child.remove();
      }
      slot.remove();
    }
    if (list) {
      const ol = list.querySelector('.comments');
      Array.from(ol.children).sort((a, b) => a.dataset.id - b.dataset.id).forEach(li => ol.appendChild(li));
    }
  }
  function slotAfter(block) {
    let next = block.nextElementSibling;
    if (next && next.classList.contains('comment-slot')) return next;
    const slot = doc.createElement('div');
    slot.className = 'comment-slot';
    block.after(slot);
    return slot;
  }
  // ---- line numbers ---------------------------------------------------
  // Every source line's number, in a quiet gutter left of the prose. An
  // overlay, not text in the blocks: copying, selection quotes and the
  // rail's quote matching never see the numbers. Rendered text does not
  // keep source lines, so a block's lines are spread over its height (a
  // code block's over its rows) and the blank lines between blocks over
  // the gap; a file in a directory-form canvas counts from 1 again.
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
      const marks = lineMarks(file, origin);
      for (const m of marks) {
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
  // lineMarks places each source line of one canvas file: {n, top, h}.
  function lineMarks(file, origin) {
    const blocks = [];
    for (const el of file.querySelectorAll('[data-lines]')) {
      const lines = parseLines(el.dataset.lines);
      if (!lines || !el.getClientRects().length) continue;
      const prev = blocks[blocks.length - 1];
      if (prev && lines[0] <= prev.end) continue; // inside a block already placed
      const box = el.tagName === 'TR' && el.firstElementChild ? el.firstElementChild : el;
      const cs = root.getComputedStyle(box);
      const r = el.getBoundingClientRect();
      const lh = parseFloat(cs.lineHeight) || parseFloat(cs.fontSize) * 1.5;
      blocks.push({
        start: lines[0], end: lines[1], pre: el.tagName === 'PRE', lh,
        top: r.top - origin, bottom: r.bottom - origin,
        padTop: parseFloat(cs.paddingTop) + parseFloat(cs.borderTopWidth),
        padBottom: parseFloat(cs.paddingBottom) + parseFloat(cs.borderBottomWidth),
      });
    }
    const marks = [];
    const small = 14;
    const spread = (from, to, top, bottom) => {
      const count = to - from + 1;
      if (count <= 0) return;
      const step = Math.max(0, bottom - top) / count;
      for (let k = 0; k < count; k++) marks.push({ n: from + k, top: top + k * step + (step - small) / 2, h: small });
    };
    let next = 1;
    let floor = blocks.length ? Math.max(0, blocks[0].top - small) : 0;
    for (const bl of blocks) {
      spread(next, bl.start - 1, floor, bl.top);
      const rowsTop = bl.top + bl.padTop;
      if (bl.pre) {
        // Fence lines sit in the padding; the code lines are the rows.
        marks.push({ n: bl.start, top: Math.max(bl.top, rowsTop - bl.lh), h: bl.lh });
        for (let n = bl.start + 1; n < bl.end; n++) marks.push({ n, top: rowsTop + (n - bl.start - 1) * bl.lh, h: bl.lh });
        if (bl.end > bl.start) marks.push({ n: bl.end, top: Math.min(bl.bottom - bl.lh, rowsTop + (bl.end - bl.start - 1) * bl.lh), h: bl.lh });
      } else {
        const count = bl.end - bl.start + 1;
        const room = bl.bottom - bl.padBottom - rowsTop;
        const step = Math.min(bl.lh, room / count);
        for (let k = 0; k < count; k++) marks.push({ n: bl.start + k, top: rowsTop + k * step, h: Math.max(step, small) });
      }
      next = bl.end + 1;
      floor = bl.bottom;
    }
    // Never stack two numbers on each other.
    for (let i = 1; i < marks.length; i++) {
      const min = marks[i - 1].top + Math.min(marks[i - 1].h, small) - 2;
      if (marks[i].top < min) marks[i].top = min;
    }
    return marks;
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
  layout.addEventListener('click', e => {
    const li = e.target.closest && e.target.closest('#comment-rail .comment, .comment-slot .comment');
    if (!li || e.target.closest('button, textarea, form, a[href]:not([href^="#comment-"])')) return;
    if (root.getSelection && String(root.getSelection())) return; // selecting text in a card
    showPassage(li);
  });
  layout.addEventListener('keydown', e => {
    if (e.key !== 'Enter' || !e.target.classList || !e.target.classList.contains('comment')) return;
    e.preventDefault();
    showPassage(e.target);
  });

  function place() {
    restore();
    const list = rail();
    if (!body()) return;
    if (!list) { numberLines(); return; }
    const ol = list.querySelector('.comments');
    const items = Array.from(ol.children);
    const boxBlock = !box.hidden && current ? findBlock(current.file, current.start, current.quote) : null;
    if (!wide.matches) {
      ol.style.minHeight = '';
      for (const li of items) {
        li.style.top = '';
        const block = findBlock(li.dataset.file, Number(li.dataset.start), li.dataset.quote);
        if (!block) continue;
        li.moeRail = list;
        slotAfter(block).appendChild(li);
      }
      if (boxBlock) slotAfter(boxBlock).appendChild(box);
      box.style.top = '';
      numberLines();
      return;
    }
    const origin = ol.getBoundingClientRect().top;
    // Stack in passage order, not comment order: a later comment on an
    // earlier passage sits above the ones below it. The list follows, so
    // reading and tab order match what is shown.
    const wants = railOrder(items.map(li => {
      const block = findBlock(li.dataset.file, Number(li.dataset.start), li.dataset.quote);
      return { li, id: Number(li.dataset.id), want: block ? block.getBoundingClientRect().top - origin : 0, height: li.offsetHeight };
    }));
    wants.forEach(w => ol.appendChild(w.li));
    const tops = stackTops(wants, 8);
    wants.forEach((w, i) => { w.li.style.top = tops[i] + 'px'; });
    const last = items.length ? tops[tops.length - 1] + wants[wants.length - 1].height : 0;
    ol.style.minHeight = Math.max(last, body().offsetHeight - (origin - body().getBoundingClientRect().top)) + 'px';
    if (boxBlock) {
      const asideTop = aside.getBoundingClientRect().top;
      box.style.top = Math.max(0, boxBlock.getBoundingClientRect().top - asideTop) + 'px';
    } else box.style.top = '';
    numberLines();
  }
  async function refresh() {
    if (root.moeLive) await root.moeLive.refresh();
    else root.location.reload();
  }
  doc.addEventListener('moe:swapped', () => { focusable(); place(); });
  wide.addEventListener('change', place);
  // Text reflows on resize at any width, so numbers and cards follow it.
  let pending = 0;
  root.addEventListener('resize', () => {
    if (pending) return;
    pending = root.requestAnimationFrame(() => { pending = 0; place(); });
  });
  if (doc.fonts && doc.fonts.ready) doc.fonts.ready.then(place);

  // The canvas changes in a live session's worktree, which the board
  // signal does not watch: refetch on a short clock while the page shows.
  root.setInterval(() => { if (!doc.hidden && root.moeLive) root.moeLive.refresh(); }, 4000);

  focusable();
  place();
  // A reload mid-sentence restores the box where it was.
  if (open && storage) {
    try {
      const draft = JSON.parse(storage.getItem(draftKey(runRef, stage)) || 'null');
      if (draft && draft.text) openBox(draft, draft.text);
    } catch (_) {}
  }
  // A link to #comment-N (the run page's input list) shows that comment.
  if (root.location.hash) {
    const li = doc.getElementById(root.location.hash.slice(1));
    if (li && li.classList.contains('comment')) { li.classList.add('is-target'); showPassage(li); }
  }
})(globalThis);
