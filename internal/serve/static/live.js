// live.js: the shell's behaviour on every page.
//
// One EventSource on /events carries change signals, never content. A
// `board` signal refetches the page with ?live=1 and swaps each region (an
// element with an id and data-live) whose id the response carries; a region
// the operator is in (focus, a selection, an edited field) is left alone
// until the next signal. Signals that land while a fetch runs collapse into
// one follow-up fetch. The stream closes while the tab is hidden and
// reconnects, with one refetch, when it shows again. A visible page also
// refetches once when its stream reopens after an error. Each signal is
// re-dispatched on the document as `moe:<topic>` for chat, and every
// refetch that swapped regions dispatches `moe:swapped` after it.
//
// Recents' Show more sets its link's recents on the page's address and
// refreshes: the live URL copies the page's query, so this and every later
// refresh render Recents at the longer cap. That one refresh swaps Recents although
// the clicked link has focus, and focus moves to the first new row.
//
// Also here: loading diagram.js once a diagram block is on the page and
// copy.js once a code block is, the theme toggle, the narrow-screen drawer,
// the rail, and the search dropdown. Without script every one of these
// degrades to a link, a block nav or a plain GET form (a code block to no
// copy button).
(function (root) {
  'use strict';

  function edited(field) {
    if (field.type === 'hidden' || field.type === 'submit' || field.type === 'button') return false;
    if (field.tagName === 'SELECT') return Array.from(field.options || []).some(o => o.selected !== o.defaultSelected);
    if (field.type === 'checkbox' || field.type === 'radio') return field.checked !== field.defaultChecked;
    return field.value !== field.defaultValue;
  }
  function busy(el, doc, selection) {
    const active = doc.activeElement;
    if (active && active !== doc.body && el.contains(active)) return true;
    if (selection && !selection.isCollapsed && (el.contains(selection.anchorNode) || el.contains(selection.focusNode))) return true;
    return Array.from(el.querySelectorAll('input, textarea, select')).some(edited);
  }
  // keepOpen reopens, in the fresh region, each <details> open in the old
  // one: matched by id, else by position.
  function keepOpen(old, fresh) {
    const before = Array.from(old.querySelectorAll('details'));
    const after = Array.from(fresh.querySelectorAll('details'));
    before.forEach((d, i) => {
      if (!d.open) return;
      const match = d.id ? after.find(f => f.id === d.id) : after[i];
      if (match) match.open = true;
    });
  }
  // swapRegions replaces each live region the fresh nodes carry. It returns
  // the ids it left alone because the operator was in them; force names a
  // region the operator asked to have swapped anyway.
  function swapRegions(doc, fresh, selection, force) {
    const skipped = [];
    for (const node of fresh) {
      if (!node.id) continue;
      const old = doc.getElementById(node.id);
      if (!old || !old.hasAttribute('data-live')) continue;
      if (node.id !== force && busy(old, doc, selection)) { skipped.push(node.id); continue; }
      keepOpen(old, node);
      const top = old.scrollTop;
      old.replaceWith(node);
      if (top) node.scrollTop = top;
    }
    return skipped;
  }
  function rowsOf(region) {
    return region ? Array.from(region.querySelectorAll('li a')) : [];
  }
  function liveURL(location) {
    const params = new URLSearchParams(location.search);
    params.set('live', '1');
    return location.pathname + '?' + params.toString();
  }

  // createLive wires the signal stream to region refreshes. env carries the
  // browser pieces (doc, fetch, EventSource, parse, getSelection, location,
  // CustomEvent) so a test can drive it on a stub.
  function createLive(env) {
    const doc = env.doc;
    let source = null;
    let fetching = false;
    let again = false;
    let stale = false;
    // reveal is a pending Show more: the region to swap regardless, and how
    // many rows it had, so focus can land on the first new one.
    let reveal = null;
    const live = { fetches: 0 };
    async function refresh() {
      if (fetching) { again = true; return; }
      fetching = true;
      try {
        do {
          again = false;
          live.fetches++;
          const want = reveal;
          try {
            const response = await env.fetch(liveURL(env.location), { cache: 'no-store' });
            if (!response.ok) continue;
            const skipped = swapRegions(doc, env.parse(await response.text()), env.getSelection(), want && want.id);
            stale = skipped.length > 0;
            doc.dispatchEvent(new env.CustomEvent('moe:swapped'));
            if (want && reveal === want) {
              reveal = null;
              const rows = rowsOf(doc.getElementById(want.id));
              const first = rows[Math.min(want.from, rows.length - 1)];
              if (first) first.focus();
            }
          } catch (_) {
            // A queued refresh still runs after a failed attempt.
          }
        } while (again);
      } finally { fetching = false; }
    }
    // more follows a Show more link in place. It takes only the link's
    // recents and sets it on the page's current address: the href was
    // rendered earlier, and another control (the Closed list's Show more)
    // may have changed the query or fragment since.
    function more(link) {
      const region = link.closest('[data-live]');
      const recents = new URL(link.getAttribute('href'), 'http://x').searchParams.get('recents');
      if (!region || !recents) return;
      const params = new URLSearchParams(env.location.search);
      params.set('recents', recents);
      env.replaceURL(env.location.pathname + '?' + params.toString() + (env.location.hash || ''));
      reveal = { id: region.id, from: rowsOf(region).length };
      return refresh();
    }
    function signal(topic) {
      doc.dispatchEvent(new env.CustomEvent('moe:' + topic));
      if (topic === 'board') return refresh();
    }
    function connect() {
      if (source) return;
      const stream = new env.EventSource('/events');
      source = stream;
      let interrupted = false;
      stream.addEventListener('error', () => { interrupted = true; });
      stream.addEventListener('open', () => {
        if (!interrupted) return;
        interrupted = false;
        if (source === stream && !doc.hidden) refresh();
      });
      stream.addEventListener('board', () => signal('board'));
      stream.addEventListener('chat', () => signal('chat'));
    }
    function disconnect() {
      if (source) { source.close(); source = null; }
    }
    doc.addEventListener('visibilitychange', () => {
      if (doc.hidden) disconnect();
      else { connect(); refresh(); }
    });
    // A region skipped because the operator was in it catches up once they
    // leave it.
    doc.addEventListener('focusout', () => { if (stale) env.setTimeout(() => { if (stale) refresh(); }, 400); });
    live.refresh = refresh; live.signal = signal; live.more = more; live.connect = connect; live.disconnect = disconnect;
    live.connected = () => !!source;
    return live;
  }

  // moveSelection steps an option index with wraparound; -1 is none.
  function moveSelection(count, current, delta) {
    if (!count) return -1;
    if (current < 0) return delta > 0 ? 0 : count - 1;
    return (current + delta + count) % count;
  }
  // focusesSearch reports whether a `/` keypress on target should focus the
  // nav's search: never while the operator is typing somewhere.
  function focusesSearch(event) {
    if (event.key !== '/' || event.ctrlKey || event.metaKey || event.altKey) return false;
    const t = event.target || {};
    const tag = (t.tagName || '').toUpperCase();
    return !(tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || t.isContentEditable);
  }
  // createSearch drives the nav dropdown: debounced fragment fetches, arrow
  // keys over the options, Enter to open the selected one.
  function createSearch(env, input, pop) {
    let timer = null;
    let index = -1;
    let seq = 0;
    const options = () => Array.from(pop.querySelectorAll('[role="option"]'));
    function paint() {
      options().forEach((o, i) => o.setAttribute('aria-selected', i === index ? 'true' : 'false'));
    }
    async function run() {
      const q = input.value.trim();
      const mine = ++seq;
      if (!q) { pop.hidden = true; pop.innerHTML = ''; index = -1; return; }
      try {
        const response = await env.fetch('/search?fragment=1&q=' + encodeURIComponent(q), { cache: 'no-store' });
        const html = await response.text();
        if (mine !== seq) return;
        pop.innerHTML = html;
        pop.hidden = false;
        index = -1;
        paint();
      } catch (_) { /* the form still submits to /search */ }
    }
    input.addEventListener('input', () => {
      if (timer) env.clearTimeout(timer);
      timer = env.setTimeout(run, 150);
    });
    input.addEventListener('keydown', event => {
      const list = options();
      if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
        if (pop.hidden || !list.length) return;
        event.preventDefault();
        index = moveSelection(list.length, index, event.key === 'ArrowDown' ? 1 : -1);
        paint();
      } else if (event.key === 'Enter' && index >= 0 && list[index] && !pop.hidden) {
        event.preventDefault();
        env.navigate(list[index].getAttribute('href'));
      } else if (event.key === 'Escape' && !pop.hidden) {
        event.preventDefault();
        pop.hidden = true; index = -1;
      }
    });
    input.addEventListener('blur', () => env.setTimeout(() => { pop.hidden = true; }, 150));
    return { run, state: () => ({ index, hidden: pop.hidden }) };
  }

  const exported = { edited, busy, swapRegions, keepOpen, liveURL, createLive, moveSelection, focusesSearch, createSearch };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (!root.document || !root.EventSource) return;
  const doc = root.document;
  const html = doc.documentElement;
  const parse = text => {
    const t = doc.createElement('template');
    t.innerHTML = text;
    return Array.from(t.content.children);
  };
  const env = {
    doc, parse, fetch: root.fetch.bind(root), EventSource: root.EventSource, CustomEvent: root.CustomEvent,
    location: root.location, getSelection: () => root.getSelection(), setTimeout: root.setTimeout.bind(root),
    clearTimeout: root.clearTimeout.bind(root), navigate: href => { root.location.href = href; },
    replaceURL: href => root.history.replaceState(root.history.state, '', href),
  };
  const live = createLive(env);
  // The canvas page's script refreshes through the same path.
  root.moeLive = live;
  if (!doc.hidden) live.connect();
  root.addEventListener('pagehide', live.disconnect);
  root.addEventListener('pageshow', e => { if (e.persisted) { live.connect(); live.refresh(); } });
  doc.addEventListener('click', e => {
    const link = e.target.closest && e.target.closest('#nav-more');
    if (!link || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    live.more(link);
  });

  // Scripts a page needs only once a block of theirs is on it: diagram.js
  // draws marked blocks, copy.js puts a copy button on each code block and
  // `[data-copy]` marker. A script the page already names (chat names
  // copy.js) is not added again.
  const onDemand = [{ sel: 'pre[data-diagram]', src: '/static/diagram.js' }, { sel: '.prose pre, [data-copy]', src: '/static/copy.js' }];
  const wantScripts = () => {
    for (const want of onDemand) {
      if (want.loaded || !doc.querySelector(want.sel)) continue;
      want.loaded = true;
      if (doc.querySelector('script[src="' + want.src + '"]')) continue;
      const s = doc.createElement('script');
      s.src = want.src;
      doc.head.appendChild(s);
    }
  };
  new root.MutationObserver(wantScripts).observe(html, { childList: true, subtree: true });
  wantScripts();

  // Theme: the segmented Light / Dark control in the nav foot.
  function paintTheme() {
    for (const b of doc.querySelectorAll('[data-theme-set]')) b.setAttribute('aria-pressed', b.dataset.themeSet === html.dataset.theme ? 'true' : 'false');
  }
  doc.addEventListener('click', e => {
    const b = e.target.closest && e.target.closest('[data-theme-set]');
    if (!b) return;
    html.dataset.theme = b.dataset.themeSet;
    try { localStorage.setItem('moe-theme', b.dataset.themeSet); } catch (_) {}
    paintTheme();
  });
  paintTheme();

  // Drawer (narrow screens) with a focus trap, and the rail (wide screens).
  const nav = doc.getElementById('nav');
  const opener = doc.getElementById('nav-open');
  const scrim = doc.getElementById('nav-scrim');
  function setDrawer(open) {
    html.classList.toggle('nav-open', open);
    if (scrim) scrim.hidden = !open;
    if (opener) opener.setAttribute('aria-expanded', open ? 'true' : 'false');
    if (open) { const first = nav.querySelector('a, button, input'); if (first) first.focus(); }
    else if (opener) opener.focus();
  }
  if (opener && nav) {
    opener.addEventListener('click', () => setDrawer(true));
    doc.getElementById('nav-close').addEventListener('click', () => setDrawer(false));
    if (scrim) scrim.addEventListener('click', () => setDrawer(false));
    doc.addEventListener('keydown', e => {
      if (!html.classList.contains('nav-open')) return;
      if (e.key === 'Escape') { e.preventDefault(); setDrawer(false); return; }
      if (e.key !== 'Tab') return;
      const items = Array.from(nav.querySelectorAll('a[href], button:not([disabled]), input')).filter(n => n.offsetParent !== null);
      if (!items.length) return;
      const first = items[0], last = items[items.length - 1];
      if (e.shiftKey && doc.activeElement === first) { e.preventDefault(); last.focus(); }
      else if (!e.shiftKey && doc.activeElement === last) { e.preventDefault(); first.focus(); }
    });
  }
  const rail = doc.getElementById('nav-rail');
  if (rail) {
    const paintRail = () => {
      const on = html.classList.contains('rail');
      rail.setAttribute('aria-label', on ? 'Expand navigation' : 'Collapse navigation');
      rail.title = rail.getAttribute('aria-label');
    };
    rail.addEventListener('click', () => {
      html.classList.toggle('rail');
      try { localStorage.setItem('moe-rail', html.classList.contains('rail') ? '1' : '0'); } catch (_) {}
      paintRail();
    });
    paintRail();
  }

  // Search: the dropdown, and `/` to focus it.
  const q = doc.getElementById('nav-q');
  const pop = doc.getElementById('search-pop');
  if (q && pop) {
    createSearch(env, q, pop);
    doc.addEventListener('keydown', e => {
      if (!focusesSearch(e)) return;
      e.preventDefault();
      if (html.classList.contains('rail')) html.classList.remove('rail');
      if (getComputedStyle(nav).visibility === 'hidden') setDrawer(true);
      q.focus(); q.select();
    });
  }
})(globalThis);
