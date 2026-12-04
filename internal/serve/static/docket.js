(function (root) {
  'use strict';
  // Drag to reorder is the Board's way to move an entry: dropping fills the
  // hidden #docket-move form (ref, and the entry it now goes before, "" for
  // the end) and submits it. Listeners are delegated on the document, so a
  // live refresh that replaces the section keeps working.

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

  function submitMove(doc, ref, before) {
    const form = doc.getElementById('docket-move');
    if (!form) return false;
    form.querySelector('input[name="ref"]').value = ref;
    form.querySelector('input[name="before"]').value = before;
    form.submit();
    return true;
  }

  function install(doc) {
    let dragged = null;
    const rowOf = el => el && el.closest ? el.closest('.docket-row') : null;
    const inSection = el => !!(el && el.closest && el.closest('#docket'));
    const rows = () => Array.from(doc.querySelectorAll('.docket-row'));
    const clear = () => doc.querySelectorAll('.docket-row.drop-before, .docket-row.drop-after')
      .forEach(r => r.classList.remove('drop-before', 'drop-after'));
    // target resolves the pointer to the move it would post, or null.
    const target = y => {
      const all = rows();
      const boxes = all.map(r => { const b = r.getBoundingClientRect(); return { ref: r.dataset.ref, top: b.top, height: b.height }; });
      return { all, before: moveTarget(boxes.map(b => b.ref), dragged, dropBefore(boxes, y)) };
    };
    doc.addEventListener('dragstart', ev => {
      const row = rowOf(ev.target);
      if (!row) return;
      dragged = row.dataset.ref;
      row.classList.add('dragging');
      if (ev.dataTransfer) { ev.dataTransfer.effectAllowed = 'move'; ev.dataTransfer.setData('text/plain', dragged); }
    });
    doc.addEventListener('dragover', ev => {
      if (dragged === null || !inSection(ev.target)) return;
      ev.preventDefault();
      clear();
      const { all, before } = target(ev.clientY);
      if (before === null || all.length === 0) return;
      if (before === '') all[all.length - 1].classList.add('drop-after');
      else all.find(r => r.dataset.ref === before).classList.add('drop-before');
    });
    doc.addEventListener('dragend', ev => {
      const row = rowOf(ev.target);
      if (row) row.classList.remove('dragging');
      clear();
      dragged = null;
    });
    doc.addEventListener('drop', ev => {
      if (dragged === null || !inSection(ev.target)) return;
      ev.preventDefault();
      const { before } = target(ev.clientY);
      const ref = dragged;
      dragged = null;
      clear();
      if (before !== null) submitMove(doc, ref, before);
    });
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { dropBefore, moveTarget, submitMove, install };
  if (root.document) install(root.document);
})(globalThis);
