(function (root) {
  'use strict';
  // Pure helpers first: node tests require them without a DOM.
  const bytes = text => new TextEncoder().encode(text).length;
  function prepareSend(draft, makeID) {
    if (draft.outbox) return draft.outbox;
    if (!draft.text.trim()) throw new Error('Write a message first.');
    if (bytes(draft.text) > 65536) throw new Error('Message is too long; split it into smaller messages.');
    for (const ch of draft.text) {
      const n = ch.codePointAt(0);
      if (n >= 0xd800 && n <= 0xdfff) throw new Error('Message contains an invalid character.');
    }
    draft.outbox = { request_id: makeID(), text: draft.text };
    return draft.outbox;
  }
  function submitDraft(draft, makeID, persist, post) {
    const outgoing = prepareSend(draft, makeID);
    if (!persist()) throw new Error('Send paused. The browser could not save this message for retry.');
    return post(outgoing);
  }
  // The index is dense. A background tab can miss more than one page.
  function earlierCursor(sequences) {
    const loaded = new Set(sequences);
    let before = 0;
    for (const seq of loaded) {
      if (seq > 1 && !loaded.has(seq - 1)) before = Math.max(before, seq);
    }
    return before;
  }
  function acknowledge(draft, requestID) {
    if (!draft.outbox || draft.outbox.request_id !== requestID) return false;
    if (draft.text === draft.outbox.text) draft.text = '';
    draft.outbox = null;
    return true;
  }
  function visible(text) {
    return text.replace(/[\x00-\x08\x0b-\x1f\x7f-\x9f]/g, ch => {
      const n = ch.charCodeAt(0);
      return n < 32 ? '^' + String.fromCharCode(n + 64) : n === 127 ? '^?' : '�';
    });
  }
  function appendText(previous, event) {
    if (event.partial) return previous + (event.text || '');
    const full = event.text || '';
    // The final excerpt may be shorter than the already retained stream.
    if (event.excerpted && previous.startsWith(full)) return previous;
    return full;
  }
  // The composer's one button. Send while the draft has text (a send during
  // a reply queues), Stop while a reply runs and the draft is empty.
  function primaryState(text, outbox, replying, sending) {
    if (outbox) return { mode: 'send', label: 'Retry', disabled: sending };
    if (text.trim()) return { mode: 'send', label: 'Send', disabled: sending };
    if (replying) return { mode: 'stop', label: 'Stop', disabled: false };
    return { mode: 'send', label: 'Send', disabled: true };
  }
  // A message sent from a project or run page leads with its subject line.
  function composeText(subject, typed) { return subject + '\n\n' + typed; }
  // pageDraft folds the page composer's typed text into its draft. An
  // unconfirmed send keeps its text and identity until acknowledged, as in
  // chat, so a retry can never arrive twice.
  function pageDraft(draft, subject, typed) {
    if (!draft.outbox) draft.text = typed.trim() ? composeText(subject, typed) : '';
    return draft;
  }
  // Escape stops a running reply unless something else took the key or the
  // drawer is open.
  function stopsOnEscape(event, replying, drawerOpen) {
    return event.key === 'Escape' && !event.defaultPrevented && replying && !drawerOpen;
  }
  // The two composers keep separate drafts: chat per tab, a page per subject.
  const draftKeys = { chat: (root, tab) => 'moe-draft:' + root + ':' + tab, page: (root, subject) => 'moe-page-draft:' + root + ':' + subject };
  // patchBlocks makes target's top-level blocks match fresh (parsed nodes of
  // the new HTML). A block whose HTML did not change keeps its DOM node, so a
  // finished paragraph stays selectable while the reply streams; a block
  // held (a selection inside it) keeps its old node until the next patch.
  function patchBlocks(target, fresh, held) {
    if (!target.moeBlocks) { target.replaceChildren(); target.moeBlocks = []; }
    const prev = target.moeBlocks;
    const next = []; const added = []; let deferred = false;
    for (let i = 0; i < Math.max(prev.length, fresh.length); i++) {
      const old = prev[i]; const node = fresh[i];
      const html = node ? node.outerHTML : null;
      if (old && old.html === html) { next.push(old); continue; }
      if (old && held && held(old.node)) { deferred = true; next.push(old); continue; }
      if (old && node) { old.node.replaceWith(node); next.push({ node, html }); added.push(node); }
      else if (node) { target.appendChild(node); next.push({ node, html }); added.push(node); }
      else old.node.remove();
    }
    target.moeBlocks = next;
    return { added, deferred };
  }
  const exported = { prepareSend, submitDraft, earlierCursor, acknowledge, visible, appendText, primaryState, composeText, pageDraft, stopsOnEscape, draftKeys, patchBlocks };
  if (typeof module !== 'undefined' && module.exports) module.exports = exported;
  if (!root.document) return;
  const doc = root.document;
  const rootKey = (doc.querySelector('meta[name="moe-root"]') || {}).content || '';
  const id = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('');
  async function api(path, body) {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 10000);
    try {
      const response = await fetch(path, { method: body === undefined ? 'GET' : 'POST',
        headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body), cache: 'no-store', signal: controller.signal });
      if (!response.ok) throw new Error((await response.text()).slice(0, 2000) || 'Request failed.');
      return response.status === 204 ? null : await response.json();
    } finally { clearTimeout(timer); }
  }
  function loadDraft(key) {
    const raw = localStorage.getItem(key);
    if (!raw) return { text: '', outbox: null };
    const saved = JSON.parse(raw);
    if (typeof saved.text !== 'string' || (saved.outbox &&
      (typeof saved.outbox.text !== 'string' || !/^[a-zA-Z0-9_-]{1,128}$/.test(saved.outbox.request_id)))) throw new Error('invalid draft');
    return { text: saved.text, outbox: saved.outbox || null };
  }
  function grow(input, max) {
    input.style.height = 'auto';
    input.style.height = Math.min(input.scrollHeight, max) + 'px';
  }

  // The page composer on run and hub pages: the same request-id and outbox
  // path as chat, under its own key, so a chat draft is never touched.
  const pageForm = doc.getElementById('page-composer');
  if (pageForm) {
    const input = doc.getElementById('page-composer-text');
    const button = pageForm.querySelector('button');
    const note = doc.getElementById('page-composer-note');
    const subject = pageForm.dataset.subject;
    const key = draftKeys.page(rootKey, subject);
    let draft = { text: '', outbox: null };
    let sending = false;
    try { draft = loadDraft(key); } catch (_) {}
    input.value = draft.outbox ? draft.outbox.text.slice(subject.length + 2) : draft.text;
    pageForm.hidden = false;
    input.readOnly = !!draft.outbox;
    const persist = () => {
      pageDraft(draft, subject, input.value);
      try { localStorage.setItem(key, JSON.stringify(draft)); return true; } catch (_) { return false; }
    };
    const paint = () => {
      const st = primaryState(input.value, draft.outbox, false, sending);
      button.disabled = st.disabled;
      button.title = st.label === 'Retry' ? 'Retry the unconfirmed send' : 'Send to chat (Enter)';
      button.setAttribute('aria-label', st.label);
    };
    pageForm.addEventListener('submit', async event => {
      event.preventDefault(); if (sending) return;
      sending = true; paint();
      try {
        persist();
        const ref = await submitDraft(draft, id, persist, outgoing => api('/chat/api/messages', outgoing));
        acknowledge(draft, ref.request_id); input.readOnly = false; input.value = ''; draft.text = ''; persist();
        root.location.href = '/chat?turn=' + encodeURIComponent(ref.id);
      } catch (error) { input.readOnly = !!draft.outbox; note.textContent = error.message + (draft.outbox ? ' Send again to retry.' : ''); note.hidden = false; }
      finally { sending = false; paint(); }
    });
    input.addEventListener('input', () => { persist(); paint(); grow(input, 200); });
    input.addEventListener('keydown', event => {
      if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) { event.preventDefault(); pageForm.requestSubmit(); }
    });
    paint();
  }

  const form = doc.getElementById('moe-form');
  if (!form) return;
  const input = doc.getElementById('moe-message');
  const pane = doc.getElementById('moe-timeline');
  const column = doc.getElementById('moe-column');
  const container = doc.getElementById('moe-turns');
  const earlier = doc.getElementById('moe-earlier');
  const newer = doc.getElementById('moe-new');
  const empty = doc.getElementById('moe-empty');
  const liveNode = doc.getElementById('moe-live');
  const modelNode = doc.getElementById('moe-model');
  const primary = doc.getElementById('moe-primary');
  const errorNode = doc.getElementById('moe-error');
  const pendingNode = doc.getElementById('moe-pending');
  const pendingText = doc.getElementById('moe-pending-text');
  const discardRetry = doc.getElementById('moe-discard-retry');
  const sprite = name => '<svg class="icon" aria-hidden="true"><use href="#i-' + name + '"></use></svg>';
  let tabID = 'browser';
  const errors = { send: '', storage: '', poll: '' };
  try {
    tabID = sessionStorage.getItem('moe-tab') || id();
    sessionStorage.setItem('moe-tab', tabID);
  } catch (_) { errors.storage = 'This browser could not save your draft locally.'; }
  const draftKey = draftKeys.chat(rootKey, tabID);
  const positionKey = 'moe-position:' + rootKey;
  let draft = { text: '', outbox: null };
  try {
    try { draft = loadDraft(draftKey); }
    catch (_) {
      draft.text = localStorage.getItem(draftKey) || '';
      errors.storage = 'The saved draft could not be read. Its stored text is shown for recovery.';
    }
  } catch (_) { errors.storage = 'This browser could not read its saved draft.'; }
  input.value = draft.text;
  let turns = new Map();
  let follow = true;
  let scrollRemainder = 0;
  let latestMode = true;
  // latestSeq is the newest turn the server has listed (0 until it has):
  // a restored view scrolled to the bottom with it loaded is caught up.
  let latestSeq = 0;
  let current = { state: 'unavailable' };
  let sending = false;
  let historyLoading = false;
  let polling = false;
  let pollAgain = false;
  let working = '';
  let queued = false;
  const sentenceCase = text => { const t = String(text || '').replace(/_/g, ' '); return t.charAt(0).toUpperCase() + t.slice(1); };
  // Action kinds as the agent's tools name them; an unknown kind prints in words.
  const receiptVerbs = { start_run: 'Opened', sdlc_design: 'Started design on', sdlc_build: 'Started build on',
    sdlc_review: 'Started review on', sdlc_push: 'Started push on', sdlc_close: 'Closed', chat_close: 'Closed',
    docket_add: 'Docketed', docket_rm: 'Took off the docket' };
  const receiptVerb = summary => receiptVerbs[summary] || sentenceCase(summary || 'Action');
  let restore = null;
  try { restore = JSON.parse(sessionStorage.getItem(positionKey) || 'null'); } catch (_) {}
  if (restore && typeof restore.turn_id === 'string' && Number.isSafeInteger(restore.sequence)) { follow = false; latestMode = false; }
  else restore = null;
  let before = restore ? restore.sequence + 1 : 0;
  const pinned = new URLSearchParams(location.search).get('turn');
  if (pinned) { follow = false; latestMode = false; restore = null; }

  const replying = () => !!current.turn_id && !['unavailable', 'reconciliation required', 'stopping'].includes(current.state);
  function showErrors() {
    const text = errors.send || errors.storage || errors.poll;
    if (errorNode.textContent !== text) errorNode.textContent = text;
    errorNode.hidden = !errorNode.textContent;
  }
  function paintPrimary() {
    const st = primaryState(input.value, draft.outbox, replying(), sending);
    primary.dataset.mode = st.mode;
    primary.disabled = st.disabled || (st.mode === 'stop' && current.state === 'stopping');
    primary.setAttribute('aria-label', st.label);
    primary.title = st.mode === 'stop' ? 'Stop this reply (Escape). Handed-off runs keep their own controls.' : st.label === 'Retry' ? 'Retry the unconfirmed send' : 'Send (Enter). Shift-Enter for a new line.';
    primary.innerHTML = sprite(st.mode === 'stop' ? 'stop' : 'send');
  }
  function persist() {
    draft.text = input.value;
    try { localStorage.setItem(draftKey, JSON.stringify(draft)); errors.storage = ''; }
    catch (_) { errors.storage = 'This browser could not save your draft locally.'; }
    pendingNode.hidden = !draft.outbox;
    if (draft.outbox && pendingText.textContent !== visible(draft.outbox.text)) pendingText.textContent = visible(draft.outbox.text);
    discardRetry.disabled = sending;
    paintPrimary();
    showErrors();
    return !errors.storage;
  }
  const sizeInput = () => grow(input, innerHeight * .26);
  function atBottom() { return pane.scrollHeight - pane.scrollTop - pane.clientHeight < 40; }
  function selectionIn(node) {
    const selection = root.getSelection();
    return selection && !selection.isCollapsed && (node.contains(selection.anchorNode) || node.contains(selection.focusNode));
  }
  function anchor() {
    const top = pane.getBoundingClientRect().top;
    const node = Array.from(container.querySelectorAll('.moe-entry')).find(n => n.getBoundingClientRect().bottom > top + 2);
    return node ? { node, top: node.getBoundingClientRect().top } : null;
  }
  function mutate(fn) {
    const reading = !follow;
    const held = reading ? anchor() : null;
    const oldHeight = pane.scrollHeight;
    fn();
    if (follow) { pane.scrollTop = pane.scrollHeight; scrollRemainder = 0; }
    else if (held && held.node.isConnected) {
      const desired = pane.scrollTop + held.node.getBoundingClientRect().top - held.top + scrollRemainder;
      pane.scrollTop = desired;
      scrollRemainder = desired - pane.scrollTop;
    }
    if (reading && pane.scrollHeight > oldHeight) newer.hidden = false;
  }
  function element(tag, cls, text) {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined) node.textContent = text;
    return node;
  }
  function parse(html) {
    const t = doc.createElement('template');
    t.innerHTML = html; // server-rendered through internal/md, never model HTML
    return Array.from(t.content.children);
  }
  function copyButton(getText, label) {
    const button = element('button', 'icon-btn');
    button.type = 'button'; button.title = label; button.setAttribute('aria-label', label);
    button.innerHTML = sprite('copy');
    button.addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(getText()); button.classList.add('done'); setTimeout(() => button.classList.remove('done'), 1200); }
      catch (_) { errors.send = 'The browser refused the clipboard.'; showErrors(); }
    });
    return button;
  }
  function decorate(nodes) {
    for (const node of nodes) {
      const pres = node.tagName === 'PRE' ? [node] : Array.from(node.querySelectorAll ? node.querySelectorAll('pre') : []);
      for (const pre of pres) {
        if (pre.querySelector('.code-copy')) continue;
        const b = copyButton(() => (pre.querySelector('code') || pre).textContent, 'Copy code');
        b.classList.add('code-copy'); pre.appendChild(b);
      }
    }
  }
  function patchHTML(record, html) {
    const result = patchBlocks(record.body, parse(html), node => selectionIn(node));
    decorate(result.added);
    record.pendingHTML = result.deferred ? html : null;
  }
  function applyPending() {
    mutate(() => {
      for (const turn of turns.values()) for (const record of turn.messages.values()) {
        if (record.pendingHTML) patchHTML(record, record.pendingHTML);
      }
    });
  }
  function dayLabels() {
    let previousDay;
    const today = new Date().toLocaleDateString();
    for (const node of container.children) {
      const day = node.dataset.day;
      const label = node.querySelector('.moe-day');
      label.hidden = !day || day === previousDay;
      if (day) {
        label.textContent = day === today ? 'Today' : day;
        previousDay = day;
      }
    }
  }
  function markLatest() {
    for (const node of container.querySelectorAll('.moe-entry.latest')) node.classList.remove('latest');
    const replies = container.querySelectorAll('.moe-entry.reply');
    if (replies.length) replies[replies.length - 1].classList.add('latest');
  }
  function paintEmpty() {
    const none = turns.size === 0;
    empty.hidden = !none;
    column.classList.toggle('is-empty', none);
    input.placeholder = none ? 'Message MoE' : 'Reply';
  }

  function addTurn(ref) {
    if (turns.has(ref.id)) return turns.get(ref.id);
    const article = element('article', 'moe-turn');
    article.dataset.turn = ref.id;
    const entry = { ref, node: article, after: 0, sealed: false, more: true, loading: false, messages: new Map(), tools: new Map(), group: null };
    turns.set(ref.id, entry);
    const next = Array.from(container.children).find(n => turns.get(n.dataset.turn).ref.sequence > ref.sequence);
    const day = element('div', 'moe-day');
    day.hidden = true;
    article.appendChild(day);
    container.insertBefore(article, next || null);
    entry.archive = archiveDetails(entry); article.appendChild(entry.archive);
    paintEmpty();
    return entry;
  }
  function actions(turn, record, own) {
    const row = element('div', 'msg-actions');
    row.appendChild(copyButton(() => record.text, 'Copy message'));
    const link = element('a', 'icon-btn');
    link.href = '/chat?turn=' + encodeURIComponent(turn.ref.id);
    link.title = 'Link to this exchange'; link.setAttribute('aria-label', 'Link to this exchange');
    link.innerHTML = sprite('link');
    row.appendChild(link);
    if (!own) {
      const events = element('button', 'icon-btn');
      events.type = 'button'; events.title = 'Events'; events.setAttribute('aria-label', 'Events');
      events.innerHTML = sprite('list');
      events.addEventListener('click', () => {
        turn.archive.hidden = !turn.archive.hidden;
        if (!turn.archive.hidden) turn.archive.open = true;
      });
      row.appendChild(events);
    }
    return row;
  }
  function message(turn, event, html) {
    const key = event.stream_id || event.message_id || String(event.sequence);
    const own = event.kind === 'accepted';
    let record = turn.messages.get(key);
    if (!record) {
      if (!own) turn.group = null;
      const node = element('section', 'moe-entry fade ' + (own ? 'mine' : 'reply')); node.dataset.sequence = event.sequence;
      const body = element('div', own ? 'moe-bubble' : 'moe-markdown prose');
      const plain = element('div', 'moe-plain'); body.appendChild(plain);
      record = { node, body, plain, text: '', original: null, pendingHTML: null };
      node.append(body, actions(turn, record, own));
      turn.node.insertBefore(node, own ? turn.node.firstElementChild.nextSibling : turn.archive);
      turn.messages.set(key, record);
    }
    const next = appendText(record.text, event);
    if (!html || event.excerpted) {
      // Plain text: appended while there is no HTML for it yet.
      if (record.body.moeBlocks) { record.body.moeBlocks = null; record.plain = element('div', 'moe-plain', ''); record.body.replaceChildren(record.plain); record.text = ''; }
      if (next.startsWith(record.text) && record.plain.isConnected) record.plain.appendChild(doc.createTextNode(next.slice(record.text.length)));
      else if (next !== record.text) { record.plain = element('div', 'moe-plain', next); record.body.replaceChildren(record.plain); }
    } else patchHTML(record, html);
    record.text = next;
    if (!event.partial && record.original) { record.original.remove(); record.original = null; }
    if (event.excerpted && !record.original) {
      record.original = originalButton(turn, event, record.body);
      record.node.appendChild(record.original);
    }
    markLatest();
  }
  function referenceLink(reference) {
    const target = reference.split('#')[0];
    if (!/^(?:_cabinet|[a-z0-9][a-z0-9-]*)\/[a-z0-9][a-z0-9-]*$/.test(target)) return null;
    const link = element('a', '', reference); link.href = '/run/' + target;
    return link;
  }
  function details(turn, event, title) {
    const node = element('details', 'moe-detail');
    node.appendChild(element('summary', '', title || 'Details'));
    const pre = element('pre', '', event.detail || ''); node.appendChild(pre);
    const button = originalButton(turn, event, null, pre); node.appendChild(button);
    return node;
  }
  function originalButton(turn, event, messageBody, existingPre) {
    const button = element('button', 'moe-original', messageBody ? 'Show full message' : 'Show original event');
    button.type = 'button';
    let offset = 0; let raw = '';
    button.addEventListener('click', async () => {
      button.disabled = true;
      try {
        let done = false;
        do {
          const chunk = await api('/chat/api/event?turn=' + encodeURIComponent(turn.ref.id) + '&sequence=' + event.sequence + '&offset=' + offset + '&limit=65536');
          raw += chunk.data; offset = chunk.next; done = chunk.done;
          if (existingPre) existingPre.textContent = raw;
        } while (messageBody && !done);
        if (done) {
          const original = JSON.parse(raw);
          mutate(() => {
            if (messageBody) {
              messageBody.moeBlocks = null;
              messageBody.replaceChildren(element('div', 'moe-plain', visible(original.payload.text || '')));
              messageBody.tabIndex = -1; messageBody.focus({ preventScroll: true });
            } else existingPre.textContent = JSON.stringify(original, null, 2);
          });
          button.hidden = true;
        } else button.textContent = 'Show more';
      } catch (error) { errors.send = error.message; showErrors(); }
      finally { button.disabled = false; }
    });
    return button;
  }
  function archiveDetails(turn) {
    const node = element('details', 'moe-detail moe-archive');
    node.hidden = true;
    const head = element('summary', '', 'Events');
    turn.eventCount = element('span', 'badge', '');
    head.appendChild(turn.eventCount);
    node.appendChild(head);
    const list = element('div'); node.appendChild(list);
    const next = element('button', 'moe-original', 'Show events'); next.type = 'button'; node.appendChild(next);
    let after = 0;
    async function load() {
      if (next.disabled) return;
      next.disabled = true;
      try {
        const page = await api('/chat/api/view?turn=' + encodeURIComponent(turn.ref.id) + '&after=' + after + '&limit=12');
        mutate(() => {
          // A page replaces only this secondary index. Originals stay reachable
          // without retaining every raw event in the reading timeline's DOM.
          list.replaceChildren();
          for (const event of page.events) {
            list.appendChild(details(turn, event, event.sequence + ' · ' + event.kind));
            after = event.sequence;
          }
          next.textContent = page.more ? 'Next events' : (turn.sealed ? 'First events' : 'Refresh');
          if (!page.more) after = 0;
        });
        errors.send = '';
      } catch (error) { errors.send = error.message; }
      finally { next.disabled = false; showErrors(); }
    }
    node.addEventListener('toggle', () => { if (node.open && !list.childElementCount) load(); });
    next.addEventListener('click', load);
    return node;
  }
  // Consecutive tool calls and their results collapse into one line.
  function toolGroup(turn) {
    if (turn.group && turn.group.node.isConnected) return turn.group;
    const node = element('details', 'moe-tools fade');
    const summary = element('summary', '');
    node.appendChild(summary);
    const list = element('div', 'moe-tool-list'); node.appendChild(list);
    turn.node.insertBefore(node, turn.archive);
    turn.group = { node, summary, list, calls: 0, running: new Map() };
    return turn.group;
  }
  function paintGroup(group) {
    const last = Array.from(group.running.values()).pop();
    group.node.classList.toggle('running', !!last);
    group.summary.textContent = last ? last : 'Ran ' + group.calls + ' tool' + (group.calls === 1 ? '' : 's');
    working = last || '';
    paintLive();
  }
  function renderEvent(turn, event, html) {
    switch (event.kind) {
      case 'selection': case 'status': case 'action_intent': return;
      case 'accepted': case 'assistant': message(turn, event, html); return;
      case 'tool_call': {
        const group = toolGroup(turn);
        const tool = details(turn, event, event.summary || 'Tool');
        tool.dataset.sequence = event.sequence;
        turn.tools.set(event.message_id, { tool, group });
        group.calls++; group.running.set(event.message_id, event.summary || 'Running a tool');
        group.list.appendChild(tool); paintGroup(group);
        return;
      }
      case 'tool_result': {
        const found = turn.tools.get(event.message_id);
        const group = found ? found.group : toolGroup(turn);
        const output = details(turn, event, event.state === 'failed' ? 'Tool failed' : 'Output');
        if (found) found.tool.appendChild(output); else group.list.appendChild(output);
        group.running.delete(event.message_id);
        if (event.state === 'failed') group.node.classList.add('failed');
        paintGroup(group);
        return;
      }
    }
    turn.group = null;
    const node = element('div', 'moe-entry fade'); node.dataset.sequence = event.sequence;
    switch (event.kind) {
      case 'action_outcome':
      case 'recovery': {
        node.classList.add('moe-receipt');
        const label = element('p', '', receiptVerb(event.summary) + ' ');
        const link = referenceLink(event.reference || '');
        if (link) label.append(link);
        if (event.state && event.state !== 'completed') { label.append(' '); label.appendChild(element('span', 'badge badge-fail', sentenceCase(event.state))); }
        if (link) { const cur = element('span', 'moe-current badge', ''); cur.dataset.run = event.reference.split('#')[0]; label.append(' '); label.appendChild(cur); }
        node.prepend(label); node.appendChild(details(turn, event, 'Details')); break;
      }
      case 'terminal': {
        if (event.state === 'completed') return;
        node.classList.add('moe-notice');
        if (event.state === 'interrupted') { node.textContent = 'Stopped'; break; }
        node.classList.add('moe-failed');
        node.appendChild(element('span', '', [event.state === 'failed' ? 'Reply failed' : sentenceCase(event.state), event.detail].filter(Boolean).join(' · ')));
        const retry = element('button', 'btn small', 'Retry'); retry.type = 'button';
        retry.title = 'Put this message back in the composer to send again';
        retry.addEventListener('click', () => {
          const mine = Array.from(turn.messages.values()).find(r => r.node.classList.contains('mine'));
          if (mine && !input.value.trim()) { input.value = mine.text; persist(); sizeInput(); }
          input.focus();
        });
        node.append(' ', retry); break;
      }
      case 'compaction': node.classList.add('moe-notice'); node.textContent = 'Context compacted'; break;
      case 'session_replacement': node.appendChild(details(turn, event, 'Session details')); break;
      default: node.appendChild(details(turn, event, event.kind));
    }
    turn.node.insertBefore(node, turn.archive);
  }
  function restorePosition() {
    if (!restore) return;
    const turn = turns.get(restore.turn_id);
    if (!turn || turn.more) return;
    const node = turn.node.querySelector('[data-sequence="' + Number(restore.event || 1) + '"]') || turn.node;
    pane.scrollTop += node.getBoundingClientRect().top - pane.getBoundingClientRect().top - Number(restore.offset || 0);
    restore = null;
  }
  async function loadTurn(turn) {
    if (turn.loading || (turn.sealed && !turn.more)) return;
    turn.loading = true;
    try {
      do {
        const page = await api('/chat/api/view?turn=' + encodeURIComponent(turn.ref.id) + '&after=' + turn.after + '&limit=24');
        if (turns.get(turn.ref.id) !== turn) return;
        const streams = page.stream_html || {};
        mutate(() => {
          for (const event of page.events) {
            if (event.sequence <= turn.after) continue;
            if (event.sequence === 1) {
              turn.node.dataset.day = new Date(event.at).toLocaleDateString();
              dayLabels();
            }
            const html = page.html[String(event.sequence)] || (event.partial && streams[event.stream_id]);
            renderEvent(turn, event, html);
            turn.after = event.sequence;
          }
          turn.more = page.more; turn.sealed = page.sealed;
          turn.eventCount.textContent = String(page.event_count);
        });
      } while (turn.more);
      restorePosition();
    } finally { turn.loading = false; }
  }
  function ack(ref) {
    if (!acknowledge(draft, ref.request_id)) return;
    if (input.value !== draft.text) input.value = draft.text;
    sizeInput(); persist();
  }
  async function history(cursor, display) {
    const refs = (await api('/chat/api/history?limit=10&before=' + cursor)) || [];
    for (const ref of refs) ack(ref);
    if (!cursor) latestSeq = Math.max(latestSeq, ...refs.map(ref => ref.sequence));
    if (!display) {
      const last = Math.max(0, ...Array.from(turns.values(), t => t.ref.sequence));
      if (refs.some(ref => ref.sequence > last)) newer.hidden = false;
      return;
    }
    const added = [];
    mutate(() => { for (const ref of refs) if (!turns.has(ref.id)) added.push(addTurn(ref)); });
    before = earlierCursor(Array.from(turns.values(), t => t.ref.sequence));
    mutate(() => { earlier.hidden = !before; paintEmpty(); });
    await Promise.all(added.map(loadTurn));
  }
  async function loadEarlier() {
    if (historyLoading) return;
    historyLoading = true; earlier.disabled = true;
    try { await history(before, true); errors.poll = ''; }
    catch (error) { errors.poll = error.message; }
    finally { historyLoading = false; earlier.disabled = false; showErrors(); }
  }
  async function followLatest() {
    if (historyLoading) return;
    historyLoading = true; follow = latestMode = true; restore = null;
    turns = new Map(); container.replaceChildren(); before = 0;
    try { await history(0, true); newer.hidden = true; applyPending(); }
    catch (error) { errors.poll = error.message; }
    finally { historyLoading = false; showErrors(); }
  }
  async function refreshRuns() {
    const nodes = Array.from(container.querySelectorAll('[data-run]'));
    const projects = Array.from(new Set(nodes.map(n => n.dataset.run.split('/')[0])));
    for (const project of projects) {
      try {
        const statuses = await api('/run-status?project=' + encodeURIComponent(project));
        for (const node of nodes) {
          if (!node.dataset.run.startsWith(project + '/')) continue;
          const status = statuses[node.dataset.run];
          const text = status ? sentenceCase(status.summary || status.status || '') : '';
          if (node.textContent !== text && !selectionIn(node)) mutate(() => { node.textContent = text; });
        }
      } catch (_) {
        for (const node of nodes) if (node.dataset.run.startsWith(project + '/')) node.textContent = '';
      }
    }
  }
  const stateWords = { waiting: 'Starting', replying: 'Working', stopping: 'Stopping', compacting: 'Compacting', unavailable: 'Chat unavailable', 'reconciliation required': 'Reconciliation required' };
  function paintLive() {
    let label;
    if (current.retry_at) label = 'Paused until ' + new Date(current.retry_at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
    else if (current.state === 'ready') label = queued ? 'Queued' : '';
    else label = [stateWords[current.state] || sentenceCase(current.state), current.state === 'replying' ? working : current.detail].filter(Boolean).join(' · ');
    if (liveNode.textContent !== label) liveNode.textContent = label;
    liveNode.classList.toggle('running', current.state === 'replying');
    if (current.model || current.backend) { modelNode.textContent = current.model || current.backend; modelNode.title = current.backend || ''; }
    paintPrimary();
  }
  let runRefresh = 0;
  async function poll() {
    if (doc.hidden) return;
    if (polling) { pollAgain = true; return; }
    polling = true;
    try {
      do {
        pollAgain = false;
        current = await api('/chat/api/status');
        queued = Array.from(turns.values()).some(t => !t.sealed && t.ref.id !== current.turn_id && t.after <= 1);
        paintLive();
        if (!turns.size && pinned) await loadPinned();
        else await history(restore && !turns.size ? before : 0, latestMode || !turns.size);
        await Promise.all(Array.from(turns.values()).filter(t => !t.sealed || t.more).map(loadTurn));
        errors.poll = current.error || '';
      } while (pollAgain);
      if (Date.now() - runRefresh > 5000) { await refreshRuns(); runRefresh = Date.now(); }
    } catch (error) { errors.poll = 'Connection unavailable · ' + error.message; }
    finally { polling = false; showErrors(); }
  }
  async function stopReply() {
    if (!current.turn_id || !replying()) return;
    primary.disabled = true;
    try { await api('/chat/api/stop', { turn_id: current.turn_id }); errors.send = ''; }
    catch (error) { errors.send = error.message; }
    finally { showErrors(); poll(); }
  }
  form.addEventListener('submit', async event => {
    event.preventDefault(); if (sending) return;
    if (primary.dataset.mode === 'stop') { stopReply(); return; }
    try {
      draft.text = input.value;
      sending = true; errors.send = '';
      const ref = await submitDraft(draft, id, persist, outgoing => api('/chat/api/messages', outgoing));
      ack(ref);
      if (latestMode) mutate(() => { follow = true; const turn = addTurn(ref); loadTurn(turn).catch(error => { errors.poll = error.message; showErrors(); }); });
      else newer.hidden = false;
      if (doc.activeElement === primary) input.focus({ preventScroll: true });
    } catch (error) { errors.send = error.message; }
    finally { sending = false; persist(); poll(); }
  });
  discardRetry.addEventListener('click', () => {
    if (!sending && root.confirm('Discard this local retry? Accepted messages remain in history.')) { draft.outbox = null; errors.send = ''; persist(); }
  });
  input.addEventListener('input', () => { persist(); sizeInput(); });
  input.addEventListener('keydown', event => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
      event.preventDefault();
      if (input.value.trim() || draft.outbox) form.requestSubmit();
    }
  });
  // Escape stops a running reply, from anywhere on the page but the drawer.
  doc.addEventListener('keydown', event => {
    if (stopsOnEscape(event, replying(), doc.documentElement.classList.contains('drawer-open'))) stopReply();
  });
  earlier.addEventListener('click', loadEarlier);
  newer.addEventListener('click', () => { if (latestMode) { follow = true; pane.scrollTop = pane.scrollHeight; newer.hidden = true; applyPending(); } else followLatest(); });
  // The saved reading position exists only while the operator reads
  // something older than the latest reply. At the bottom with the latest
  // turn loaded, a restored view goes back to following, and nothing is
  // saved, so the next visit opens following too.
  const caughtUp = () => latestSeq > 0 && Math.max(0, ...Array.from(turns.values(), t => t.ref.sequence)) >= latestSeq;
  pane.addEventListener('scroll', () => {
    follow = atBottom();
    if (follow && !latestMode && !pinned && !historyLoading && caughtUp()) { latestMode = true; restore = null; applyPending(); }
    if (follow && latestMode) {
      newer.hidden = true;
      try { sessionStorage.removeItem(positionKey); } catch (_) {}
      return;
    }
    const held = anchor();
    if (held) {
      const turnNode = held.node.closest('.moe-turn'); const turn = turns.get(turnNode.dataset.turn);
      try { sessionStorage.setItem(positionKey, JSON.stringify({ turn_id: turn.ref.id, sequence: turn.ref.sequence, event: Number(held.node.dataset.sequence), offset: held.node.getBoundingClientRect().top - pane.getBoundingClientRect().top })); } catch (_) {}
    }
  });
  doc.addEventListener('selectionchange', () => { if (!root.getSelection() || root.getSelection().isCollapsed) applyPending(); });
  // live.js turns the server's chat and board signals into these events.
  doc.addEventListener('moe:chat', poll);
  doc.addEventListener('moe:board', () => { runRefresh = 0; poll(); });
  doc.addEventListener('visibilitychange', () => { if (!doc.hidden) poll(); });
  root.addEventListener('pagehide', persist);
  async function loadPinned() {
    const page = await api('/chat/api/view?turn=' + encodeURIComponent(pinned) + '&limit=24');
    const turn = addTurn(page.reference); before = earlierCursor([page.reference.sequence]);
    earlier.hidden = !before; await loadTurn(turn);
  }
  sizeInput(); persist();
  // A desktop pointer types straight away; a phone would raise its keyboard.
  if (root.matchMedia && root.matchMedia('(hover: hover) and (pointer: fine)').matches) input.focus({ preventScroll: true });
  (async () => {
    try {
      if (pinned) await loadPinned();
      else await history(before, true);
      const skeleton = doc.getElementById('moe-skeleton');
      if (skeleton) skeleton.remove();
      paintEmpty();
      await poll();
    } catch (error) { errors.poll = error.message; showErrors(); }
    // A slow heartbeat covers a dropped signal stream; signals carry the pace.
    setInterval(poll, 30000);
  })();
})(globalThis);
