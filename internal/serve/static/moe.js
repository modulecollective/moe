(function (root) {
  'use strict';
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
      return n < 32 ? '^' + String.fromCharCode(n + 64) : n === 127 ? '^?' : '\ufffd';
    });
  }
  function appendText(previous, event) {
    if (event.partial) return previous + (event.text || '');
    const full = event.text || '';
    // The final excerpt may be shorter than the already retained stream.
    if (event.excerpted && previous.startsWith(full)) return previous;
    return full;
  }
  if (typeof module !== 'undefined' && module.exports) module.exports = { prepareSend, submitDraft, earlierCursor, acknowledge, visible, appendText };
  if (!root.document) return;
  const doc = root.document;
  const form = doc.getElementById('moe-form');
  if (!form) return;
  const input = doc.getElementById('moe-message');
  const pane = doc.getElementById('moe-timeline');
  const container = doc.getElementById('moe-turns');
  const earlier = doc.getElementById('moe-earlier');
  const newer = doc.getElementById('moe-new');
  const empty = doc.getElementById('moe-empty');
  const statusNode = doc.getElementById('moe-status');
  const send = doc.getElementById('moe-send');
  const stop = doc.getElementById('moe-stop');
  const errorNode = doc.getElementById('moe-error');
  const pendingNode = doc.getElementById('moe-pending');
  const pendingText = doc.getElementById('moe-pending-text');
  const discardRetry = doc.getElementById('moe-discard-retry');
  const rootKey = doc.querySelector('meta[name="moe-root"]').content;
  let tabID = 'browser';
  const id = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('');
  const errors = { send: '', storage: '', poll: '' };
  try {
    tabID = sessionStorage.getItem('moe-tab') || id();
    sessionStorage.setItem('moe-tab', tabID);
  } catch (_) { errors.storage = 'This browser could not save your draft locally.'; }
  const draftKey = 'moe-draft:' + rootKey + ':' + tabID;
  const positionKey = 'moe-position:' + rootKey;
  let draft = { text: '', outbox: null };
  try {
    const raw = localStorage.getItem(draftKey);
    if (raw) {
      try {
        const saved = JSON.parse(raw);
        if (typeof saved.text !== 'string' || (saved.outbox &&
          (typeof saved.outbox.text !== 'string' || !/^[a-zA-Z0-9_-]{1,128}$/.test(saved.outbox.request_id)))) throw new Error('invalid draft');
        draft = { text: saved.text, outbox: saved.outbox || null };
      } catch (_) {
        draft.text = raw;
        errors.storage = 'The saved draft could not be read. Its stored text is shown for recovery.';
      }
    }
  } catch (_) { errors.storage = 'This browser could not read its saved draft.'; }
  input.value = draft.text;
  let turns = new Map();
  let follow = true;
  let scrollRemainder = 0;
  let latestMode = true;
  let current = { state: 'unavailable' };
  let sending = false;
  let historyLoading = false;
  let polling = false;
  let restore = null;
  try { restore = JSON.parse(sessionStorage.getItem(positionKey) || 'null'); } catch (_) {}
  if (restore && typeof restore.turn_id === 'string' && Number.isSafeInteger(restore.sequence)) { follow = false; latestMode = false; }
  else restore = null;
  let before = restore ? restore.sequence + 1 : 0;
  const pinned = new URLSearchParams(location.search).get('turn');
  if (pinned) { follow = false; latestMode = false; restore = null; }

  function showErrors() {
    const text = errors.send || errors.storage || errors.poll;
    if (errorNode.textContent !== text) errorNode.textContent = text;
    errorNode.hidden = !errorNode.textContent;
  }
  function persist() {
    draft.text = input.value;
    try { localStorage.setItem(draftKey, JSON.stringify(draft)); errors.storage = ''; }
    catch (_) { errors.storage = 'This browser could not save your draft locally.'; }
    pendingNode.hidden = !draft.outbox;
    if (draft.outbox && pendingText.textContent !== visible(draft.outbox.text)) pendingText.textContent = visible(draft.outbox.text);
    discardRetry.disabled = sending;
    input.required = !draft.outbox;
    send.textContent = draft.outbox ? 'Retry send' : 'Send';
    send.disabled = sending || (!draft.outbox && !draft.text.trim());
    showErrors();
    return !errors.storage;
  }
  function sizeInput() {
    input.style.height = 'auto';
    input.style.height = Math.min(input.scrollHeight, innerHeight * .26) + 'px';
  }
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
  function safeHTML(node, html, fresh) {
    // Leave a live message's DOM alone while it is being read/selected. Format
    // it once the reader follows again; original text is already fully visible.
    if (!fresh && (!follow || selectionIn(node))) { node.pendingHTML = html; return; }
    node.innerHTML = html; // server-rendered through internal/md, never model HTML
    node.pendingHTML = null;
  }
  function applyPending() {
    if (!follow) return;
    mutate(() => {
      for (const node of container.querySelectorAll('.moe-markdown')) {
        if (node.pendingHTML && !selectionIn(node)) safeHTML(node, node.pendingHTML, true);
      }
    });
  }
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
  function element(tag, cls, text) {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined) node.textContent = text;
    return node;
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

  function addTurn(ref) {
    if (turns.has(ref.id)) return turns.get(ref.id);
    const article = element('article', 'moe-turn');
    article.dataset.turn = ref.id;
    const entry = { ref, node: article, after: 0, sealed: false, more: true, loading: false, messages: new Map(), tools: new Map() };
    turns.set(ref.id, entry);
    const next = Array.from(container.children).find(n => turns.get(n.dataset.turn).ref.sequence > ref.sequence);
    const day = element('div', 'moe-day');
    day.hidden = true;
    article.appendChild(day);
    container.insertBefore(article, next || null);
    entry.archive = archiveDetails(entry); article.appendChild(entry.archive);
    if (!ref.kind) { entry.pending = element('p', 'moe-notice', 'Queued'); article.insertBefore(entry.pending, entry.archive); }
    empty.hidden = true;
    return entry;
  }
  function message(turn, event, html) {
    const key = event.stream_id || event.message_id || String(event.sequence);
    let record = turn.messages.get(key);
    const fresh = !record;
    if (!record) {
      const node = element('section', 'moe-entry'); node.dataset.sequence = event.sequence;
      const role = element('p', 'moe-role');
      const permalink = element('a', '', event.kind === 'accepted' ? 'You' : 'MoE');
      permalink.href = '/chat?turn=' + encodeURIComponent(turn.ref.id);
      role.appendChild(permalink);
      const body = element('div', 'moe-markdown');
      const plain = element('div', 'moe-plain'); body.appendChild(plain);
      node.append(role, body);
      turn.node.insertBefore(node, event.kind === 'accepted' ? turn.node.firstElementChild.nextSibling : turn.archive);
      record = { node, body, plain, text: '', original: null }; turn.messages.set(key, record);
    }
    const next = appendText(record.text, event);
    if (next.startsWith(record.text) && record.plain.isConnected) record.plain.appendChild(doc.createTextNode(next.slice(record.text.length)));
    else if (next !== record.text) {
      record.plain = element('div', 'moe-plain', next); record.body.replaceChildren(record.plain);
    }
    record.text = next;
    if (html && !event.excerpted) safeHTML(record.body, html, fresh);
    if (!event.partial && record.original) { record.original.remove(); record.original = null; }
    if (event.excerpted && !record.original) {
      record.original = originalButton(turn, event, record.body);
      record.node.appendChild(record.original);
    }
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
    const button = element('button', 'moe-original', messageBody ? 'Read full original message' : 'Read original event');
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
              messageBody.replaceChildren(element('div', 'moe-plain', visible(original.payload.text || '')));
              messageBody.pendingHTML = null;
              messageBody.tabIndex = -1; messageBody.focus({ preventScroll: true });
            } else existingPre.textContent = JSON.stringify(original, null, 2);
          });
          button.hidden = true;
        } else button.textContent = 'More original event';
      } catch (error) { errors.send = error.message; showErrors(); }
      finally { button.disabled = false; }
    });
    return button;
  }
  function archiveDetails(turn) {
    const node = element('details', 'moe-detail moe-archive');
    node.appendChild(element('summary', '', 'Exchange details'));
    const list = element('div'); node.appendChild(list);
    const next = element('button', 'moe-original', 'Read events'); next.type = 'button'; node.appendChild(next);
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
          next.textContent = page.more ? 'Next events' : (turn.sealed ? 'First events' : 'Refresh events');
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
  function renderEvent(turn, event, html) {
    if (event.kind === 'selection') {
      const label = [event.backend, event.model].filter(Boolean).join(' · ');
      if (label && (!turn.selection || turn.selection.textContent !== label)) {
        if (!turn.selection) { turn.selection = element('p', 'moe-notice'); turn.node.insertBefore(turn.selection, turn.archive); }
        turn.selection.textContent = label;
      }
      if (turn.pending) turn.pending.textContent = 'Waiting for admission';
      return;
    }
    if (event.kind !== 'accepted' && turn.pending) { turn.pending.remove(); turn.pending = null; }
    if (event.kind === 'accepted' || event.kind === 'assistant') { message(turn, event, html); return; }
    const node = element('div', 'moe-entry'); node.dataset.sequence = event.sequence;
    switch (event.kind) {
      case 'tool_call': {
        const tool = details(turn, event, 'Details · ' + event.summary);
        turn.tools.set(event.message_id, tool); node.appendChild(tool); break;
      }
      case 'tool_result': {
        const tool = turn.tools.get(event.message_id);
        const output = details(turn, event, event.state === 'failed' ? 'Tool failed' : 'Output');
        if (tool) { tool.appendChild(output); return; }
        node.appendChild(output); break;
      }
      case 'action_intent': return;
      case 'action_outcome':
      case 'recovery': {
        node.classList.add('moe-receipt');
        const label = element('p', '', (event.summary || '').replace(/_/g, ' ') + ' · ' + (event.state || 'unknown'));
        const link = referenceLink(event.reference || '');
        if (link) { label.append(' · ', link); const current = element('p', 'moe-current', 'Current · checking…'); current.dataset.run = event.reference.split('#')[0]; node.appendChild(current); }
        node.prepend(label); node.appendChild(details(turn, event, 'Details')); break;
      }
      case 'status':
        if (event.state === 'replying') return;
        node.classList.add('moe-notice'); node.textContent = [event.state, event.detail, event.retry_at && 'Retry after ' + new Date(event.retry_at).toLocaleString()].filter(Boolean).join(' · '); break;
      case 'terminal':
        if (event.state === 'completed') return;
        node.classList.add('moe-notice'); if (event.state === 'failed' || event.state === 'interrupted') node.classList.add('moe-failed');
        node.textContent = [event.state, event.detail].filter(Boolean).join(' · '); break;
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
        mutate(() => {
          for (const event of page.events) {
            if (event.sequence <= turn.after) continue;
            if (event.sequence === 1) {
              turn.node.dataset.day = new Date(event.at).toLocaleDateString();
              dayLabels();
            }
            renderEvent(turn, event, page.html[String(event.sequence)]);
            turn.after = event.sequence;
          }
          turn.more = page.more; turn.sealed = page.sealed;
          turn.archive.querySelector('summary').textContent = 'Exchange details · ' + page.event_count + ' events';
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
    if (!display) {
      const last = Math.max(0, ...Array.from(turns.values(), t => t.ref.sequence));
      if (refs.some(ref => ref.sequence > last)) newer.hidden = false;
      return;
    }
    const added = [];
    mutate(() => { for (const ref of refs) if (!turns.has(ref.id)) added.push(addTurn(ref)); });
    before = earlierCursor(Array.from(turns.values(), t => t.ref.sequence));
    mutate(() => {
      earlier.hidden = !before;
      empty.hidden = turns.size !== 0;
    });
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
          const details = status ? [status.status, status.summary].filter(Boolean).join(' · ').replace(/_/g, ' ') : '';
          const text = 'Current · ' + (details || 'no live status reported');
          if (node.textContent !== text && !selectionIn(node)) mutate(() => { node.textContent = text; });
        }
      } catch (_) {
        for (const node of nodes) if (node.dataset.run.startsWith(project + '/')) node.textContent = 'Current · status unavailable';
      }
    }
  }
  let runRefresh = 0;
  async function poll() {
    if (polling || doc.hidden) return;
    polling = true;
    try {
      current = await api('/chat/api/status');
      const label = [current.backend, current.model, current.state, current.detail, current.retry_at && 'Retry after ' + new Date(current.retry_at).toLocaleString()].filter(Boolean).join(' · ');
      if (statusNode.textContent !== label && !selectionIn(statusNode)) statusNode.textContent = label;
      stop.hidden = !current.turn_id || current.state === 'unavailable' || current.state === 'reconciliation required';
      stop.disabled = current.state === 'stopping';
      if (!turns.size && pinned) await loadPinned();
      else await history(restore && !turns.size ? before : 0, latestMode || !turns.size);
      await Promise.all(Array.from(turns.values()).filter(t => !t.sealed || t.more).map(loadTurn));
      if (Date.now() - runRefresh > 5000) { await refreshRuns(); runRefresh = Date.now(); }
      errors.poll = current.error || '';
    } catch (error) { errors.poll = 'Connection unavailable · ' + error.message; }
    finally { polling = false; showErrors(); }
  }
  form.addEventListener('submit', async event => {
    event.preventDefault(); if (sending) return;
    try {
      draft.text = input.value;
      sending = true; errors.send = '';
      const ref = await submitDraft(draft, id, persist, outgoing => api('/chat/api/messages', outgoing));
      ack(ref);
      if (latestMode) mutate(() => { const turn = addTurn(ref); loadTurn(turn).catch(error => { errors.poll = error.message; showErrors(); }); });
      else newer.hidden = false;
      if (doc.activeElement === send) input.focus({ preventScroll: true });
    } catch (error) { errors.send = error.message; }
    finally { sending = false; persist(); }
  });
  discardRetry.addEventListener('click', () => {
    if (!sending && root.confirm('Discard this local retry? Accepted messages remain in history.')) {draft.outbox = null; errors.send = ''; persist();}
  });
  input.addEventListener('input', () => { persist(); sizeInput(); });
  input.addEventListener('keydown', event => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) { event.preventDefault(); form.requestSubmit(); }
  });
  stop.addEventListener('click', async () => {
    if (!current.turn_id) return;
    stop.disabled = true;
    try { await api('/chat/api/stop', { turn_id: current.turn_id }); errors.send = ''; }
    catch (error) { errors.send = error.message; }
    finally { stop.disabled = false; showErrors(); poll(); }
  });
  earlier.addEventListener('click', loadEarlier);
  newer.addEventListener('click', () => { if (latestMode) { follow = true; pane.scrollTop = pane.scrollHeight; newer.hidden = true; applyPending(); } else followLatest(); });
  pane.addEventListener('scroll', () => {
    follow = atBottom();
    if (follow && latestMode) { newer.hidden = true; applyPending(); }
    const held = anchor();
    if (held) {
      const turnNode = held.node.closest('.moe-turn'); const turn = turns.get(turnNode.dataset.turn);
      try { sessionStorage.setItem(positionKey, JSON.stringify({ turn_id: turn.ref.id, sequence: turn.ref.sequence, event: Number(held.node.dataset.sequence), offset: held.node.getBoundingClientRect().top - pane.getBoundingClientRect().top })); } catch (_) {}
    }
  });
  doc.addEventListener('selectionchange', applyPending);
  doc.addEventListener('visibilitychange', () => { if (!doc.hidden) poll(); });
  root.addEventListener('pagehide', persist);
  // Dynamic viewport height keeps the composer above a phone's soft keyboard.
  if (root.visualViewport) {
    const viewport = () => { doc.querySelector('.moe-shell').style.height = root.visualViewport.height + 'px'; if (follow) pane.scrollTop = pane.scrollHeight; };
    root.visualViewport.addEventListener('resize', viewport); viewport();
  }
  async function loadPinned() {
    const page = await api('/chat/api/view?turn=' + encodeURIComponent(pinned) + '&limit=24');
    const turn = addTurn(page.reference); before = earlierCursor([page.reference.sequence]);
    earlier.hidden = !before; await loadTurn(turn);
  }
  sizeInput(); persist();
  (async () => {
    try {
      if (pinned) await loadPinned();
      else await history(before, true);
      await poll();
    } catch (error) { errors.poll = error.message; showErrors(); }
    setInterval(poll, 1000);
  })();
})(globalThis);
