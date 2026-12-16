// usage.js: the Usage page's yearly calendar.
//
// A placeholder (data-cal-src) is filled once from the server-rendered
// ?fragment=calendar; a failed load keeps the placeholder's script-free
// link and says so, and never draws squares it could not count. A ready
// grid gets one tooltip, shown on hover, keyboard focus or tap and
// dismissed on pointer exit, Escape, blur or a tap elsewhere. The grid is
// a single tab stop that starts at today: left and right move a week, up
// and down a day, and the edges stop. The table sort script is separate
// and never sees this table.
(function () {
  'use strict';
  var sec = document.getElementById('usage-calendar');
  if (!sec) return;
  var src = sec.getAttribute('data-cal-src');
  if (src) load(sec, src); else wire(sec);

  function load(placeholder, url) {
    placeholder.setAttribute('aria-busy', 'true');
    fetch(url, { cache: 'no-store', credentials: 'same-origin' }).then(function (res) {
      if (!res.ok) throw new Error('HTTP ' + res.status);
      return res.text();
    }).then(function (html) {
      var t = document.createElement('template');
      t.innerHTML = html;
      var fresh = t.content.querySelector('#usage-calendar');
      if (!fresh || fresh.hasAttribute('data-cal-src')) throw new Error('no calendar in the response');
      placeholder.replaceWith(fresh);
      wire(fresh);
    }).catch(function () {
      placeholder.removeAttribute('aria-busy');
      placeholder.removeAttribute('data-cal-src');
      var msg = placeholder.querySelector('.cal-loading');
      if (msg) msg.textContent = 'Couldn’t load the yearly heatmap. ';
    });
  }

  function wire(cal) {
    var grid = cal.querySelector('.cal-grid');
    var scroller = cal.querySelector('.cal-scroll');
    if (!grid || !scroller) return;
    var rows = grid.tBodies[0].rows;
    var current = grid.querySelector('td[tabindex="0"]');
    var shown = null;
    var tip = document.createElement('div');
    tip.className = 'cal-tip';
    // The cell's own accessible name already says this; the tooltip is
    // for the eye.
    tip.setAttribute('aria-hidden', 'true');
    tip.hidden = true;
    cal.appendChild(tip);

    // Newest end first: today is in view on a narrow screen.
    scroller.scrollLeft = scroller.scrollWidth;

    function real(td) { return !!td && td.tagName === 'TD' && td.hasAttribute('aria-label'); }
    function cellFrom(target) { return target && target.closest ? target.closest('td') : null; }

    function show(td) {
      shown = td;
      tip.textContent = td.getAttribute('aria-label');
      tip.hidden = false;
      place();
    }
    function hide() {
      shown = null;
      tip.hidden = true;
    }
    // Above the square, centred on it and clamped to the viewport; below
    // it when there is no room above.
    function place() {
      if (!shown) return;
      var r = shown.getBoundingClientRect();
      var vw = document.documentElement.clientWidth;
      var tw = tip.offsetWidth, th = tip.offsetHeight;
      var cx = r.left + r.width / 2;
      var left = Math.max(4, Math.min(cx - tw / 2, vw - tw - 4));
      var top = r.top - th - 7;
      var below = top < 4;
      if (below) top = r.bottom + 7;
      tip.classList.toggle('below', below);
      tip.style.left = left + 'px';
      tip.style.top = top + 'px';
      tip.style.setProperty('--arrow', Math.max(8, Math.min(cx - left, tw - 8)) + 'px');
    }
    // Scroll a day clear of the sticky weekday column and the far edge.
    function reveal(td) {
      var s = scroller.getBoundingClientRect(), r = td.getBoundingClientRect();
      var lead = rows[0].cells[0].getBoundingClientRect().right + 3;
      if (r.left < lead) scroller.scrollLeft -= lead - r.left;
      else if (r.right > s.right) scroller.scrollLeft += r.right - s.right;
    }
    function move(td) {
      if (current && current !== td) current.tabIndex = -1;
      td.tabIndex = 0;
      current = td;
      td.focus({ preventScroll: true });
    }

    grid.addEventListener('mouseover', function (e) {
      var td = cellFrom(e.target);
      if (real(td) && td !== shown) show(td);
    });
    grid.addEventListener('mouseout', function (e) {
      var td = cellFrom(e.target);
      if (td && td === shown && !td.contains(e.relatedTarget)) hide();
    });
    grid.addEventListener('focusin', function (e) {
      if (!real(e.target)) return;
      if (e.target !== current) move(e.target);
      reveal(e.target);
      show(e.target);
    });
    grid.addEventListener('focusout', function (e) {
      if (e.target === shown) hide();
    });
    grid.addEventListener('keydown', function (e) {
      var td = e.target;
      if (!real(td)) return;
      var r = td.parentNode.sectionRowIndex, c = td.cellIndex;
      switch (e.key) {
        case 'ArrowLeft': c--; break;
        case 'ArrowRight': c++; break;
        case 'ArrowUp': r--; break;
        case 'ArrowDown': r++; break;
        default: return;
      }
      e.preventDefault();
      var next = rows[r] && rows[r].cells[c];
      if (real(next)) move(next);
    });
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape' && shown) hide();
    });
    document.addEventListener('pointerdown', function (e) {
      if (shown && !shown.contains(e.target)) hide();
    });
    scroller.addEventListener('scroll', place, { passive: true });
    window.addEventListener('scroll', place, { passive: true });
    window.addEventListener('resize', place);
  }
})();
