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

  // submitBacklog posts one Backlog gesture through #backlog-op; fields
  // not named are sent empty.
  function submitBacklog(doc, fields) {
    const form = doc.getElementById('backlog-op');
    if (!form) return false;
    for (const name of ['action', 'ref', 'group', 'subgroup', 'to_group', 'to_subgroup', 'before', 'members']) {
      form.querySelector('input[name="' + name + '"]').value = fields[name] || '';
    }
    form.submit();
    return true;
  }

  const boxes = (els, key) => els.map(el => { const b = el.getBoundingClientRect(); return { ref: key(el), top: b.top, height: b.height }; });
  const near = (el, sel) => (el && el.closest ? el.closest(sel) : null);

  function install(doc) {
    let drag = null;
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
      if (drag.kind === 'heading') return { mark, post: () => submitBacklog(doc, { action: 'docket-group', group: drag.group, subgroup: drag.sub, members: drag.members, before }) };
      return { mark, post: () => submitDrop(doc, add ? 'add' : 'move', drag.ref, before) };
    };

    // backlogDrop resolves a pointer over the Backlog to its post, or null.
    const backlogDrop = (el, y) => {
      if (!near(el, '#backlog') || !doc.getElementById('backlog-op')) return null;
      if (drag.kind === 'heading') return headingDrop(el, y);
      if (drag.kind === 'entry' && !drag.returnable) return null;
      let list = near(el, '.bl-rows');
      let onHead = null;
      if (!list) {
        const head = near(el, '.bl-head');
        if (!head) return null;
        const group = near(head, '.bl-group');
        list = group ? group.querySelector('.bl-rows') : doc.querySelector('#backlog > .bl-rows');
        onHead = group || head;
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
      return { mark, post: () => submitBacklog(doc, fields) };
    };

    // headingDrop places a dragged heading among its possible siblings: a
    // group among the groups, a subgroup among a group's subgroups.
    const headingDrop = (el, y) => {
      let sibs, parent = '';
      if (!drag.sub) {
        sibs = Array.from(doc.querySelectorAll('#backlog .bl-group:not(.bl-sub)'));
      } else {
        const g = near(el, '.bl-group:not(.bl-sub)');
        if (!g) return null;
        parent = g.dataset.blGroup;
        sibs = Array.from(g.querySelectorAll('.bl-sub'));
      }
      const name = h => (drag.sub ? h.dataset.blSub : h.dataset.blGroup);
      const b = boxes(sibs, name);
      let before = dropBefore(b, y);
      if (!drag.sub || parent === drag.group) before = moveTarget(b.map(x => x.ref), drag.sub || drag.group, before);
      if (before === null) return { mark: null };
      const mark = sibs.length === 0 ? { el: near(el, '.bl-group'), cls: 'drop-target' }
        : before === '' ? { el: sibs[sibs.length - 1], cls: 'drop-after' } : { el: sibs.find(h => name(h) === before), cls: 'drop-before' };
      return { mark, post: () => submitBacklog(doc, { action: 'move-heading', group: drag.group, subgroup: drag.sub, to_group: parent, before }) };
    };

    const resolve = ev => docketDrop(ev.target, ev.clientY) || backlogDrop(ev.target, ev.clientY);

    doc.addEventListener('dragstart', ev => {
      end();
      const head = near(ev.target, '.bl-head[draggable="true"]');
      const src = head ? near(head, '.bl-group') : near(ev.target, '.docket-row, [data-docket-add], .bl-row[draggable="true"]');
      if (!src) return;
      const base = { src, docket: section(), backlog: doc.getElementById('backlog') };
      if (head) {
        drag = { ...base, kind: 'heading', group: src.dataset.blGroup, sub: src.dataset.blSub || '', members: src.dataset.blMembers || '' };
      } else if (src.dataset.ref) {
        drag = { ...base, kind: 'entry', ref: src.dataset.ref, returnable: src.dataset.returnable !== undefined };
      } else {
        drag = { ...base, kind: 'run', ref: src.dataset.docketAdd || src.dataset.blRef, add: !!src.dataset.docketAdd };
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
    // A live swap that replaced the source or either section ends the drag.
    doc.addEventListener('moe:swapped', () => { if (drag && !fresh(drag)) end(); });

    // The Move… picker, the heading editor and their Cancel and Escape.
    let opener = null;
    const close = form => {
      if (!form) return;
      if (form.classList.contains('bl-edit')) {
        form.querySelector('input[name="name"]').value = form.dataset.name;
        form.querySelector('input[name="note"]').value = form.dataset.note;
        form.hidden = true;
      } else if (form.id === 'bl-pick') {
        form.hidden = true;
      } else {
        form.reset();
        const det = near(form, 'details');
        if (det) det.open = false;
      }
      if (opener && opener.isConnected !== false) opener.focus();
      opener = null;
    };
    doc.addEventListener('click', ev => {
      const t = ev.target;
      if (near(t, '[data-bl-move]')) {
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
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { dropBefore, moveTarget, dropTarget, submitDrop, submitBacklog, install };
  if (root.document) install(root.document);
})(globalThis);
