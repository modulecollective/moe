(function (root) {
  'use strict';
  // Dragging is the Board's way to change the docket and arrange the
  // Backlog. An entry dragged within the Docket moves; a row carrying
  // data-docket-add (a running or asking run not on the docket, or a
  // Backlog run) dropped on the Docket is added where it lands, except over
  // the undocketed rows themselves (.docket-others). A Backlog heading
  // dropped on the Docket adds its visible runs there, in reading order.
  // Within the Backlog a run moves between rows, onto a heading (the end of
  // its direct list) or into an empty list; a heading moves among its
  // siblings, a subgroup between groups; an entry that would land in the
  // Backlog (data-returnable) leaves the docket for the chosen position.
  // Docket drops fill the hidden #docket-move form, Backlog ones #backlog-op;
  // both carry the revisions the page was rendered with.
  //
  // A drag is bound to its source and to the two sections as they were
  // when it started: a new drag, a drop, dragend, or a live swap that
  // replaced any of them ends it, and a drop rechecks them first, so a
  // link drag or a stale page never reuses an old gesture.
  // Listeners are delegated on the document, so a live refresh that
  // replaces a section keeps working.
  //
  // Every Backlog control rests at its default (a select's first option
  // marked selected, an input's value its default), and every Cancel,
  // Escape, menu close or fold returns it there: live.js leaves a region
  // holding an edited field alone, so a control left off its default would
  // stop the section refreshing.
  //
  // Each list (Ungrouped, a group, a subgroup) folds: its toggle hides the
  // body (note, rows, subgroups) and the heading stays, still a drag source
  // and a drop target. Folding is this browser's alone (localStorage, or
  // the page's memory when that fails), posts nothing, and never changes
  // what a heading admits: that is the server's digest, not what shows.

  // dropBefore is where a row released at height y lands: before the first
  // row whose vertical midpoint is below y, else "" for the end. rows are
  // {ref, top, height} in order. One rule covers every position, above the
  // first row and below the last included.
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

  function submitDrop(doc, action, ref, before) {
    const form = doc.getElementById('docket-move');
    if (!form) return false;
    form.querySelector('input[name="action"]').value = action;
    form.querySelector('input[name="ref"]').value = ref;
    form.querySelector('input[name="before"]').value = before;
    form.submit();
    return true;
  }

  // pointerKey is the sessionStorage flag a pointer gesture's post leaves
  // for the page it returns to: land without focus.
  const pointerKey = 'moe-backlog-pointer';

  // submitBacklog posts one Backlog gesture through #backlog-op; fields
  // not named are sent empty. Only pointer gestures (drags) post here, so
  // it marks the post as one: the page it returns to scrolls to the change
  // but leaves focus out of #backlog, which live.js would otherwise hold
  // unrefreshed until the operator clicked elsewhere. store is the tab's
  // sessionStorage, when there is one.
  function submitBacklog(doc, fields, store) {
    const form = doc.getElementById('backlog-op');
    if (!form) return false;
    for (const name of ['action', 'ref', 'group', 'subgroup', 'to_group', 'to_subgroup', 'before', 'members']) {
      form.querySelector('input[name="' + name + '"]').value = fields[name] || '';
    }
    if (fields.docket) form.querySelector('input[name="docket"]').value = fields.docket;
    try { if (store) store.setItem(pointerKey, '1'); } catch (_) {}
    form.submit();
    return true;
  }

  // pointerPost reports, and clears, whether the post this page returned
  // from was a pointer gesture's.
  function pointerPost(store) {
    try {
      if (!store || store.getItem(pointerKey) === null) return false;
      store.removeItem(pointerKey);
      return true;
    } catch (_) { return false; }
  }

  // foldKey is the localStorage entry listing the folded lists by their
  // container's id: a heading's (its address) or bl-ung for Ungrouped.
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

  const typed = f => f.type !== 'hidden' && f.type !== 'submit' && f.type !== 'button' && f.value !== f.defaultValue;
  // holdsWork is whether body holds a form the operator is still in (an
  // open heading editor or run picker, an open menu with typed text),
  // which a fold leaves in view until it is saved or cancelled. A toggle
  // click dismisses the picker first, so it holds only a fold another
  // form was already holding.
  const holdsWork = body => Array.from(body.querySelectorAll('.bl-edit, #bl-pick')).some(f => !f.hidden)
    || Array.from(body.querySelectorAll('details')).some(d => d.open && Array.from(d.querySelectorAll('input')).some(typed));

  // paintFolds shows each list's toggle and hides each folded body.
  function paintFolds(doc, folds) {
    for (const t of Array.from(doc.querySelectorAll('#backlog [data-bl-toggle]'))) {
      const box = near(t, '[data-bl-fold]');
      const body = doc.getElementById(t.getAttribute('aria-controls'));
      if (!box || !body) continue;
      const hide = folds.has(box.id) && !holdsWork(body);
      body.hidden = hide;
      t.hidden = false;
      t.setAttribute('aria-expanded', hide ? 'false' : 'true');
    }
  }

  // foldedOver is the toggle standing in for el when a folded body hides
  // it (the outermost such body's, whose heading shows), else null.
  function foldedOver(el) {
    let hid = null;
    for (let a = el; a; a = a.parentElement) if (a.classList && a.classList.contains('bl-body') && a.hidden) hid = a;
    return hid && hid.parentElement ? hid.parentElement.querySelector('[data-bl-toggle]') : null;
  }

  const boxes = (els, key) => els.map(el => { const b = el.getBoundingClientRect(); return { ref: key(el), top: b.top, height: b.height }; });
  const near = (el, sel) => (el && el.closest ? el.closest(sel) : null);

  // draftKeys are the query fields a refused heading edit comes back with.
  const draftKeys = ['edit_group', 'edit_subgroup', 'draft_name', 'draft_note'];

  // landing is the control to focus for the element a committed post
  // returned to (its fragment): a heading's … menu, a row's ⋯, or, when a
  // folded list hides it, that list's toggle.
  function landing(doc, hash) {
    let id = '';
    try { id = decodeURIComponent((hash || '').slice(1)); } catch (_) { return null; }
    const el = id.startsWith('bl') ? doc.getElementById(id) : null;
    if (!el) return null;
    const over = foldedOver(el);
    if (over) return over;
    if (el.classList.contains('bl-group')) return el.querySelector('.bl-menu > summary');
    if (el.classList.contains('bl-row')) return el.querySelector('[data-bl-move]');
    return null;
  }

  // install wires the document; win (the window) carries the address a
  // committed post landed on and the history a cancelled draft leaves.
  function install(doc, win) {
    let drag = null;
    let store = null;
    try { store = win ? win.sessionStorage || null : null; } catch (_) {}
    let local = null;
    try { local = win ? win.localStorage || null : null; } catch (_) {}
    const folds = createFolds(local);
    const paint = () => paintFolds(doc, folds);
    const section = () => doc.getElementById('docket');
    const rows = () => Array.from(doc.querySelectorAll('.docket-row'));
    const clear = () => {
      doc.querySelectorAll('.drop-before, .drop-after, .drop-target')
        .forEach(r => r.classList.remove('drop-before', 'drop-after', 'drop-target'));
      const s = section();
      if (s) s.classList.remove('drop-target');
    };
    const end = () => {
      if (drag && drag.src) drag.src.classList.remove('dragging');
      drag = null;
      clear();
    };
    // fresh is whether the page still holds what the drag started from.
    // docketHash is the revision the Docket section rendered. A gesture
    // that reads or changes the Docket (a heading dropped there, an entry
    // returned from it) carries it, not #backlog's copy: the two sections
    // swap independently.
    const docketHash = () => { const h = doc.querySelector('#docket-move input[name="hash"]'); return h ? h.value : ''; };
    const fresh = d => d.src.isConnected !== false && section() === d.docket && doc.getElementById('backlog') === d.backlog;

    // docketDrop resolves a pointer over the Docket to its post, or null.
    const docketDrop = (el, y) => {
      if (!near(el, '#docket')) return null;
      if ((drag.add || drag.kind === 'heading') && near(el, '.docket-others')) return null;
      if (drag.kind === 'heading' && !drag.members) return null;
      if (drag.kind === 'run' && !drag.add) return null;
      const all = rows();
      const b = boxes(all, r => r.dataset.ref);
      const add = drag.kind !== 'entry';
      const before = dropTarget(b.map(r => r.ref), { add, ref: drag.ref }, dropBefore(b, y));
      if (before === null) return { mark: null };
      const mark = all.length === 0 ? { el: section(), cls: 'drop-target' }
        : before === '' ? { el: all[all.length - 1], cls: 'drop-after' } : { el: all.find(r => r.dataset.ref === before), cls: 'drop-before' };
      if (drag.kind === 'heading') {
        const docket = docketHash();
        if (!docket) return null;
        return { mark, post: () => submitBacklog(doc, { action: 'docket-group', group: drag.group, subgroup: drag.sub, members: drag.members, before, docket }, store) };
      }
      return { mark, post: () => submitDrop(doc, add ? 'add' : 'move', drag.ref, before) };
    };

    // backlogDrop resolves a pointer over the Backlog to its post, or null.
    const backlogDrop = (el, y) => {
      if (!near(el, '#backlog') || !doc.getElementById('backlog-op')) return null;
      if (drag.kind === 'heading') return headingDrop(el, y);
      if (drag.kind === 'entry' && !drag.returnable) return null;
      // A running or asking row (data-docket-add, no data-bl-ref) is not in
      // the Backlog and keeps its placement.
      if (drag.kind === 'run' && !drag.blRow) return null;
      // A heading, folded or not, takes the run at the end of its direct
      // list: the first list in its container.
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
      const fields = { action: drag.kind === 'entry' ? 'return' : 'move-run', ref: drag.ref, to_group: list.dataset.blToGroup, to_subgroup: list.dataset.blToSub, before };
      if (drag.kind === 'entry') fields.docket = docketHash();
      return { mark, post: () => submitBacklog(doc, fields, store) };
    };

    // headingDrop places a dragged heading among its possible siblings: a
    // group among the groups, a subgroup among a group's subgroups (at
    // their end when that group is folded).
    const headingDrop = (el, y) => {
      let sibs, parent = '', folded = null;
      if (!drag.sub) {
        sibs = Array.from(doc.querySelectorAll('#backlog .bl-group:not(.bl-sub)'));
      } else {
        const g = near(el, '.bl-group:not(.bl-sub)');
        if (!g) return null;
        parent = g.dataset.blGroup;
        sibs = Array.from(g.querySelectorAll('.bl-sub'));
        const body = g.querySelector('.bl-body');
        if (body && body.hidden) folded = g;
      }
      const name = h => (drag.sub ? h.dataset.blSub : h.dataset.blGroup);
      const b = boxes(sibs, name);
      let before = folded ? '' : dropBefore(b, y);
      if (!drag.sub || parent === drag.group) before = moveTarget(b.map(x => x.ref), drag.sub || drag.group, before);
      if (before === null) return { mark: null };
      const mark = folded ? { el: folded, cls: 'drop-target' } : sibs.length === 0 ? { el: near(el, '.bl-group'), cls: 'drop-target' }
        : before === '' ? { el: sibs[sibs.length - 1], cls: 'drop-after' } : { el: sibs.find(h => name(h) === before), cls: 'drop-before' };
      return { mark, post: () => submitBacklog(doc, { action: 'move-heading', group: drag.group, subgroup: drag.sub, to_group: parent, before }, store) };
    };

    const resolve = ev => docketDrop(ev.target, ev.clientY) || backlogDrop(ev.target, ev.clientY);

    doc.addEventListener('dragstart', ev => {
      end();
      const head = near(ev.target, '.bl-drag[draggable="true"]');
      const src = head ? near(head, '.bl-group') : near(ev.target, '.docket-row, [data-docket-add], .bl-row[draggable="true"]');
      if (!src) return;
      const base = { src, docket: section(), backlog: doc.getElementById('backlog') };
      if (head) {
        drag = { ...base, kind: 'heading', group: src.dataset.blGroup, sub: src.dataset.blSub || '', members: src.dataset.blMembers || '' };
      } else if (src.dataset.ref) {
        drag = { ...base, kind: 'entry', ref: src.dataset.ref, returnable: src.dataset.returnable !== undefined };
      } else {
        drag = { ...base, kind: 'run', ref: src.dataset.docketAdd || src.dataset.blRef, add: !!src.dataset.docketAdd, blRow: !!src.dataset.blRef };
      }
      src.classList.add('dragging');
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
    // drag; the fresh section takes the folds again.
    doc.addEventListener('moe:swapped', () => { if (drag && !fresh(drag)) end(); paint(); });

    // The run picker, the heading editor and their Cancel and Escape; the
    // fold toggles.
    let opener = null;
    const dropDraft = () => {
      if (!win || !win.location || !win.history) return;
      const params = new URLSearchParams(win.location.search);
      if (!draftKeys.some(k => params.has(k))) return;
      draftKeys.forEach(k => params.delete(k));
      const q = params.toString();
      win.history.replaceState(win.history.state, '', win.location.pathname + (q ? '?' + q : '') + (win.location.hash || ''));
    };
    const close = form => {
      if (!form) return;
      if (form.classList.contains('bl-edit')) {
        // A refused save rendered the draft as the fields' defaults; the
        // saved name and note become the defaults again, and the draft
        // leaves the address so no later refresh brings it back.
        for (const name of ['name', 'note']) {
          const input = form.querySelector('input[name="' + name + '"]');
          input.defaultValue = form.dataset[name];
          input.value = form.dataset[name];
        }
        form.hidden = true;
        dropDraft();
      } else if (form.id === 'bl-pick') {
        form.reset();
        form.hidden = true;
      } else {
        form.reset();
        const det = near(form, 'details');
        if (det) det.open = false;
      }
      // The form closed may have held a fold open; one that now hides the
      // opener hands focus to the toggle standing in for it.
      paint();
      if (opener && opener.isConnected !== false) (foldedOver(opener) || opener).focus();
      opener = null;
    };
    // fold hides a list's body. A picker in it is dismissed as by Cancel
    // and an idle menu in it closes, so nothing hidden holds the section
    // off live.js; an editor or typed menu keeps the body in view.
    const fold = (toggle, body) => {
      const pick = doc.getElementById('bl-pick');
      if (pick && !pick.hidden && body.contains(pick)) { opener = null; close(pick); }
      Array.from(body.querySelectorAll('details')).forEach(d => {
        if (d.open && !Array.from(d.querySelectorAll('input')).some(typed)) d.open = false;
      });
      toggle.focus();
    };
    doc.addEventListener('click', ev => {
      const t = ev.target;
      const toggle = near(t, '[data-bl-toggle]');
      if (toggle) {
        const box = near(toggle, '[data-bl-fold]');
        const body = doc.getElementById(toggle.getAttribute('aria-controls'));
        if (!box || !body) return;
        const folding = toggle.getAttribute('aria-expanded') !== 'false';
        folds.set(box.id, folding);
        if (folding) fold(toggle, body);
        paint();
      } else if (near(t, '[data-bl-move]')) {
        const row = near(t, '.bl-row');
        const pick = doc.getElementById('bl-pick');
        if (!row || !pick) return;
        opener = near(t, '[data-bl-move]');
        pick.querySelector('input[name="ref"]').value = row.dataset.blRef;
        pick.querySelector('[data-bl-pick-ref]').textContent = row.dataset.blRef;
        near(row, '.bl-rows').after(pick);
        pick.hidden = false;
        pick.querySelector('select').focus();
      } else if (near(t, '[data-bl-edit]')) {
        const group = near(t, '.bl-group');
        const form = group && group.querySelector('.bl-edit');
        const menu = near(t, 'details');
        if (!form) return;
        if (menu) menu.open = false;
        opener = menu ? menu.querySelector('summary') : null;
        form.hidden = false;
        const name = form.querySelector('input[name="name"]');
        name.focus();
        name.select();
      } else if (near(t, '[data-bl-cancel]')) {
        close(near(t, 'form'));
      }
    });
    doc.addEventListener('keydown', ev => {
      if (ev.key !== 'Escape') return;
      const form = near(ev.target, '.bl-form');
      if (form) { ev.preventDefault(); close(form); }
    });
    // A Backlog menu closed without submitting drops what was typed in it
    // (a half-filled New subgroup), and a fold it held open now applies.
    // toggle does not bubble, so this listens in the capture phase.
    doc.addEventListener('toggle', ev => {
      const d = ev.target;
      if (!d || d.open || !near(d, '#backlog')) return;
      d.querySelectorAll('form').forEach(f => f.reset());
      paint();
    }, true);
    // The folds apply before the landing resolves. A committed post lands
    // on the run or heading it changed, or, when a folded list hides it,
    // on that list's heading, scrolled to. After a picker or menu post,
    // whose focus was in the section, focus the control a keyboard user
    // would take next; after a drag, leave focus where the page puts it so
    // the section keeps refreshing.
    paint();
    if (win && win.location) {
      const pointer = pointerPost(store);
      const target = landing(doc, win.location.hash);
      if (target && 'blToggle' in target.dataset && target.scrollIntoView) target.scrollIntoView({ block: 'center' });
      if (target && !pointer) target.focus({ preventScroll: true });
    }
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { dropBefore, moveTarget, dropTarget, submitDrop, submitBacklog, pointerPost, landing, createFolds, foldKey, install };
  if (root.document) install(root.document, root);
})(globalThis);
