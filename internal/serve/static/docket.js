(function (root) {
  'use strict';
  // Drag to reorder is an enhancement over the move post: dropping a row
  // fills the hidden #docket-move form (ref, and the entry it now goes
  // before, "" for the end) and submits it. Without script the Up and Down
  // posts do the same work. Listeners are delegated on the document, so a
  // live refresh that replaces the section keeps working.

  // moveTarget is the ref a dropped row goes before: the row under the
  // pointer when dropped on its top half, else that row's successor.
  // Returns null for a drop that changes nothing.
  function moveTarget(refs, dragged, over, upperHalf) {
    if (dragged === over) return null;
    const rest = refs.filter(r => r !== dragged);
    let i = rest.indexOf(over);
    if (i < 0) return null;
    if (!upperHalf) i++;
    const before = i < rest.length ? rest[i] : '';
    const now = refs.indexOf(dragged);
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
    const refs = () => Array.from(doc.querySelectorAll('.docket-row')).map(r => r.dataset.ref);
    const clear = () => doc.querySelectorAll('.docket-row.drop-before').forEach(r => r.classList.remove('drop-before'));
    doc.addEventListener('dragstart', ev => {
      const row = rowOf(ev.target);
      if (!row) return;
      dragged = row.dataset.ref;
      row.classList.add('dragging');
      if (ev.dataTransfer) { ev.dataTransfer.effectAllowed = 'move'; ev.dataTransfer.setData('text/plain', dragged); }
    });
    doc.addEventListener('dragover', ev => {
      const row = rowOf(ev.target);
      if (!row || dragged === null) return;
      ev.preventDefault();
      clear();
      row.classList.add('drop-before');
    });
    doc.addEventListener('dragend', ev => {
      const row = rowOf(ev.target);
      if (row) row.classList.remove('dragging');
      clear();
      dragged = null;
    });
    doc.addEventListener('drop', ev => {
      const row = rowOf(ev.target);
      if (!row || dragged === null) return;
      ev.preventDefault();
      const box = row.getBoundingClientRect();
      const upper = ev.clientY < box.top + box.height / 2;
      const before = moveTarget(refs(), dragged, row.dataset.ref, upper);
      const ref = dragged;
      dragged = null;
      clear();
      if (before !== null) submitMove(doc, ref, before);
    });
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { moveTarget, submitMove, install };
  if (root.document) install(root.document);
})(globalThis);
