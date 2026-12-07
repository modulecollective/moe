(function (root) {
  'use strict';
  // Dragging is the Board's way to change the docket. An entry dragged
  // within the section moves; a row carrying data-docket-add (a running or
  // asking run not on the docket, or a Backlog run) dropped on the section
  // is added where it lands, except over the undocketed rows themselves
  // (.docket-others), where releasing a row on itself would add it first.
  // Dropping fills the hidden #docket-move form (action, ref, and the entry
  // it now goes before, "" for the end) and submits it.
  // Listeners are delegated on the document, so a live refresh that
  // replaces the section keeps working.

  // dropBefore is where a row released at height y lands: before the first
  // row whose vertical midpoint is below y, else "" for the end. rows are
  // {ref, top, height} in docket order. One rule covers every position,
  // above the first row and below the last included.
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

  function install(doc) {
    let drag = null;
    const sourceOf = el => el && el.closest ? el.closest('.docket-row, [data-docket-add]') : null;
    const overOthers = el => !!(el && el.closest && el.closest('.docket-others'));
    // accepts is whether the pointer over el may take the drag: inside the
    // section, and for an add not over the undocketed rows.
    const accepts = el => !!(el && el.closest && el.closest('#docket')) && !(drag.add && overOthers(el));
    const rows = () => Array.from(doc.querySelectorAll('.docket-row'));
    const section = () => doc.getElementById('docket');
    const clear = () => {
      doc.querySelectorAll('.docket-row.drop-before, .docket-row.drop-after')
        .forEach(r => r.classList.remove('drop-before', 'drop-after'));
      const s = section();
      if (s) s.classList.remove('drop-target');
    };
    // target resolves the pointer to the drop it would post, or null.
    const target = y => {
      const all = rows();
      const boxes = all.map(r => { const b = r.getBoundingClientRect(); return { ref: r.dataset.ref, top: b.top, height: b.height }; });
      return { all, before: dropTarget(boxes.map(b => b.ref), drag, dropBefore(boxes, y)) };
    };
    doc.addEventListener('dragstart', ev => {
      const src = sourceOf(ev.target);
      if (!src) return;
      const add = src.dataset.docketAdd;
      drag = add ? { ref: add, add: true } : { ref: src.dataset.ref, add: false };
      src.classList.add('dragging');
      if (ev.dataTransfer) { ev.dataTransfer.effectAllowed = add ? 'copy' : 'move'; ev.dataTransfer.setData('text/plain', drag.ref); }
    });
    doc.addEventListener('dragover', ev => {
      if (drag === null) return;
      if (!accepts(ev.target)) { clear(); return; }
      ev.preventDefault();
      clear();
      const { all, before } = target(ev.clientY);
      if (before === null) return;
      if (all.length === 0) { section().classList.add('drop-target'); return; }
      if (before === '') all[all.length - 1].classList.add('drop-after');
      else all.find(r => r.dataset.ref === before).classList.add('drop-before');
    });
    doc.addEventListener('dragleave', ev => {
      if (drag !== null && !accepts(ev.relatedTarget)) clear();
    });
    doc.addEventListener('dragend', ev => {
      const src = sourceOf(ev.target);
      if (src) src.classList.remove('dragging');
      clear();
      drag = null;
    });
    doc.addEventListener('drop', ev => {
      if (drag === null || !accepts(ev.target)) return;
      ev.preventDefault();
      const { before } = target(ev.clientY);
      const d = drag;
      drag = null;
      clear();
      if (before !== null) submitDrop(doc, d.add ? 'add' : 'move', d.ref, before);
    });
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { dropBefore, moveTarget, dropTarget, submitDrop, install };
  if (root.document) install(root.document);
})(globalThis);
