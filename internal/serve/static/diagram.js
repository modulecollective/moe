// diagram.js: draws every diagram block on the page.
//
// The server marks a fenced `mermaid` block as <pre data-diagram="mermaid">
// with its source escaped as code. This script is the one mechanism that
// turns such a block into a picture, wherever it came from: the first
// page load, a live region swap, or content inserted later. live.js loads
// it once the first marked block is on the page; from then on it watches
// the document rather than hooking each inserter, and fetches Mermaid
// only when a marked block needs drawing.
//
// Mermaid's SVG is shown as an <img> inside the block, never as inline
// markup: a browser runs no script and loads nothing external from an
// SVG shown as an image. The block's <code> stays in the DOM, hidden once
// drawn, so comment addressing and quote matching read the same element.
// Drawn output is kept by theme and source, so a swap that brings back
// the same diagram shows it again in the same task, before paint.
//
// Without script, while Mermaid loads, if it fails to load, or on a parse
// error the block shows its source as code; a parse error also shows
// Mermaid's message. A scan that changed any block dispatches `moe:drawn`
// on the document, since a drawn block changes height.
(function (root) {
  'use strict';

  const SELECTOR = 'pre[data-diagram="mermaid"]';
  const SCRIPT = '/static/third_party/mermaid-tiny-12.4.1.min.js';

  // themeOf is the Mermaid theme for the page's theme.
  function themeOf(pageTheme) {
    return pageTheme === 'dark' ? 'dark' : 'default';
  }
  // keyOf names one drawing: the same source under the same theme draws
  // the same picture.
  function keyOf(source, theme) {
    return theme + '\n' + source;
  }
  // config is what Mermaid is initialized with before each drawing:
  // strict security, labels as plain SVG text (an <img> cannot show
  // HTML labels), and no error picture of its own in the page.
  function config(theme) {
    return {
      startOnLoad: false, securityLevel: 'strict', theme,
      htmlLabels: false, flowchart: { htmlLabels: false },
      suppressErrorRendering: true,
    };
  }
  // sized gives an SVG's root element the pixel size its viewBox names,
  // in place of Mermaid's width="100%" and max-width style, so the image
  // has an intrinsic size: a small diagram stays small, a wide one is
  // scaled down by CSS. Returns the SVG and its size; the size is null
  // when the root carries no usable viewBox.
  function sized(svg) {
    const open = /<svg\b[^>]*>/.exec(svg);
    if (!open) return { svg, width: null, height: null };
    const box = /\bviewBox="\s*[-\d.e]+[\s,]+[-\d.e]+[\s,]+([\d.e]+)[\s,]+([\d.e]+)\s*"/.exec(open[0]);
    if (!box) return { svg, width: null, height: null };
    const width = Math.ceil(parseFloat(box[1])), height = Math.ceil(parseFloat(box[2]));
    if (!(width > 0 && height > 0)) return { svg, width: null, height: null };
    const tag = open[0]
      .replace(/\s(width|height)="[^"]*"/g, '')
      .replace(/\sstyle="[^"]*"/, '')
      .replace(/^<svg\b/, '<svg width="' + width + '" height="' + height + '"');
    return { svg: svg.slice(0, open.index) + tag + svg.slice(open.index + open[0].length), width, height };
  }
  // dataURL is an SVG string as an image source.
  function dataURL(svg) {
    return 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(svg);
  }
  // sourceOf is a marked block's diagram source: its code's text.
  function sourceOf(block) {
    const code = block.querySelector('code');
    return (code || block).textContent;
  }
  // altOf names a drawing for a reader that cannot see it: its first line.
  function altOf(source) {
    const first = source.trim().split('\n')[0].trim();
    return 'Diagram' + (first ? ': ' + first : '');
  }
  // plan sorts the marked blocks: those already showing key need nothing,
  // those whose drawing is cached are applied now, and the rest wait for
  // a drawing. Each entry carries its block, source and key.
  function plan(blocks, theme, cache) {
    const apply = [], draw = [];
    for (const block of blocks) {
      const source = sourceOf(block);
      const key = keyOf(source, theme);
      if (block.dataset.diagramKey === key) continue;
      (cache.has(key) ? apply : draw).push({ block, source, key });
    }
    return { apply, draw };
  }

  // createDiagrams wires drawing to a document. env carries the browser
  // pieces (doc, load, CustomEvent) so a test can drive it on a stub;
  // load resolves to the Mermaid API.
  function createDiagrams(env) {
    const doc = env.doc;
    const cache = new Map();
    const inflight = new Set();
    let mermaid = null;
    let failed = false;
    let seq = 0;
    let chain = Promise.resolve();

    function theme() { return themeOf(doc.documentElement.dataset.theme); }
    function clear(block) {
      for (const el of Array.from(block.querySelectorAll(':scope > .diagram-img, :scope > .diagram-error'))) el.remove();
      block.classList.remove('diagram-drawn');
      const code = block.querySelector('code');
      if (code) code.hidden = false;
    }
    function show(block, drawing, key, source) {
      clear(block);
      block.dataset.diagramKey = key;
      if (drawing.url) {
        const img = doc.createElement('img');
        img.className = 'diagram-img';
        img.alt = altOf(source);
        if (drawing.width) { img.width = drawing.width; img.height = drawing.height; }
        img.src = drawing.url;
        const code = block.querySelector('code');
        if (code) code.hidden = true;
        block.classList.add('diagram-drawn');
        block.insertBefore(img, block.firstChild);
      } else {
        const note = doc.createElement('span');
        note.className = 'diagram-error';
        note.textContent = drawing.error;
        block.insertBefore(note, block.firstChild);
      }
    }
    async function render(source, mermaidTheme) {
      const id = 'moe-diagram-' + (++seq);
      try {
        mermaid.initialize(config(mermaidTheme));
        const out = await mermaid.render(id, source);
        const s = sized(out.svg);
        return { url: dataURL(s.svg), width: s.width, height: s.height };
      } catch (err) {
        return { error: 'Diagram did not draw: ' + String((err && err.message) || err).trim() };
      } finally {
        // A failed render can leave its scratch container behind.
        for (const leftover of [doc.getElementById(id), doc.getElementById('d' + id)]) if (leftover) leftover.remove();
      }
    }
    function draw(item, mermaidTheme) {
      if (inflight.has(item.key)) return;
      inflight.add(item.key);
      chain = chain.then(async () => {
        if (failed) return;
        if (!mermaid) {
          try { mermaid = await env.load(); } catch (_) { /* failed below */ }
          if (!mermaid) { failed = true; return; }
        }
        cache.set(item.key, await render(item.source, mermaidTheme));
      }).finally(() => { inflight.delete(item.key); scan(); });
    }
    function scan() {
      const mermaidTheme = theme();
      const todo = plan(Array.from(doc.querySelectorAll(SELECTOR)), mermaidTheme, cache);
      for (const it of todo.apply) show(it.block, cache.get(it.key), it.key, it.source);
      if (todo.apply.length) doc.dispatchEvent(new env.CustomEvent('moe:drawn'));
      if (failed) return;
      for (const it of todo.draw) draw(it, mermaidTheme);
    }
    return { scan, cache, idle: () => chain, failed: () => failed };
  }

  const exported = { themeOf, keyOf, config, sized, dataURL, altOf, plan, createDiagrams, SCRIPT };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (!root.document || !root.MutationObserver) return;
  const doc = root.document;
  let loading = null;
  function load() {
    if (!loading) {
      loading = new Promise((resolve, reject) => {
        const s = doc.createElement('script');
        s.src = SCRIPT;
        s.onload = () => (root.mermaid ? resolve(root.mermaid) : reject(new Error('mermaid missing')));
        s.onerror = () => reject(new Error('mermaid did not load'));
        doc.head.appendChild(s);
      });
    }
    return loading;
  }
  const diagrams = createDiagrams({ doc, load, CustomEvent: root.CustomEvent });
  root.moeDiagrams = diagrams;
  // Any inserted node may hold a marked block; one scan covers them all.
  // The scan's own insertions come back here and find nothing to do.
  new root.MutationObserver(() => diagrams.scan()).observe(doc.documentElement, { childList: true, subtree: true });
  // The theme toggle redraws every diagram in the other theme.
  new root.MutationObserver(() => diagrams.scan()).observe(doc.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
  if (doc.readyState === 'loading') doc.addEventListener('DOMContentLoaded', () => diagrams.scan());
  else diagrams.scan();
})(globalThis);
