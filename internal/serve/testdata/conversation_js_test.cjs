const test = require('node:test');
const assert = require('node:assert/strict');
const { prepareSend, acknowledge, visible, appendText } = require('../static/moe.js');

test('an uncertain send retries its original identity and text while a new draft survives its ACK', () => {
  const draft = { text: 'first original', outbox: null };
  let ids = 0;
  const makeID = () => 'request-' + ++ids;
  const first = prepareSend(draft, makeID);
  draft.text = 'new draft typed during the request';
  assert.strictEqual(prepareSend(draft, makeID), first);
  assert.deepEqual(first, { request_id: 'request-1', text: 'first original' });
  assert.equal(ids, 1);
  assert.equal(acknowledge(draft, 'request-1'), true);
  assert.equal(draft.text, 'new draft typed during the request');
  assert.equal(draft.outbox, null);
  assert.deepEqual(prepareSend(draft, makeID), { request_id: 'request-2', text: draft.text });
});

test('interleaved acknowledgments cannot clear another client draft', () => {
  const draft = { text: 'my original', outbox: { request_id: 'mine', text: 'my original' } };
  assert.equal(acknowledge(draft, 'theirs'), false);
  assert.equal(draft.text, 'my original');
  assert.equal(draft.outbox.request_id, 'mine');
  assert.equal(acknowledge(draft, 'mine'), true);
  assert.equal(draft.text, '');
  assert.equal(draft.outbox, null);
  assert.equal(acknowledge(draft, 'mine'), false);
});

test('the composer validates UTF-8 size without truncating or assigning an ID', () => {
  const makeID = () => { throw new Error('must validate before allocating'); };
  for (const text of ['  \n', 'λ'.repeat(32769), '\ud800', '\udc00']) {
    const draft = { text, outbox: null };
    assert.throws(() => prepareSend(draft, makeID), /first|long|invalid/);
    assert.equal(draft.text, text);
    assert.equal(draft.outbox, null);
  }
  const draft = { text: 'λ'.repeat(32768), outbox: null };
  assert.equal(prepareSend(draft, () => 'exact-limit').text, draft.text);
});

test('a completed excerpt never shortens an already retained live stream', () => {
  const first = appendText('', { partial: true, text: 'original λ ' });
  const all = appendText(first, { partial: true, text: 'tail'.repeat(20000) });
  assert.equal(appendText(all, { text: all.slice(0, 100), excerpted: true }), all);
  assert.equal(appendText(first, { text: first + 'completed' }), first + 'completed');
});

test('original-byte display makes OSC/CSI controls inert while preserving prose', () => {
  assert.equal(visible('λ\n\ttext'), 'λ\n\ttext');
  assert.equal(visible('\x1b[2J\x1b]52;c;secret\x07'), '^[[2J^[]52;c;secret^G');
  assert.equal(visible('\x7f\x85'), '^?\ufffd');
  assert.ok(!visible('\x1b[2J').includes('\x1b'));
});
