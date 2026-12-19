// rail.js: the comment rail the canvas page and the Diff page share.
//
// A page hands createRail what only it knows: the element under a node,
// the address of an element or a selection, the fields a save posts, and
// the element a comment sits beside. The rail owns the rest: the one
// affordance, the comment box, saving (Ctrl/Cmd-Enter writes the comment
// to the run's input record at once, held), the one Send button, edit and
// withdraw, the draft kept in localStorage per run and page until it is
// saved or discarded, and placement. Wide screens align each comment
// beside its element in a right-hand rail; otherwise a comment sits
// directly under its element. The page refetches its live regions
// (live.js) while visible; the box sits outside them and is never swapped.
(function (root) {
  'use strict';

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
  function draftKey(run, scope) { return 'moe-comment-draft:' + run + ':' + scope; }
  // saveKey says whether a keydown saves the box: Ctrl- or Cmd-Enter.
  function saveKey(e) { return e.key === 'Enter' && (e.ctrlKey || e.metaKey); }

  // createRail wires the rail to a page. page carries:
  //   layout      the element holding the body and the rail, with
  //               data-comments ("open"/"closed") and data-run
  //   scope       the draft's key within the run (a stage, or "diff")
  //   body()      the commentable content
  //   blockOf(n)  the addressable element holding node n, or null
  //   addressOf(el, quote)       the address of an element
  //   selectionAddress(sel)      the address of a selection, or null
  //   fields(address)            what a new comment posts besides text
  //   elementFor(address)        the element an address sits beside
  //   label(address)             the box's quote line for an address
  //   show(li, cause)            bring a passage into view on 'fragment' or 'activate'
  //   wide()                     align beside (true) or under (false)
  //   addLeft(outer, address)    the affordance's left offset
  //   spanOf(address)            [first, last] elements a comment covers
  //   afterPlace()               redraw page furniture after placement
  function createRail(page) {
    const doc = root.document;
    const layout = page.layout;
    const runRef = layout.dataset.run;
    const open = layout.dataset.comments === 'open';
    const base = '/run/' + runRef + '/comments';
    const aside = layout.querySelector('.comment-rail');
    const box = doc.getElementById('comment-box');
    const boxText = doc.getElementById('comment-box-text');
    const boxQuote = doc.getElementById('comment-box-quote');
    const boxError = doc.getElementById('comment-box-error');
    const boxRefresh = box.querySelector('[data-comment-refresh]');
    const add = doc.getElementById('comment-add');
    const storage = (() => { try { return root.localStorage; } catch (_) { return null; } })();
    aside.hidden = false;
    const headSlot = doc.getElementById('comment-head-slot');
    if (headSlot) headSlot.hidden = false;
    layout.appendChild(add);

    const rail = () => doc.getElementById('comment-rail');
    const status = text => { const s = doc.getElementById('comment-status'); if (s) s.textContent = text; };
    const nothing = () => {};
    const afterPlace = page.afterPlace || nothing;

    // The address under the affordance and in the open box, as the page
    // shapes it, plus quote, selection, mode ('new'|'edit') and id.
    let target = null;
    let current = null;

    // ---- the affordance ------------------------------------------------
    function showAdd(rect, address) {
      if (!open || !address || !box.hidden) { add.hidden = true; return; }
      target = address;
      const outer = layout.getBoundingClientRect();
      add.hidden = false;
      add.style.top = (rect.top - outer.top) + 'px';
      add.style.left = page.addLeft(outer, address) + 'px';
    }
    function hideAdd() { add.hidden = true; }
    function onSelection() {
      const sel = root.getSelection();
      if (!sel || sel.isCollapsed || !sel.rangeCount) return false;
      const address = page.selectionAddress(sel);
      if (!address) return false;
      showAdd(sel.getRangeAt(0).getBoundingClientRect(), address);
      return true;
    }
    doc.addEventListener('mouseup', () => root.setTimeout(onSelection, 0));
    doc.addEventListener('keyup', e => { if (e.shiftKey) onSelection(); });
    doc.addEventListener('mouseover', e => {
      if (!open || !box.hidden) return;
      const sel = root.getSelection();
      if (sel && !sel.isCollapsed) return;
      const block = page.blockOf(e.target);
      if (block) showAdd(block.getBoundingClientRect(), page.addressOf(block));
    });
    layout.addEventListener('mouseleave', e => { if (e.relatedTarget !== add) hideAdd(); });
    add.addEventListener('mousedown', e => e.preventDefault());
    add.addEventListener('click', () => { if (target) openBox(target); });

    // ---- the box -------------------------------------------------------
    const key = () => draftKey(runRef, page.scope);
    function persist() {
      if (!storage || !current) return;
      try {
        if (boxText.value.trim()) storage.setItem(key(), JSON.stringify(Object.assign({}, current, { text: boxText.value })));
        else storage.removeItem(key());
      } catch (_) {}
    }
    function forget() { try { if (storage) storage.removeItem(key()); } catch (_) {} }
    function openBox(address, text) {
      if (!open || !address || saving) return;
      if (current && boxText.value.trim()) {
        boxError.textContent = 'Save or cancel this draft before opening another comment.';
        boxError.hidden = false;
        focusBox({ preventScroll: true });
        return;
      }
      showBox(Object.assign({ mode: 'new' }, address), text);
    }
    function showBox(address, text) {
      current = address;
      hideAdd();
      boxQuote.textContent = current.mode === 'edit' ? 'Editing #' + current.id : (current.quote || page.label(current));
      boxText.value = text || '';
      boxError.hidden = true;
      boxRefresh.hidden = true;
      box.hidden = false;
      place();
      focusBox();
      persist();
    }
    // focusBox puts the caret in the box. A box placed inside a folded card
    // cannot take focus, so that card opens first, and focus then scrolls
    // whatever options say. Only an operator's open or return comes here:
    // place() must never open a card the operator folded.
    function focusBox(options) {
      const card = box.closest('details');
      const folded = !!card && !card.open;
      if (folded) card.open = true;
      boxText.focus(folded ? {} : options);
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
    box.querySelector('[data-comment-cancel]').addEventListener('click', () => { if (!saving) closeBox(); });

    boxRefresh.addEventListener('click', async () => {
      if (!page.refreshPassage || !current || saving) return;
      const draft = current;
      try {
        const refreshed = await page.refreshPassage(draft);
        if (current !== draft || saving) return;
        if (!refreshed) {
          boxError.textContent = 'This passage is unavailable. Your draft is saved for this file.';
          return;
        }
        showBox(refreshed, boxText.value);
        boxError.textContent = 'Review the refreshed passage before saving.';
        boxError.hidden = false;
      } catch (_) {
        if (current === draft) boxError.textContent = 'Could not refresh the passage. Your draft is still available.';
      }
    });
    async function post(url, fields) {
      const form = new FormData();
      for (const [k, v] of Object.entries(fields || {})) form.append(k, v);
      const r = await root.fetch(url, { method: 'POST', body: form, headers: { Accept: 'application/json' } });
      let data = {};
      try { data = await r.json(); } catch (_) { data = { error: r.statusText }; }
      if (!r.ok) throw Object.assign(new Error(data.error || ('HTTP ' + r.status)), { refresh: data.refresh });
      return data;
    }
    let saving = false;
    async function save() {
      if (saving || !current) return;
      const text = boxText.value;
      if (!text.trim()) { boxError.textContent = 'Write a comment first.'; boxError.hidden = false; return; }
      saving = true;
      boxText.readOnly = true;
      try {
        let done = {};
        if (current.mode === 'edit') done = await post(base + '/' + current.id + '/edit', { text });
        else done = await post(base, Object.assign(page.fields(current), { quote: current.selection ? current.quote : '', text }));
        closeBox();
        // No status line unless the save fell short: the comment shows in
        // the rail as Saved and the Send button counts it.
        status(done.warning || '');
        await refresh();
      } catch (err) {
        boxError.textContent = err.message;
        boxError.hidden = false;
        boxRefresh.hidden = !(err.refresh && page.refreshPassage);
      } finally {
        saving = false;
        boxText.readOnly = false;
      }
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
          openBox(Object.assign(page.addressOfComment(li), { mode: 'edit', id, quote: li.dataset.quote }), li.querySelector('[data-comment-text]').textContent);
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
    layout.addEventListener('click', e => {
      const li = e.target.closest && e.target.closest('#comment-rail .comment, .comment-slot .comment');
      if (!li || e.target.closest('button, textarea, form, a[href]:not([href^="#comment-"])')) return;
      if (root.getSelection && String(root.getSelection())) return; // selecting text in a card
      show(li, 'activate');
    });
    layout.addEventListener('keydown', e => {
      if (e.key !== 'Enter' || !e.target.classList || !e.target.classList.contains('comment')) return;
      e.preventDefault();
      show(e.target, 'activate');
    });

    // ---- placement -----------------------------------------------------
    // restore puts every comment and the box back in the rail, for the wide
    // layout, which aligns them beside their elements; the narrow layout
    // moves them under their elements with placeUnder.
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
    function slotAfter(el) {
      let next = el.nextElementSibling;
      if (next && next.classList.contains('comment-slot')) return next;
      const slot = doc.createElement('div');
      slot.className = 'comment-slot';
      el.after(slot);
      return slot;
    }
    // ---- brackets ------------------------------------------------------
    // Each placed comment gets a thin bracket at the right edge of the
    // lines it covers and, when the rail sits beside the content, an elbow
    // from the bracket to its card. Held comments draw amber; the comment
    // shown or hovered draws in the accent.
    const svgNS = 'http://www.w3.org/2000/svg';
    let overlay = null;
    let shownId = '', hotId = '';
    function linkState(li) {
      let cls = 'comment-link';
      if (li.classList.contains('is-held')) cls += ' is-held';
      if (li.classList.contains('is-withdrawn')) cls += ' is-withdrawn';
      if (li.dataset.id === shownId || li.dataset.id === hotId) cls += ' is-lit';
      return cls;
    }
    function drawLinks(beside) {
      if (!overlay) {
        overlay = doc.createElementNS(svgNS, 'svg');
        overlay.setAttribute('class', 'comment-links');
        overlay.setAttribute('aria-hidden', 'true');
        layout.prepend(overlay);
      }
      overlay.replaceChildren();
      const body = page.body();
      if (!body) return;
      const outer = layout.getBoundingClientRect();
      overlay.setAttribute('width', layout.offsetWidth);
      overlay.setAttribute('height', layout.offsetHeight);
      const right = body.getBoundingClientRect().right - outer.left;
      const x = beside ? right + 8 : Math.min(right, layout.offsetWidth) - 4;
      for (const li of doc.querySelectorAll('#comment-rail .comments > .comment, .comment-slot > .comment')) {
        const a = page.addressOfComment(li);
        const span = page.spanOf ? page.spanOf(a) : [page.elementFor(a), page.elementFor(a)];
        const first = span[0], last = span[1] || span[0];
        if (!first || !first.getClientRects().length) continue;
        const r1 = first.getBoundingClientRect(), r2 = last.getBoundingClientRect();
        const top = r1.top - outer.top + 2, bottom = Math.max(r1.bottom, r2.bottom) - outer.top - 2;
        const g = doc.createElementNS(svgNS, 'g');
        g.setAttribute('class', linkState(li));
        g.dataset.id = li.dataset.id;
        let d = 'M' + (x - 5) + ',' + top + 'H' + x + 'V' + bottom + 'H' + (x - 5);
        if (beside && !li.closest('.comment-slot')) {
          const c = li.getBoundingClientRect();
          const cx = c.left - outer.left, cy = c.top - outer.top + 14;
          const y0 = Math.min(Math.max(cy, top), bottom);
          const xm = x + Math.max(6, (cx - x) / 2);
          d += y0 === cy ? 'M' + x + ',' + cy + 'H' + cx : 'M' + x + ',' + y0 + 'H' + xm + 'V' + cy + 'H' + cx;
        }
        const path = doc.createElementNS(svgNS, 'path');
        path.setAttribute('d', d);
        g.appendChild(path);
        overlay.appendChild(g);
      }
    }
    function relight() {
      if (!overlay) return;
      for (const g of overlay.children) g.classList.toggle('is-lit', g.dataset.id === shownId || g.dataset.id === hotId);
    }
    layout.addEventListener('mouseover', e => {
      const li = e.target.closest && e.target.closest('.comment');
      const id = li ? li.dataset.id : '';
      if (id !== hotId) { hotId = id; relight(); }
    });
    let shownTimer = 0;
    function show(li, cause) {
      page.show(li, cause);
      shownId = li.dataset.id;
      relight();
      root.clearTimeout(shownTimer);
      shownTimer = root.setTimeout(() => { shownId = ''; relight(); }, 4000);
    }

    // placeUnder puts each comment and the open box in a slot under its
    // element, moving only what is not already there. The box above all
    // must stay put while it is open in the same slot: moving a focused
    // textarea drops its focus, which on a phone closes the keyboard, and
    // placement runs on every live refresh while the reader types.
    let under = [];
    function placeUnder(list, ol, boxAt, at) {
      ol.style.minHeight = '';
      const owned = Array.from(ol.children).concat(under.filter(li => li.moeRail === list && !ol.contains(li)));
      owned.sort((a, b) => a.dataset.id - b.dataset.id);
      const keep = new Set();
      under = [];
      for (const li of owned) {
        li.style.top = '';
        const el = at(li);
        if (!el) { if (li.parentNode !== ol) ol.appendChild(li); continue; }
        li.moeRail = list;
        const slot = slotAfter(el);
        if (li.parentNode !== slot) slot.insertBefore(li, box.parentNode === slot ? box : null);
        keep.add(li);
        under.push(li);
      }
      if (boxAt) {
        const slot = slotAfter(boxAt);
        if (box.parentNode !== slot) slot.appendChild(box);
        keep.add(box);
      } else if (box.parentNode !== aside) aside.appendChild(box);
      box.style.top = '';
      // Whatever else a slot holds is left from an earlier list or passage.
      for (const slot of Array.from(doc.querySelectorAll('.comment-slot'))) {
        for (const child of Array.from(slot.children)) if (!keep.has(child)) child.remove();
        if (!slot.children.length) slot.remove();
      }
    }

    function place() {
      const list = rail();
      const body = page.body();
      const beside = page.wide();
      aside.classList.toggle('is-aligned', beside);
      if (!list || beside) { restore(); under = []; }
      if (!body) return;
      if (!list) { afterPlace(); return; }
      const ol = list.querySelector('.comments');
      const boxAt = !box.hidden && current ? page.elementFor(current) : null;
      const at = li => page.elementFor(page.addressOfComment(li), li);
      box.classList.toggle('is-aligned', beside && !!boxAt);
      if (!beside) {
        placeUnder(list, ol, boxAt, at);
        afterPlace();
        drawLinks(false);
        return;
      }
      const items = Array.from(ol.children);
      const origin = ol.getBoundingClientRect().top;
      // Stack in passage order, not comment order: a later comment on an
      // earlier passage sits above the ones below it. The list follows, so
      // reading and tab order match what is shown.
      const wants = railOrder(items.map(li => {
        const el = at(li);
        return { li, id: Number(li.dataset.id), want: el ? el.getBoundingClientRect().top - origin : 0, height: li.offsetHeight };
      }));
      wants.forEach(w => ol.appendChild(w.li));
      const tops = stackTops(wants, 8);
      wants.forEach((w, i) => { w.li.style.top = tops[i] + 'px'; });
      const last = items.length ? tops[tops.length - 1] + wants[wants.length - 1].height : 0;
      ol.style.minHeight = Math.max(last, body.offsetHeight - (origin - body.getBoundingClientRect().top)) + 'px';
      if (boxAt) {
        const asideTop = aside.getBoundingClientRect().top;
        box.style.top = Math.max(0, boxAt.getBoundingClientRect().top - asideTop) + 'px';
      } else box.style.top = '';
      afterPlace();
      drawLinks(true);
    }
    async function refresh() {
      if (root.moeLive) await root.moeLive.refresh();
      else root.location.reload();
    }
    doc.addEventListener('moe:swapped', () => place());
    // A drawn diagram changes its block's height.
    doc.addEventListener('moe:drawn', () => place());
    // A collapsed or opened section moves everything below it, and so does
    // an image arriving: it has no size until it loads. Neither event
    // bubbles, so both listen in the capture phase.
    layout.addEventListener('toggle', () => place(), true);
    layout.addEventListener('load', e => { if (e.target.tagName === 'IMG') place(); }, true);
    // Text reflows on resize at any width, so cards follow it.
    let pending = 0;
    root.addEventListener('resize', () => {
      if (pending) return;
      pending = root.requestAnimationFrame(() => { pending = 0; place(); });
    });
    if (doc.fonts && doc.fonts.ready) doc.fonts.ready.then(place);

    // What a page shows changes in places the board signal does not
    // watch (a live session's worktree, a source tree): refetch on a short
    // clock while the page shows.
    root.setInterval(() => {
      if (doc.hidden) return;
      if (root.moeLive) root.moeLive.refresh();
      if (page.tick) page.tick();
    }, 4000);

    const api = {
      open: openBox, showAdd, hideAdd, place, refresh, status,
      swapBody(old, fresh) {
        const focused = doc.activeElement === boxText;
        if (old.contains(box)) aside.appendChild(box);
        old.replaceWith(fresh);
        place();
        if (focused && doc.activeElement !== boxText) boxText.focus({ preventScroll: true });
      },
      isOpen: () => !box.hidden, current: () => current, enabled: open,
      // start restores a draft and shows a linked comment; call it once
      // the page has painted.
      start() {
        place();
        if (open && storage) {
          try {
            const draft = JSON.parse(storage.getItem(key()) || 'null');
            if (draft && draft.text) openBox(draft, draft.text);
          } catch (_) {}
        }
        // A link to #comment-N (the run page's input list) shows that comment.
        if (root.location.hash) {
          const li = doc.getElementById(root.location.hash.slice(1));
          if (li && li.classList.contains('comment')) {
            li.classList.add('is-target');
            show(li, 'fragment');
          }
        }
      },
    };
    return api;
  }

  const exported = { stackTops, railOrder, draftKey, saveKey, createRail };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  root.moeRail = exported;
})(globalThis);
