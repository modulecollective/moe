// copy.js: the copy button. Chat's messages, every rendered code block
// (`.prose pre`, not a Mermaid block) and every `[data-copy]` marker (the run
// page's slug) use it. live.js loads this script once a code block or a
// marker is on the page; chat's page names it up front, before moe.js.
// navigator.clipboard exists only in a secure context, so on plain HTTP off
// loopback (the tailnet reach) a write goes through a selected off-screen
// textarea and execCommand('copy'), which a click handler may still call.
(function (root) {
  'use strict';

  const CODE = '.prose pre:not([data-diagram])';
  const MARK = '[data-copy]';
  function createCopy(env) {
    const doc = env.doc;
    // fallback copies with the textarea recipe, returning the browser's own
    // verdict, and gives focus back to whatever held it.
    function fallback(text) {
      const area = doc.createElement('textarea');
      area.value = text;
      area.setAttribute('readonly', '');
      area.setAttribute('aria-hidden', 'true');
      // 16px keeps iOS from zooming onto the field.
      area.style.cssText = 'position:fixed;top:0;left:-9999px;opacity:0;font-size:16px';
      const active = doc.activeElement;
      doc.body.appendChild(area);
      let ok = false;
      try {
        area.select();
        area.setSelectionRange(0, text.length);
        ok = !!doc.execCommand('copy');
      } catch (_) { ok = false; }
      area.remove();
      if (active && active !== doc.body && active.focus) active.focus();
      return ok;
    }
    // copyText resolves to whether the text reached the clipboard. With no
    // clipboard API the fallback runs synchronously, inside the click.
    async function copyText(text) {
      const clip = env.navigator && env.navigator.clipboard;
      if (clip && clip.writeText) {
        try { await clip.writeText(text); return true; } catch (_) { /* fall through */ }
      }
      return fallback(text);
    }
    // flash marks the outcome on the button for 1.2 s.
    function flash(button, ok, label) {
      button.classList.remove('done', 'failed');
      button.classList.add(ok ? 'done' : 'failed');
      button.title = ok ? label : 'Copy failed';
      env.setTimeout(() => { button.classList.remove('done', 'failed'); button.title = label; }, 1200);
    }
    function button(getText, label) {
      const b = doc.createElement('button');
      b.className = 'icon-btn';
      b.type = 'button'; b.title = label; b.setAttribute('aria-label', label);
      b.innerHTML = '<svg class="icon" aria-hidden="true"><use href="#i-copy"></use></svg>';
      b.addEventListener('click', async event => {
        // A pointer click lets go of focus: live.js holds back a region that
        // has it. Keyboard activation (detail 0) keeps it.
        if (event && event.detail !== 0 && b.blur) b.blur();
        flash(b, await copyText(getText()), label);
      });
      return b;
    }
    // decorateCode gives every rendered code block in scope (scope included)
    // a copy button, once. Mermaid blocks are left to diagram.js.
    function decorateCode(scope) {
      const pres = Array.from(scope.querySelectorAll ? scope.querySelectorAll(CODE) : []);
      if (scope.matches && scope.matches(CODE)) pres.unshift(scope);
      for (const pre of pres) {
        if (pre.querySelector('.code-copy')) continue;
        const b = button(() => (pre.querySelector('code') || pre).textContent, 'Copy code');
        b.classList.add('code-copy');
        pre.appendChild(b);
      }
    }
    // decorateCopy fills every `[data-copy]` marker in scope (scope included)
    // with a button that copies the marker's value, once. The server writes
    // the value; `data-copy-label` names the control.
    function decorateCopy(scope) {
      const marks = Array.from(scope.querySelectorAll ? scope.querySelectorAll(MARK) : []);
      if (scope.matches && scope.matches(MARK)) marks.unshift(scope);
      for (const el of marks) {
        if (el.querySelector('.icon-btn')) continue;
        const label = el.getAttribute('data-copy-label') || 'Copy';
        const control = button(() => el.getAttribute('data-copy'), label);
        if (el.getAttribute('data-copy-text') === 'true') {
          control.classList.add('copy-with-label');
          control.appendChild(doc.createTextNode(label));
        }
        el.appendChild(control);
      }
    }
    return { copyText, button, decorateCode, decorateCopy };
  }

  if (typeof module !== 'undefined' && module.exports) module.exports = { createCopy };
  if (!root.document) return;
  const doc = root.document;
  const copy = createCopy({ doc, navigator: root.navigator, setTimeout: (fn, ms) => root.setTimeout(fn, ms) });
  root.moeCopy = copy;
  // A live refresh replaces a region's nodes, and their buttons with them.
  copy.decorateCode(doc);
  copy.decorateCopy(doc);
  doc.addEventListener('moe:swapped', () => { copy.decorateCode(doc); copy.decorateCopy(doc); });
})(globalThis);
