(function (root) {
  'use strict';
  // The Board's Docket and Backlog: drags, the ⋯ menus and their forms,
  // folding, and the tint where a moved card landed.
  //
  // Dragging changes the docket and arranges the Backlog. An entry dragged
  // within the Docket moves; a card carrying data-docket-add (a running or
  // asking run off the docket, or a Backlog run) dropped on the Docket is
  // added where it lands, except over the unranked cards themselves
  // (.docket-others). A group dragged by its grip onto the Docket adds its
  // visible runs there, in reading order. Within the Backlog a run moves
  // between cards, onto a group header (the end of its list), into an
  // empty list or onto the header's Ungrouped target; a group moves among
  // the groups; an entry that would land in the Backlog (data-returnable)
  // leaves the docket for the chosen position. Docket drops fill the hidden
  // #docket-move form, Backlog ones #backlog-op; both carry the revisions
  // the page was rendered with. A drag that starts on a card's link,
  // button or form is not a card drag.
  //
  // A drag, and an open run menu, are bound to their source and to the two
  // sections as they were when they started: a live swap that replaced
  // any of them ends the drag and invalidates the action, so a stale page
  // never reuses an old gesture. Listeners are delegated on the document,
  // so a live refresh that replaces a section keeps working.
  //
  // One panel opens at a time: a card's run menu (Move to…, Add to
  // Docket) and the Move form that replaces it, a group's menu and the
  // Edit form that replaces it, and New group. Each opens below or above
  // its trigger, as the viewport allows, and takes focus. Cancel, Escape,
  // a second press of the trigger, a click outside or another panel
  // dismisses it through one close path, which resets every field to its
  // default: live.js leaves a region holding an edited field alone, so a
  // control left off its default would stop the section refreshing.
  //
  // Each list (Ungrouped and each group) folds from its header button: the
  // body (note and cards) hides and the header stays, still a drag source
  // and a drop target. Folding is this browser's alone (localStorage, or
  // the page's memory when that fails), posts nothing, and never changes
  // what a group admits: that is the server's digest, not what shows.

  // dropBefore is where a card released at height y lands: before the
  // first card whose vertical midpoint is below y, else "" for the end.
  // rows are {ref, top, height} in order.
  function dropBefore(rows, y) {
    for (const r of rows) {
      if (y < r.top + r.height / 2) return r.ref;
    }
    return '';
  }

  // moveTarget is the before a move posts, or null for a drop that leaves
  // the order unchanged.
  function moveTarget(refs, dragged, before) {
    const now = refs.indexOf(dragged);
    if (now < 0 || before === dragged) return null;
    const next = now + 1 < refs.length ? refs[now + 1] : '';
    return before === next ? null : before;
  }

  // dropTarget is the before a drop posts, or null for none: an add lands
  // wherever it is released; a move only when it changes the order.
  function dropTarget(refs, drag, before) {
    return drag.add ? before : moveTarget(refs, drag.ref, before);
  }

  // pointerKey is the sessionStorage flag a pointer gesture's post leaves
  // for the page it returns to: land without focus. landKey is the run a
  // single-run post moved and where to (backlog or docket), for the tint.
  const pointerKey = 'moe-backlog-pointer';
  const landKey = 'moe-board-landing';
  const put = (store, k, v) => { try { if (store) store.setItem(k, v); } catch (_) {} };

  // submitDrop posts one Docket gesture (add or move) through
  // #docket-move. store is the tab's sessionStorage, when there is one.
  function submitDrop(doc, action, ref, before, store) {
    const form = doc.getElementById('docket-move');
    if (!form) return false;
    form.querySelector('input[name="action"]').value = action;
    form.querySelector('input[name="ref"]').value = ref;
    form.querySelector('input[name="before"]').value = before;
    put(store, landKey, JSON.stringify({ ref, to: 'docket' }));
    form.submit();
    return true;
  }

  // submitBacklog posts one Backlog drag through #backlog-op; fields not
  // named are sent empty. It marks the post as a pointer gesture's: the
  // page it returns to scrolls to the change but leaves focus out of
  // #backlog, which live.js would otherwise hold unrefreshed.
  function submitBacklog(doc, fields, store) {
    const form = doc.getElementById('backlog-op');
    if (!form) return false;
    for (const name of ['action', 'ref', 'group', 'to_group', 'before', 'members']) {
      form.querySelector('input[name="' + name + '"]').value = fields[name] || '';
    }
    if (fields.docket) form.querySelector('input[name="docket"]').value = fields.docket;
    put(store, pointerKey, '1');
    if (fields.action === 'move-run' || fields.action === 'return') put(store, landKey, JSON.stringify({ ref: fields.ref, to: 'backlog' }));
    form.submit();
    return true;
  }

  // take reports, and clears, a sessionStorage entry.
  function take(store, key) {
    try {
      if (!store) return null;
      const v = store.getItem(key);
      if (v !== null) store.removeItem(key);
      return v;
    } catch (_) { return null; }
  }
  const pointerPost = store => take(store, pointerKey) !== null;

  // foldKey is the localStorage entry listing the folded lists by their
  // container's id: a group's or bl-ung for Ungrouped.
  const foldKey = 'moe-backlog-folded';

  // createFolds is the folded set, read once from store (localStorage) and
  // written back on each change; it lives on in memory when store fails.
  function createFolds(store) {
    let mem = new Set();
    try { const v = store && store.getItem(foldKey); if (v) mem = new Set(JSON.parse(v)); } catch (_) { mem = new Set(); }
    return {
      has: id => mem.has(id),
      set(id, on) {
        if (on) mem.add(id); else mem.delete(id);
        try { if (store) store.setItem(foldKey, JSON.stringify(Array.from(mem))); } catch (_) {}
      },
    };
  }

  const near = (el, sel) => (el && el.closest ? el.closest(sel) : null);
  const boxes = (els, key) => els.map(el => { const b = el.getBoundingClientRect(); return { ref: key(el), top: b.top, height: b.height }; });

  // paintFolds hides each folded list's body and keeps its header button's
  // aria-expanded true to what shows.
  function paintFolds(doc, folds) {
    for (const t of Array.from(doc.querySelectorAll('#backlog [data-bl-toggle]'))) {
      const box = near(t, '[data-bl-fold]');
      const body = doc.getElementById(t.getAttribute('aria-controls'));
      if (!box || !body) continue;
      const hide = folds.has(box.id);
      body.hidden = hide;
      t.setAttribute('aria-expanded', hide ? 'false' : 'true');
    }
  }

  // foldedOver is the header button standing in for el when a folded body
  // hides it, else null.
  function foldedOver(el) {
    const body = near(el, '.bl-body');
    return body && body.hidden && body.parentElement ? body.parentElement.querySelector('[data-bl-toggle]') : null;
  }

  // draftKeys are the query fields a refused group edit comes back with.
  const draftKeys = ['edit_group', 'draft_name', 'draft_note'];

  // landing is the control to focus for the element a committed post
  // returned to (its fragment): a group's ⋯ menu, a card's ⋯, or, when a
  // folded list hides it, that list's header button.
  function landing(doc, hash) {
    let id = '';
    try { id = decodeURIComponent((hash || '').slice(1)); } catch (_) { return null; }
    const el = id.startsWith('bl') ? doc.getElementById(id) : null;
    if (!el) return null;
    const over = foldedOver(el);
    if (over) return over;
    if (el.classList.contains('bl-group')) return el.querySelector('.bl-menu > summary');
    if (el.classList.contains('bl-row')) return el.querySelector('[data-run-menu]');
    return null;
  }

  // landed is the element to tint for the landing record rec on a page at
  // loc: the moved Backlog card (the page must sit on its fragment, the
  // server's success) or the ranked Docket entry (no refusal notice), or
  // the header of the folded group hiding it. null when the post did not
  // land as recorded.
  function landed(doc, loc, rec) {
    if (!rec || typeof rec.ref !== 'string' || !loc) return null;
    const q = new URLSearchParams(loc.search || '');
    let el = null;
    if (rec.to === 'backlog') {
      let hash = '';
      try { hash = decodeURIComponent((loc.hash || '').slice(1)); } catch (_) { return null; }
      if (hash !== 'blr-' + rec.ref || q.has('backlog')) return null;
      el = doc.getElementById(hash);
    } else if (rec.to === 'docket') {
      if (q.has('docket')) return null;
      el = Array.from(doc.querySelectorAll('#docket .docket-row')).find(r => r.dataset.ref === rec.ref) || null;
    }
    if (!el) return null;
    const over = foldedOver(el);
    return over ? near(over, '.bl-head') : el;
  }

  // place puts panel below anchor, or above when it does not fit below and
  // there is more room above, its right edge at the anchor's and clamped to
  // the viewport. The panel is absolutely positioned in its offsetParent,
  // so the cards never move.
  function place(panel, anchor, win) {
    const parent = panel.offsetParent;
    if (!parent || !win || !anchor.getBoundingClientRect) return;
    panel.style.right = 'auto';
    panel.style.left = '0px';
    panel.style.top = '0px';
    const a = anchor.getBoundingClientRect();
    const p = panel.getBoundingClientRect();
    const base = parent.getBoundingClientRect();
    const vw = win.innerWidth, vh = win.innerHeight, gap = 4, edge = 8;
    const up = a.bottom + gap + p.height > vh - edge && a.top - edge > vh - a.bottom;
    const top = up ? a.top - gap - p.height : a.bottom + gap;
    const left = Math.max(edge, Math.min(a.right - p.width, vw - edge - p.width));
    panel.style.left = (left - base.left) + 'px';
    panel.style.top = (top - base.top) + 'px';
  }

  // interactive is what a press on a card means for itself, not a drag.
  const interactive = 'a, button, input, select, textarea, label, summary, form, details, [data-copy]';
  const visible = el => !el.hidden && !near(el, '[hidden]');

  // install wires the document; win (the window) carries the address a
  // committed post landed on, the storage and the viewport.
  function install(doc, win) {
    let drag = null;
    let pressed = null;
    let store = null;
    try { store = win ? win.sessionStorage || null : null; } catch (_) {}
    let local = null;
    try { local = win ? win.localStorage || null : null; } catch (_) {}
    const folds = createFolds(local);
    const paint = () => paintFolds(doc, folds);
    const docketSec = () => doc.getElementById('docket');
    const backlogSec = () => doc.getElementById('backlog');
    const entries = () => Array.from(doc.querySelectorAll('.docket-row'));
    // docketHash is the revision the Docket section rendered. A gesture
    // that reads or changes the Docket carries it, not #backlog's copy:
    // the two sections swap independently.
    const docketHash = () => { const h = doc.querySelector('#docket-move input[name="hash"]'); return h ? h.value : ''; };
    const fresh = d => d.src.isConnected !== false && docketSec() === d.docket && backlogSec() === d.backlog;

    // ungTarget is the header's Ungrouped target, shown while a run that
    // can land there drags and Ungrouped itself is hidden (empty).
    const ungTarget = () => doc.querySelector('#backlog [data-bl-drop]');
    const showUng = on => {
      const t = ungTarget();
      if (!t || (on && doc.getElementById('bl-ung'))) return;
      t.hidden = !on;
      const add = doc.getElementById('bl-new');
      if (add) add.hidden = on;
    };
    const clear = () => {
      doc.querySelectorAll('.drop-before, .drop-after, .drop-target')
        .forEach(r => r.classList.remove('drop-before', 'drop-after', 'drop-target'));
      const s = docketSec();
      if (s) s.classList.remove('drop-target');
    };
    const end = () => {
      if (drag && drag.src) drag.src.classList.remove('dragging');
      drag = null;
      clear();
      showUng(false);
    };

    // ---- panels ------------------------------------------------------
    // open is the one open panel: {kind, panel, opener, details?, card?,
    // ref?, docket, backlog}. kind is run (a card's menu), pick (the Move
    // form), or details (a group's menu, its Edit form, or New group).
    let open = null;
    const dropDraft = () => {
      if (!win || !win.location || !win.history) return;
      const params = new URLSearchParams(win.location.search);
      if (!draftKeys.some(k => params.has(k))) return;
      draftKeys.forEach(k => params.delete(k));
      const q = params.toString();
      win.history.replaceState(win.history.state, '', win.location.pathname + (q ? '?' + q : '') + (win.location.hash || ''));
    };
    // restoreEdit returns a group's Edit form to its saved name and note,
    // as the fields' defaults too (a refused save rendered the draft as
    // them), and the draft leaves the address so no later refresh brings
    // it back.
    const restoreEdit = form => {
      for (const name of ['name', 'note']) {
        const input = form.querySelector('input[name="' + name + '"]');
        input.defaultValue = form.dataset[name];
        input.value = form.dataset[name];
      }
      form.hidden = true;
      dropDraft();
    };
    // close is the one way a panel shuts. focus returns to the opener (or
    // the header standing in for it when a fold hides it) only for Cancel,
    // Escape or a second press: never from an outside target or a drag.
    const close = focus => {
      const o = open;
      if (!o) return;
      open = null;
      if (o.details) {
        o.details.open = false;
        const edit = o.details.querySelector('.bl-edit');
        if (edit && !edit.hidden) restoreEdit(edit);
        o.details.querySelectorAll('form').forEach(f => f.reset());
        const acts = o.details.querySelector('.bl-acts');
        if (acts) acts.hidden = false;
      } else {
        o.panel.hidden = true;
        const menu = o.menu;
        if (menu) menu.hidden = true;
        const pick = doc.getElementById('bl-pick');
        if (pick) { pick.reset(); pick.hidden = true; }
        if (o.opener.setAttribute) o.opener.setAttribute('aria-expanded', 'false');
      }
      if (focus && o.opener.isConnected !== false) (foldedOver(o.opener) || o.opener).focus();
    };
    const first = panel => Array.from(panel.querySelectorAll('button, input:not([type="hidden"]), select')).find(visible) || null;
    const show = (state, focusEl) => {
      open = state;
      place(state.panel, state.opener, win);
      const f = focusEl || first(state.panel);
      if (f) f.focus();
    };
    const inside = t => open && (open.panel.contains(t) || (open.details && open.details.contains(t)) || open.opener.contains(t));

    // openRun opens a card's menu with the actions the card offers: Move
    // to… on an editable Backlog card, Add to Docket wherever the card
    // already drags onto the Docket.
    const openRun = btn => {
      const card = near(btn, '.run-card');
      const sec = near(btn, 'section');
      const panel = sec ? sec.querySelector('[data-run-menu-panel]') : null;
      if (!card || !panel) return;
      const move = panel.querySelector('[data-bl-move]');
      const add = panel.querySelector('[data-bl-add]');
      const canMove = !!card.dataset.blRef && sec.id === 'backlog' && !!doc.getElementById('bl-pick');
      const canAdd = !!card.dataset.docketAdd && !!doc.getElementById('docket-move');
      if (!canMove && !canAdd) return;
      move.hidden = !canMove;
      add.hidden = !canAdd;
      panel.hidden = false;
      btn.setAttribute('aria-expanded', 'true');
      show({ kind: 'run', panel, menu: panel, opener: btn, card, ref: card.dataset.blRef || card.dataset.docketAdd, docket: docketSec(), backlog: backlogSec() });
    };
    // stale is whether an open run action lost what it was bound to.
    const stale = o => o.opener.isConnected === false || docketSec() !== o.docket || backlogSec() !== o.backlog;

    const openDetails = det => {
      const panel = det.querySelector('.bl-pop');
      const opener = det.querySelector('summary');
      if (!panel || !opener) return;
      det.open = true;
      show({ kind: 'details', panel, opener, details: det });
    };
    // adopt takes a returned draft (a refused group edit rendered open) as
    // the open panel, so dismissing it is Cancel.
    const adopt = () => {
      const edit = Array.from(doc.querySelectorAll('#backlog .bl-edit')).find(f => !f.hidden);
      const det = near(edit, 'details');
      if (!det || (open && open.details === det)) return;
      det.open = true;
      open = { kind: 'details', panel: det.querySelector('.bl-pop'), opener: det.querySelector('summary'), details: det };
      place(open.panel, open.opener, win);
    };

    // ---- drags -------------------------------------------------------
    // docketDrop resolves a pointer over the Docket to its post, or null.
    const docketDrop = (el, y) => {
      if (!near(el, '#docket')) return null;
      if ((drag.add || drag.kind === 'heading') && near(el, '.docket-others')) return null;
      if (drag.kind === 'heading' && !drag.members) return null;
      if (drag.kind === 'run' && !drag.add) return null;
      const all = entries();
      const b = boxes(all, r => r.dataset.ref);
      const add = drag.kind !== 'entry';
      const before = dropTarget(b.map(r => r.ref), { add, ref: drag.ref }, dropBefore(b, y));
      if (before === null) return { mark: null };
      const mark = all.length === 0 ? { el: docketSec(), cls: 'drop-target' }
        : before === '' ? { el: all[all.length - 1], cls: 'drop-after' } : { el: all.find(r => r.dataset.ref === before), cls: 'drop-before' };
      if (drag.kind === 'heading') {
        const docket = docketHash();
        if (!docket) return null;
        return { mark, post: () => submitBacklog(doc, { action: 'docket-group', group: drag.group, members: drag.members, before, docket }, store) };
      }
      return { mark, post: () => submitDrop(doc, add ? 'add' : 'move', drag.ref, before, store) };
    };

    // backlogDrop resolves a pointer over the Backlog to its post, or null.
    const backlogDrop = (el, y) => {
      if (!near(el, '#backlog') || !doc.getElementById('backlog-op')) return null;
      if (drag.kind === 'heading') return headingDrop(el, y);
      if (drag.kind === 'entry' && !drag.returnable) return null;
      // A running or asking card (data-docket-add, no data-bl-ref) is not
      // in the Backlog and keeps its placement.
      if (drag.kind === 'run' && !drag.blRow) return null;
      const fields = to => {
        const f = { action: drag.kind === 'entry' ? 'return' : 'move-run', ref: drag.ref, to_group: to.group, before: to.before };
        if (drag.kind === 'entry') f.docket = docketHash();
        return f;
      };
      // The header's Ungrouped target: the end of the empty Ungrouped.
      const ung = near(el, '[data-bl-drop]');
      if (ung && !ung.hidden) return { mark: { el: ung, cls: 'drop-target' }, post: () => submitBacklog(doc, fields({ group: '', before: '' }), store) };
      // A group header, folded or not, takes the run at the end of its list.
      let list = near(el, '.bl-rows');
      let onHead = null;
      if (!list) {
        onHead = near(near(el, '.bl-head'), '[data-bl-fold]');
        list = onHead ? onHead.querySelector('.bl-rows') : null;
        if (!list) return null;
      }
      const items = Array.from(list.querySelectorAll('.bl-row'));
      const b = boxes(items, r => r.dataset.blRef);
      const keys = b.map(r => r.ref);
      let before = onHead ? '' : dropBefore(b, y);
      if (drag.kind === 'run' && keys.includes(drag.ref)) before = moveTarget(keys, drag.ref, before);
      if (before === null) return { mark: null };
      const mark = onHead ? { el: onHead, cls: 'drop-target' } : items.length === 0 ? { el: list, cls: 'drop-target' }
        : before === '' ? { el: items[items.length - 1], cls: 'drop-after' } : { el: items.find(r => r.dataset.blRef === before), cls: 'drop-before' };
      return { mark, post: () => submitBacklog(doc, fields({ group: list.dataset.blToGroup, before }), store) };
    };

    // headingDrop places a dragged group among the groups.
    const headingDrop = (el, y) => {
      const sibs = Array.from(doc.querySelectorAll('#backlog .bl-group[data-bl-group]'));
      const b = boxes(sibs, h => h.dataset.blGroup);
      const before = moveTarget(b.map(x => x.ref), drag.group, dropBefore(b, y));
      if (before === null) return { mark: null };
      const mark = before === '' ? { el: sibs[sibs.length - 1], cls: 'drop-after' } : { el: sibs.find(h => h.dataset.blGroup === before), cls: 'drop-before' };
      return { mark, post: () => submitBacklog(doc, { action: 'move-heading', group: drag.group, before }, store) };
    };

    const resolve = ev => docketDrop(ev.target, ev.clientY) || backlogDrop(ev.target, ev.clientY);

    // The press that may become a drag: a card drag must start on the
    // card itself, not on its link, a button or a form.
    const press = ev => { pressed = ev.target; };
    doc.addEventListener('pointerdown', press, true);
    doc.addEventListener('mousedown', press, true);
    doc.addEventListener('dragstart', ev => {
      end();
      close(false);
      const t = ev.target;
      const grip = near(t, '.bl-grip[draggable="true"]');
      const src = grip ? near(grip, '.bl-group') : near(t, '.run-card[draggable="true"]');
      if (!src) return;
      if (!grip) {
        const hit = pressed && src.contains(pressed) ? pressed : t;
        const control = near(hit, interactive);
        if (control && src.contains(control) && control !== src) {
          // A link keeps its own native drag; anything else drags nothing.
          if (!near(t, 'a[href]')) ev.preventDefault();
          return;
        }
      }
      const base = { src, docket: docketSec(), backlog: backlogSec() };
      if (grip) {
        drag = { ...base, kind: 'heading', group: src.dataset.blGroup, members: src.dataset.blMembers || '' };
      } else if (src.dataset.ref) {
        drag = { ...base, kind: 'entry', ref: src.dataset.ref, returnable: src.dataset.returnable !== undefined };
      } else {
        drag = { ...base, kind: 'run', ref: src.dataset.docketAdd || src.dataset.blRef, add: !!src.dataset.docketAdd, blRow: !!src.dataset.blRef };
      }
      src.classList.add('dragging');
      if (drag.kind === 'entry' ? drag.returnable : drag.blRow) showUng(true);
      if (ev.dataTransfer) {
        ev.dataTransfer.effectAllowed = drag.kind === 'entry' ? 'move' : 'copyMove';
        ev.dataTransfer.setData('text/plain', drag.ref || drag.group);
      }
    });
    doc.addEventListener('dragover', ev => {
      if (drag === null) return;
      const d = resolve(ev);
      clear();
      if (!d) return;
      ev.preventDefault();
      if (d.mark && d.mark.el) d.mark.el.classList.add(d.mark.cls);
    });
    doc.addEventListener('dragleave', ev => {
      if (drag !== null && !near(ev.relatedTarget, '#docket') && !near(ev.relatedTarget, '#backlog')) clear();
    });
    doc.addEventListener('dragend', end);
    doc.addEventListener('drop', ev => {
      if (drag === null) return;
      const d = resolve(ev);
      if (!d) return;
      ev.preventDefault();
      if (fresh(drag) && d.post) d.post();
      end();
    });
    // A live swap that replaced the source or either section ends the
    // drag and releases a panel it replaced; the fresh section takes the
    // folds and any returned draft again.
    doc.addEventListener('moe:swapped', () => {
      if (drag && !fresh(drag)) end();
      if (open && (open.opener.isConnected === false || open.panel.isConnected === false)) open = null;
      paint();
      adopt();
    });

    // ---- clicks and keys ----------------------------------------------
    doc.addEventListener('click', ev => {
      const t = ev.target;
      // A click outside the open panel dismisses it and still acts on its
      // own target.
      if (open && !inside(t)) close(false);
      const runBtn = near(t, '[data-run-menu]');
      const summary = near(t, '#backlog details.bl-menu > summary, #backlog details.bl-new > summary');
      if (runBtn || summary) {
        if (summary && ev.preventDefault) ev.preventDefault();
        const again = open && open.opener === (runBtn || summary);
        close(again);
        if (again) return;
        if (runBtn) openRun(runBtn); else openDetails(near(summary, 'details'));
        return;
      }
      const toggle = near(t, '[data-bl-toggle]');
      if (toggle) {
        const box = near(toggle, '[data-bl-fold]');
        if (!box || !doc.getElementById(toggle.getAttribute('aria-controls'))) return;
        folds.set(box.id, toggle.getAttribute('aria-expanded') !== 'false');
        paint();
        return;
      }
      if (near(t, '[data-bl-cancel]')) { close(true); return; }
      if (!open) return;
      if (near(t, '[data-bl-move]') && open.kind === 'run') {
        const pick = doc.getElementById('bl-pick');
        if (!pick || stale(open)) { close(false); return; }
        pick.querySelector('input[name="ref"]').value = open.ref;
        pick.querySelector('[data-bl-pick-ref]').textContent = ' ' + open.ref;
        open.panel.hidden = true;
        pick.hidden = false;
        show({ ...open, kind: 'pick', panel: pick }, pick.querySelector('select'));
      } else if (near(t, '[data-bl-add]') && open.kind === 'run') {
        // The same add a drop posts, appended, against the Docket the menu
        // opened with; a replaced section invalidates it.
        const o = open;
        const ref = o.card.dataset.docketAdd;
        close(false);
        if (ref && !stale(o)) submitDrop(doc, 'add', ref, '', store);
      } else if (near(t, '[data-bl-edit]') && open.details) {
        const form = open.details.querySelector('.bl-edit');
        const acts = open.details.querySelector('.bl-acts');
        if (!form) return;
        if (acts) acts.hidden = true;
        form.hidden = false;
        place(open.panel, open.opener, win);
        const name = form.querySelector('input[name="name"]');
        name.focus();
        if (name.select) name.select();
      }
    });
    // The Move form posts natively; it must still be the card it opened
    // for, on the page it opened on.
    doc.addEventListener('submit', ev => {
      const form = ev.target;
      if (!form || form.id !== 'bl-pick') return;
      const ref = form.querySelector('input[name="ref"]').value;
      if (!open || open.kind !== 'pick' || stale(open) || ref !== open.ref) {
        if (ev.preventDefault) ev.preventDefault();
        close(false);
        return;
      }
      put(store, landKey, JSON.stringify({ ref, to: 'backlog' }));
    }, true);
    doc.addEventListener('keydown', ev => {
      if (ev.key !== 'Escape' || !open) return;
      ev.preventDefault();
      close(true);
    });
    // A panel follows its trigger through scroll and resize.
    if (win && win.addEventListener) {
      const follow = () => { if (open) place(open.panel, open.opener, win); };
      win.addEventListener('resize', follow);
      win.addEventListener('scroll', follow, true);
    }

    // The folds apply before the landing resolves. A committed post lands
    // on the card or group it changed, or, when a folded list hides it, on
    // that list's header, scrolled to. After a Move form or menu post,
    // whose focus was in the section, focus the control a keyboard user
    // would take next; after a drag, leave focus where the page puts it so
    // the section keeps refreshing. A single-run move tints where it
    // landed, once.
    paint();
    adopt();
    if (win && win.location) {
      const pointer = pointerPost(store);
      const target = landing(doc, win.location.hash);
      if (target && 'blToggle' in target.dataset && target.scrollIntoView) target.scrollIntoView({ block: 'center' });
      if (target && !pointer) target.focus({ preventScroll: true });
      let rec = null;
      try { rec = JSON.parse(take(store, landKey)); } catch (_) {}
      const tint = landed(doc, win.location, rec);
      if (tint) {
        const r = tint.getBoundingClientRect();
        if (tint.scrollIntoView && win.innerHeight && (r.top < 0 || r.top + r.height > win.innerHeight)) tint.scrollIntoView({ block: 'nearest' });
        tint.classList.add('bl-landed');
        (win.setTimeout || setTimeout)(() => tint.classList.remove('bl-landed'), 1100);
      }
    }
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { dropBefore, moveTarget, dropTarget, submitDrop, submitBacklog, pointerPost, landing, landed, place, createFolds, foldKey, landKey, install };
  if (root.document) install(root.document, root);
})(globalThis);
