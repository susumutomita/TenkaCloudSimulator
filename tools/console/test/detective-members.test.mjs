import test from 'node:test';
import assert from 'node:assert/strict';
import {createMembersStore, errorMessage, inviteNotice, readBody, removeNotice, validAccountId, validEmail, PAGE_SIZE} from '../src/detective-members.mjs';

const GRAPH_A = 'arn:aws:detective:us-east-1:000000000000:graph:' + 'a'.repeat(32);
const GRAPH_B = 'arn:aws:detective:us-east-1:000000000000:graph:' + 'b'.repeat(32);
const member = id => ({AccountId: id, EmailAddress: 'a@example.test', Status: 'VERIFICATION_FAILED', UpdatedTime: '2026-11-06T12:00:00.123Z'});

// A request double whose answers the test releases one by one, in any order.
function harness() {
  const calls = [];
  const states = [];
  const request = (path, options) => new Promise((resolve, reject) => {
    const call = {path, body: JSON.parse(options.body), headers: options.headers, signal: options.signal,
      answer: (body, status = 200) => resolve({ok: status < 300, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)}),
      fail: error => reject(error)};
    calls.push(call);
  });
  const store = createMembersStore({request, region: 'us-east-1', notify: state => states.push(state)});
  const settle = () => new Promise(resolve => setImmediate(resolve));
  return {calls, states, store, settle, last: () => calls[calls.length - 1]};
}

async function ready(h, graph, body) {
  const loading = h.store.loadGraphs();
  h.last().answer({GraphList: graph ? [{Arn: graph, CreatedTime: '2026-11-06T12:00:00.123Z'}] : []});
  await h.settle();
  if (graph) {
    h.last().answer(body);
    await h.settle();
  }
  await loading;
}

test('account identifiers are 12 digits and email addresses follow the official pattern', () => {
  for (const good of ['000000000000', '123456789012']) assert.equal(validAccountId(good), true, good);
  for (const bad of ['', '12345678901', '1234567890123', '12345678901a', ' 123456789012', null]) assert.equal(validAccountId(bad), false, String(bad));
  for (const good of ['a@example.test', 'a@b@example.test', 'first last@sub-1.example.com', 'a@' + 'x'.repeat(50) + '.test',
    'a\u0080b@example.test', 'a\u00a0b@example.test', 'a\u2027b\u202ac@example.test']) assert.equal(validEmail(good), true, good);
  for (const bad of ['', 'a', '@example.test', 'a@example', 'a@example.t', 'a@example.t3st', 'a@-example.test', 'a@example-.test', 'a@exa_mple.test', 'a@example..test', 'a\nb@example.test',
    'a@' + 'x'.repeat(64) + '.test', 'a'.repeat(60) + '@example.test']) assert.equal(validEmail(bad), false, bad);
});

test('the local part refuses every line break the server refuses, not only CR and LF', () => {
  for (const brk of ['\r', '\n', '\u0085', '\u2028', '\u2029']) {
    assert.equal(validEmail('a' + brk + 'b@example.test'), false, 'U+' + brk.codePointAt(0).toString(16).toUpperCase().padStart(4, '0'));
  }
});

test('the local part refuses the ASCII control characters the server refuses, a tab among them', () => {
  // detectiveEmail refuses U+0000 to U+001F and U+007F in the local part. The
  // characters are built from their code points, so no escape is misread.
  const label = code => 'U+' + code.toString(16).toUpperCase().padStart(4, '0');
  const classes = {
    'NUL': [0x00],
    'tab': [0x09],
    'the other C0 controls': Array.from({length: 0x20}, (_, code) => code).filter(code => ![0x00, 0x09, 0x0a, 0x0d].includes(code)),
    'DEL': [0x7f],
  };
  for (const [name, codes] of Object.entries(classes)) {
    for (const code of codes) {
      assert.equal(validEmail('a' + String.fromCharCode(code) + 'b@example.test'), false, name + ' ' + label(code));
    }
  }
  assert.equal(validEmail(String.fromCharCode(0) + '@example.test'), false, 'an address that is only a NUL');
  // The neighbours of those ranges stay accepted, as the server accepts them:
  // a space, a tilde and the C1 controls other than U+0085.
  for (const code of [0x20, 0x7e, 0x80, 0x84, 0x86, 0x9f]) {
    assert.equal(validEmail('a' + String.fromCharCode(code) + 'b@example.test'), true, label(code));
  }
});

test('an empty body is an empty answer and a body that is not a JSON object is reported by status', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(' \n'), {});
  assert.deepEqual(readBody('{"MemberDetails":[]}'), {MemberDetails: []});
  for (const text of ['<html>', '[]', '"text"', 'null']) assert.equal(errorMessage(502, readBody(text)), 'HTTP 502', text);
  assert.equal(errorMessage(400, {message: 'lower'}), 'lower');
  assert.equal(errorMessage(400, {Message: 'upper'}), 'upper');
  assert.equal(errorMessage(403, {}), 'HTTP 403');
});

test('write notices report what happened to the one account that was sent', () => {
  assert.deepEqual(inviteNotice('111122223333', {Members: [{AccountId: '111122223333', Status: 'INVITED'}], UnprocessedAccounts: []}), {kind: 'invited', account: '111122223333', status: 'INVITED'});
  assert.equal(inviteNotice('111122223333', {Members: [{AccountId: '111122223333', Status: 'VERIFICATION_FAILED'}]}).kind, 'unverified');
  assert.deepEqual(inviteNotice('111122223333', {Members: [], UnprocessedAccounts: [{AccountId: '111122223333', Reason: 'already'}]}), {kind: 'unprocessed', account: '111122223333', reason: 'already'});
  assert.deepEqual(removeNotice('111122223333', {AccountIds: ['111122223333'], UnprocessedAccounts: []}), {kind: 'removed', account: '111122223333'});
  assert.deepEqual(removeNotice('111122223333', {UnprocessedAccounts: [{AccountId: '111122223333', Reason: 'missing'}]}), {kind: 'unprocessed', account: '111122223333', reason: 'missing'});
  assert.deepEqual(removeNotice('111122223333', {}), {kind: 'unprocessed', account: '111122223333', reason: ''});
});

test('the graph list follows NextToken and the members of the listed graph are loaded', async () => {
  const h = harness();
  const loading = h.store.loadGraphs();
  assert.deepEqual([h.calls[0].path, h.calls[0].body, h.calls[0].headers['X-Simulator-Service'], h.calls[0].headers['X-Simulator-Region']], ['/graphs/list', {}, 'detective', 'us-east-1']);
  h.calls[0].answer({GraphList: [], NextToken: 'more'});
  await h.settle();
  assert.deepEqual(h.calls[1].body, {NextToken: 'more'});
  h.calls[1].answer({GraphList: [{Arn: GRAPH_A}]});
  await h.settle();
  assert.deepEqual([h.calls[2].path, h.calls[2].body], ['/graph/members/list', {GraphArn: GRAPH_A, MaxResults: PAGE_SIZE}]);
  h.calls[2].answer('');
  await loading;
  const state = h.store.state();
  assert.equal(state.graphArn, GRAPH_A);
  assert.deepEqual([state.members.status, state.members.items, state.members.hasNext, state.members.error], ['ready', [], false, null]);
});

test('Next twice and Previous: the first page is tokenless and each NextToken opens the page after it', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')], NextToken: 't1'});
  assert.equal(h.store.state().members.hasNext, true);
  let moving = h.store.next();
  assert.deepEqual(h.last().body, {GraphArn: GRAPH_A, MaxResults: PAGE_SIZE, NextToken: 't1'});
  h.last().answer({MemberDetails: [member('100000000002')], NextToken: 't2'});
  await moving;
  assert.equal(h.store.state().members.page, 1);
  moving = h.store.next();
  assert.equal(h.last().body.NextToken, 't2');
  h.last().answer({MemberDetails: [member('100000000003')]});
  await moving;
  assert.deepEqual([h.store.state().members.page, h.store.state().members.hasNext, h.store.state().members.items[0].AccountId], [2, false, '100000000003']);
  assert.equal(h.store.next(), undefined, 'there is no page after the last one');
  moving = h.store.previous();
  assert.equal(h.last().body.NextToken, 't1');
  h.last().answer({MemberDetails: [member('100000000002')], NextToken: 't2b'});
  await moving;
  moving = h.store.previous();
  assert.equal('NextToken' in h.last().body, false, 'the first page is requested without a token');
  h.last().answer({MemberDetails: [member('100000000001')], NextToken: 't1'});
  await moving;
  assert.equal(h.store.state().members.page, 0);
  assert.equal(h.store.previous(), undefined);
});

test('a page answer that arrives after another page was requested is dropped and its request aborted', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')], NextToken: 't1'});
  const slow = h.store.next();
  const first = h.last();
  const again = h.store.refreshMembers();
  const second = h.last();
  assert.equal(first.signal.aborted, true);
  assert.equal(second.body.NextToken, undefined, 'the refresh reloads the page that is shown');
  second.answer({MemberDetails: [member('100000000009')]});
  await again;
  first.answer({MemberDetails: [member('100000000002')], NextToken: 't2'});
  await slow;
  const members = h.store.state().members;
  assert.deepEqual([members.page, members.items.map(item => item.AccountId), members.hasNext], [0, ['100000000009'], false]);
});

test('members loaded for a replaced graph never show under the new graph, even when they arrive last', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')]});
  const stale = h.store.refreshMembers();
  const old = h.last();
  const reloading = h.store.loadGraphs();
  h.last().answer({GraphList: [{Arn: GRAPH_B}]});
  await h.settle();
  assert.equal(old.signal.aborted, true);
  assert.deepEqual([h.store.state().graphArn, h.store.state().members.items], [GRAPH_B, []], 'the old graph\'s members are cleared at once');
  const fresh = h.last();
  assert.equal(fresh.body.GraphArn, GRAPH_B);
  fresh.answer({MemberDetails: [member('200000000001')]});
  await reloading;
  old.answer({MemberDetails: [member('100000000001')], NextToken: 'old'});
  await stale;
  const state = h.store.state();
  assert.deepEqual([state.graphArn, state.members.items.map(item => item.AccountId), state.members.hasNext], [GRAPH_B, ['200000000001'], false]);
  // A write after the change names the graph that is shown, never the old one.
  const removing = h.store.remove('200000000001');
  assert.deepEqual([h.last().path, h.last().body], ['/graph/members/removal', {GraphArn: GRAPH_B, AccountIds: ['200000000001']}]);
  h.last().answer({AccountIds: ['200000000001'], UnprocessedAccounts: []});
  await h.settle();
  h.last().answer({MemberDetails: []});
  await removing;
});

test('a member list that failed for the old graph does not mark the new graph as failed', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: []});
  const stale = h.store.refreshMembers();
  const old = h.last();
  const reloading = h.store.loadGraphs();
  h.last().answer({GraphList: []});
  await reloading;
  old.answer({message: 'gone'}, 404);
  await stale;
  assert.deepEqual([h.store.state().graphArn, h.store.state().members.error, h.store.state().members.status], [null, null, 'idle']);
});

test('each section keeps its own failure: a successful write does not hide a failed list', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: []});
  const listing = h.store.refreshMembers();
  h.last().answer({message: 'members are unreadable'}, 500);
  await listing;
  assert.equal(h.store.state().members.error, 'members are unreadable');

  const inviting = h.store.invite('111122223333', 'a@example.test');
  assert.deepEqual(h.last().body, {GraphArn: GRAPH_A, DisableEmailNotification: true, Accounts: [{AccountId: '111122223333', EmailAddress: 'a@example.test'}]});
  h.last().answer({Members: [{AccountId: '111122223333', Status: 'INVITED'}], UnprocessedAccounts: []});
  await h.settle();
  h.last().answer({message: 'members are still unreadable'}, 500);
  await inviting;
  let state = h.store.state();
  assert.equal(state.write.notice.kind, 'invited');
  assert.deepEqual([state.members.error, state.members.items], ['members are still unreadable', []], 'the list failure stays beside the success');

  // A failed write keeps the list failure, and a failed graph list keeps both.
  const refused = h.store.remove('111122223333');
  h.last().answer({message: 'IAM evaluation: explicit-deny'}, 403);
  await refused;
  const graphs = h.store.loadGraphs();
  h.last().answer('<html>bad gateway</html>', 502);
  await graphs;
  state = h.store.state();
  assert.deepEqual([state.write.error, state.write.notice, state.graphs.error], ['IAM evaluation: explicit-deny', null, 'HTTP 502']);
});

test('a failed graph list shows no graph and no members: what was loaded before is not presented as current', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')], NextToken: 't1'});
  const slow = h.store.refreshMembers();
  const pending = h.last();
  const refreshing = h.store.refresh();
  h.last().answer({message: 'IAM evaluation: explicit-deny'}, 403);
  await refreshing;
  assert.equal(pending.signal.aborted, true, 'the member load of the graph that is no longer confirmed is aborted');
  pending.answer({MemberDetails: [member('100000000001')]});
  await slow;
  const state = h.store.state();
  assert.deepEqual([state.graphs.status, state.graphs.error, state.graphs.items, state.graphArn], ['error', 'IAM evaluation: explicit-deny', [], null]);
  assert.deepEqual([state.members.status, state.members.items, state.members.hasNext, state.members.page], ['idle', [], false, 0]);
  assert.equal(h.store.invite('111122223333', 'a@example.test'), null, 'no write is offered against an unconfirmed graph');
  // The next successful list brings the graph and its first page back.
  const again = h.store.refresh();
  h.last().answer({GraphList: [{Arn: GRAPH_A}]});
  await h.settle();
  assert.deepEqual(h.last().body, {GraphArn: GRAPH_A, MaxResults: PAGE_SIZE});
  h.last().answer({MemberDetails: [member('100000000001')]});
  await again;
  assert.deepEqual([h.store.state().graphArn, h.store.state().members.items.length, h.store.state().graphs.error], [GRAPH_A, 1, null]);
});

test('a write that answers after disposal publishes nothing and starts no further request', async () => {
  for (const [start, answer] of [
    [h => h.store.invite('111122223333', 'a@example.test'), {Members: [{AccountId: '111122223333', Status: 'INVITED'}]}],
    [h => h.store.remove('100000000001'), {AccountIds: ['100000000001']}],
    [h => h.store.enable(), {GraphArn: GRAPH_A}],
  ]) {
    const h = harness();
    await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')]});
    const writing = start(h);
    const write = h.last();
    h.store.dispose();
    const [calls, states] = [h.calls.length, h.states.length];
    write.answer(answer);
    await writing;
    await h.settle();
    assert.deepEqual([h.calls.length, h.states.length], [calls, states], write.path);
  }
  const h = harness();
  h.store.dispose();
  await h.store.loadGraphs();
  await h.store.refresh();
  assert.deepEqual([h.calls.length, h.states.length], [0, 0], 'a disposed store sends nothing');
});

test('a refused write changes neither the member list nor the page that is shown', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')], NextToken: 't1'});
  const count = h.calls.length;
  const refused = h.store.invite('111122223333', 'a@example.test');
  await h.store.invite('444455556666', 'a@example.test');
  assert.equal(h.calls.length, count + 1, 'a write is not started while another one is running');
  h.last().answer({message: 'The simulator sends no invitation email.'}, 400);
  await refused;
  assert.equal(h.calls.length, count + 1, 'no reload follows a refusal');
  assert.deepEqual(h.store.state().members.items.map(item => item.AccountId), ['100000000001']);
});

test('enabling Detective lists the graphs again and loads the members of the new graph', async () => {
  const h = harness();
  await ready(h, null);
  assert.equal(h.store.invite('111122223333', 'a@example.test'), null, 'nothing can be invited without a graph');
  const enabling = h.store.enable();
  assert.deepEqual([h.last().path, h.last().body], ['/graph', {}]);
  h.last().answer({GraphArn: GRAPH_A});
  await h.settle();
  assert.equal(h.last().path, '/graphs/list');
  h.last().answer({GraphList: [{Arn: GRAPH_A}]});
  await h.settle();
  h.last().answer({MemberDetails: []});
  await enabling;
  assert.deepEqual([h.store.state().graphArn, h.store.state().write.notice], [GRAPH_A, {kind: 'enabled', graphArn: GRAPH_A}]);
});

test('disposing aborts the requests in flight and a network failure is reported in its own section', async () => {
  const h = harness();
  const loading = h.store.loadGraphs();
  h.last().fail(new Error('network down'));
  await loading;
  assert.equal(h.store.state().graphs.error, 'network down');
  await ready(h, GRAPH_A, {MemberDetails: []});
  const slow = h.store.refreshMembers();
  const pending = h.last();
  h.store.dispose();
  assert.equal(pending.signal.aborted, true);
  const before = h.states.length;
  pending.answer({MemberDetails: [member('100000000001')]});
  await slow;
  assert.equal(h.states.length, before, 'nothing is published after disposal');
});

test('a refresh asks for the graph again: the same graph reloads the shown page, a deleted graph clears it', async () => {
  const h = harness();
  await ready(h, GRAPH_A, {MemberDetails: [member('100000000001')], NextToken: 't1'});
  const moving = h.store.next();
  h.last().answer({MemberDetails: [member('100000000002')]});
  await moving;
  let refreshing = h.store.refresh();
  assert.equal(h.last().path, '/graphs/list');
  h.last().answer({GraphList: [{Arn: GRAPH_A}]});
  await h.settle();
  assert.deepEqual(h.last().body, {GraphArn: GRAPH_A, MaxResults: PAGE_SIZE, NextToken: 't1'});
  h.last().answer({MemberDetails: [member('100000000003')]});
  await refreshing;
  assert.deepEqual(h.store.state().members.items.map(item => item.AccountId), ['100000000003']);
  const count = h.calls.length;
  refreshing = h.store.refresh();
  h.last().answer({GraphList: []});
  await refreshing;
  assert.equal(h.calls.length, count + 1, 'no member request is sent for a graph that is gone');
  assert.deepEqual([h.store.state().graphArn, h.store.state().members.items], [null, []]);
});
