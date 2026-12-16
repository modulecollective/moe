// run.js: a staged run's header, on the run page only. The listeners sit on
// the document, outside the live region live.js swaps, so they keep working
// on every fresh copy of #run-more.
//
// More closes on a click or focus outside it and on Escape, which returns
// focus to its summary. A tap on a disabled control focuses it, so its
// reason shows where a tap alone would not focus a button (iOS Safari).
// Without script More stays an in-flow disclosure.
(function (root) {
  'use strict';

  // dismiss closes an open More unless target is inside it; it reports
  // whether it closed one.
  function dismiss(doc, target) {
    const more = doc.getElementById('run-more');
    if (!more || !more.open || (target && more.contains(target))) return false;
    more.open = false;
    return true;
  }
  // escape closes the open More the event came from and focuses its summary.
  function escape(doc, event) {
    const more = doc.getElementById('run-more');
    if (event.key !== 'Escape' || !more || !more.open || !more.contains(event.target)) return false;
    event.preventDefault();
    more.open = false;
    more.querySelector('summary').focus();
    return true;
  }
  function wire(doc) {
    doc.addEventListener('click', e => {
      dismiss(doc, e.target);
      const off = e.target.closest && e.target.closest('#actions [aria-disabled="true"]');
      if (off) off.focus();
    });
    doc.addEventListener('focusin', e => dismiss(doc, e.target));
    doc.addEventListener('keydown', e => escape(doc, e));
  }

  const exported = { dismiss, escape, wire };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (root.document) wire(root.document);
})(globalThis);
