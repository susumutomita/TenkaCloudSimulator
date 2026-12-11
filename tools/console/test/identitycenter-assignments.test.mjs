import test from 'node:test';
import assert from 'node:assert/strict';
import {PAGE_SIZE, createAssignments, createdAt, errorMessage, readBody, validPrincipalId} from '../src/identitycenter-assignments.mjs';

const INSTANCE = 'arn:aws:sso:::instance/ssoins-aaaaaaaaaaaaaaaa';
const OTHER = 'arn:aws:sso:::instance/ssoins-bbbbbbbbbbbbbbbb';
const ADMIN = INSTANCE + '/ps-1111111111111111';
const AUDIT = INSTANCE + '/ps-2222222222222222';
const USER = 'f81d4fae-7dec-11d0-a765-00a0c91e6bf6';
const INSTANCES = {Instances: [{InstanceArn: INSTANCE, Name: 'center', OwnerAccountId: '000000000000'}, {InstanceArn: OTHER, Name: 'other', OwnerAccountId: '000000000000'}]};
const row = n => ({AccountId: '000000000000', PermissionSetArn: ADMIN, PrincipalType: 'USER', PrincipalId: 'p' + n});

// A fake transport: every request is recorded and answered when the test
// says so, so responses can arrive in any order.
function transport() {
  const sent = [];
  const request = (path, options) => new Promise((resolve, reject) => {
    const entry = {path, operation: options.headers['X-Amz-Target'].split('.')[1], input: JSON.parse(options.body), headers: options.headers, signal: options.signal,
      answer: (body, status = 200) => resolve({ok: status < 300, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)}), fail: reject};
    sent.push(entry);
  });
  const pending = operation => sent.filter(entry => entry.operation === operation && !entry.done);
  const answer = (operation, body, status) => {
    const [entry] = pending(operation);
    assert.ok(entry, 'no pending ' + operation + ' among ' + sent.map(e => e.operation));
    entry.done = true;
    entry.answer(body, status);
    return entry;
  };
  return {sent, request, answer, pending};
}

const settle = () => new Promise(resolve => setTimeout(resolve, 0));

// ready loads the instances, both request lists and the permission sets.
async function ready(io, store) {
  const loading = store.loadInstances();
  io.answer('ListInstances', INSTANCES);
  await settle();
  io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: []});
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: []});
  io.answer('ListPermissionSets', {PermissionSets: [ADMIN, AUDIT]});
  await loading;
  await settle();
}

test('principal identifiers follow the official GUID pattern', () => {
  assert.equal(validPrincipalId(USER), true);
  assert.equal(validPrincipalId('906769a1c2-' + USER), true);
  for (const bad of ['', 'alice', USER + '0', 'x' + USER, '906769A1C2-' + USER, ' ' + USER]) assert.equal(validPrincipalId(bad), false, bad);
});

test('an empty body is an empty answer and a non-JSON body reports its HTTP status', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.equal(errorMessage(400, readBody('{"__type":"ConflictException","Message":"The account assignment already exists."}')), 'The account assignment already exists.');
  assert.equal(errorMessage(502, readBody('<html>Bad Gateway</html>')), 'HTTP 502');
  assert.equal(errorMessage(200, readBody('[1]')), 'HTTP 200');
  assert.equal(createdAt(Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000), '2026-11-06T12:00:00.123Z');
  assert.equal(createdAt('2026-11-06T12:00:00Z'), '-');
});

test('the panel sends JSON 1.1 requests and lists every page of instances, permission sets and requests', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'ap-northeast-1'});
  const loading = store.loadInstances();
  const first = io.answer('ListInstances', {Instances: [INSTANCES.Instances[0]], NextToken: 't1'});
  assert.deepEqual([first.path, first.headers['Content-Type'], first.headers['X-Amz-Target'], first.headers['X-Simulator-Region'], first.input],
    ['/', 'application/x-amz-json-1.1', 'SWBExternalService.ListInstances', 'ap-northeast-1', {}]);
  await settle();
  assert.deepEqual(io.answer('ListInstances', {Instances: [INSTANCES.Instances[1]]}).input, {NextToken: 't1'});
  await settle();
  // The first instance is selected, with the account that owns it.
  assert.deepEqual([store.state.instance, store.state.account, store.state.instances.items.length], [INSTANCE, '000000000000', 2]);
  io.answer('ListPermissionSets', {PermissionSets: [ADMIN], NextToken: 's1'});
  io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: [{RequestId: 'c1', Status: 'SUCCEEDED', CreatedDate: 1}], NextToken: 'c'});
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: []});
  await settle();
  assert.deepEqual(io.answer('ListPermissionSets', {PermissionSets: [AUDIT]}).input, {InstanceArn: INSTANCE, NextToken: 's1'});
  assert.deepEqual(io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: [{RequestId: 'c2', Status: 'IN_PROGRESS', CreatedDate: 2}]}).input, {InstanceArn: INSTANCE, NextToken: 'c'});
  await loading;
  await settle();
  assert.deepEqual(store.state.sets.items, [ADMIN, AUDIT]);
  assert.deepEqual(store.state.creations.items.map(item => item.RequestId), ['c1', 'c2']);
  assert.equal(store.state.set, '');
});

test('an account without an instance shows an empty panel and sends nothing further', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  const loading = store.loadInstances();
  io.answer('ListInstances', {});
  await loading;
  assert.deepEqual([store.state.instance, store.state.instances.error, io.sent.length], ['', '', 1]);
  await store.refresh();
  await store.create('USER', USER);
  assert.equal(io.sent.length, 1);
});

test('Next twice and Previous keep the first page tokenless and each token at the next index', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  assert.deepEqual(io.answer('ListAccountAssignments', {AccountAssignments: [row(1)], NextToken: 'a'}).input,
    {InstanceArn: INSTANCE, AccountId: '000000000000', PermissionSetArn: ADMIN, MaxResults: PAGE_SIZE});
  await step;
  assert.deepEqual([store.state.assignments.page, store.state.assignments.more, store.state.assignments.tokens], [0, true, [undefined, 'a']]);
  step = store.next();
  assert.equal(io.answer('ListAccountAssignments', {AccountAssignments: [row(2)], NextToken: 'b'}).input.NextToken, 'a');
  await step;
  step = store.next();
  assert.equal(io.answer('ListAccountAssignments', {AccountAssignments: [row(3)]}).input.NextToken, 'b');
  await step;
  assert.deepEqual([store.state.assignments.page, store.state.assignments.more, store.state.assignments.items, store.state.assignments.tokens], [2, false, [row(3)], [undefined, 'a', 'b']]);
  // No further page: Next sends nothing.
  await store.next();
  assert.equal(io.pending('ListAccountAssignments').length, 0);
  step = store.previous();
  assert.equal(io.answer('ListAccountAssignments', {AccountAssignments: [row(2)], NextToken: 'b2'}).input.NextToken, 'a');
  await step;
  assert.deepEqual(store.state.assignments.tokens, [undefined, 'a', 'b2']);
  step = store.previous();
  assert.equal('NextToken' in io.answer('ListAccountAssignments', {AccountAssignments: [row(1)], NextToken: 'a'}).input, false);
  await step;
  assert.equal(store.state.assignments.page, 0);
  await store.previous();
  assert.equal(io.pending('ListAccountAssignments').length, 0);
});

test('changing the permission set aborts the older load, clears its rows and ignores its late answer', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)]});
  await step;
  const old = store.selectSet(ADMIN);
  const [stale] = io.pending('ListAccountAssignments');
  step = store.selectSet(AUDIT);
  // The previous selection's rows are gone at once and its request is aborted.
  assert.deepEqual([store.state.set, store.state.assignments.items, stale.signal.aborted], [AUDIT, [], true]);
  const [current] = io.pending('ListAccountAssignments').slice(1);
  current.done = true;
  current.answer({AccountAssignments: [{...row(9), PermissionSetArn: AUDIT}]});
  await step;
  // The older answer arrives last and must not replace the newer rows.
  stale.done = true;
  stale.answer({AccountAssignments: [row(1), row(2)], NextToken: 'stale'});
  await old;
  await settle();
  assert.deepEqual([store.state.assignments.items.map(item => item.PrincipalId), store.state.assignments.more, store.state.assignments.loading, store.state.assignments.error], [['p9'], false, false, '']);
  // A late failure of the older load is ignored as well.
  const failing = store.selectSet(ADMIN);
  const [lost] = io.pending('ListAccountAssignments');
  step = store.selectSet(AUDIT);
  io.pending('ListAccountAssignments')[1].answer({AccountAssignments: []});
  await step;
  lost.answer({Message: 'gone'}, 400);
  await failing;
  assert.equal(store.state.assignments.error, '');
});

test('changing the instance clears the permission set, the rows and the requests of the previous one', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)]});
  await step;
  let refreshed = store.refresh();
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)]});
  io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: [{RequestId: 'c-old'}]});
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: [{RequestId: 'd-old'}]});
  await refreshed;
  assert.deepEqual([store.state.creations.items.length, store.state.deletions.items.length], [1, 1]);
  const refreshing = store.refresh();
  const stale = [...io.pending('ListAccountAssignments'), ...io.pending('ListAccountAssignmentCreationStatus'), ...io.pending('ListAccountAssignmentDeletionStatus')];
  assert.equal(stale.length, 3);
  step = store.selectInstance(OTHER);
  assert.deepEqual([store.state.instance, store.state.set, store.state.assignments.items, store.state.sets.items], [OTHER, '', [], []]);
  assert.deepEqual([store.state.creations.items, store.state.deletions.items], [[], []]);
  assert.deepEqual(stale.map(entry => entry.signal.aborted), [true, true, true]);
  for (const entry of stale) {
    entry.done = true;
    entry.answer({AccountAssignments: [row(1)], AccountAssignmentsCreationStatus: [{RequestId: 'old'}], AccountAssignmentsDeletionStatus: [{RequestId: 'old'}]});
  }
  await refreshing;
  assert.equal(io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: []}).input.InstanceArn, OTHER);
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: []});
  assert.equal(io.answer('ListPermissionSets', {PermissionSets: []}).input.InstanceArn, OTHER);
  await step;
  assert.deepEqual([store.state.assignments.items, store.state.creations.items, store.state.deletions.items], [[], [], []]);
  // Without a permission set a write is not sent.
  await store.create('USER', USER);
  assert.equal(io.pending('CreateAccountAssignment').length, 0);
});

test('each section keeps its own error and a successful write does not hide a failed list', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  io.answer('ListAccountAssignments', '<html>Bad Gateway</html>', 502);
  await step;
  assert.equal(store.state.assignments.error, 'HTTP 502');
  step = store.create('GROUP', USER);
  assert.equal(store.state.write.busy, true);
  // A second write is not sent while the first one is in flight.
  await store.remove(row(1));
  assert.equal(io.pending('DeleteAccountAssignment').length, 0);
  assert.deepEqual(io.answer('CreateAccountAssignment', {AccountAssignmentCreationStatus: {RequestId: 'r-1', Status: 'IN_PROGRESS'}}).input,
    {InstanceArn: INSTANCE, TargetId: '000000000000', TargetType: 'AWS_ACCOUNT', PermissionSetArn: ADMIN, PrincipalType: 'GROUP', PrincipalId: USER});
  await settle();
  // The write succeeded; the list is reloaded and fails again, and both are shown.
  assert.deepEqual([store.state.write.success, store.state.write.error, store.state.assignments.error], ['r-1', '', '']);
  io.answer('ListAccountAssignmentCreationStatus', {Message: 'status failed'}, 500);
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: []});
  io.answer('ListAccountAssignments', {Message: 'list failed'}, 500);
  await step;
  assert.deepEqual([store.state.write.success, store.state.assignments.error, store.state.creations.error, store.state.deletions.error], ['r-1', 'list failed', 'status failed', '']);
  // A failed write reports its own error and leaves the lists' errors alone.
  step = store.remove(row(1));
  assert.deepEqual(io.answer('DeleteAccountAssignment', {__type: 'ResourceNotFoundException', Message: 'The account assignment does not exist.'}, 400).input.PrincipalId, 'p1');
  await step;
  assert.deepEqual([store.state.write, store.state.assignments.error, store.state.creations.error],
    [{busy: false, error: 'The account assignment does not exist.', success: ''}, 'list failed', 'status failed']);
  assert.equal(io.pending('ListAccountAssignments').length, 0);
});

test('a refresh that is overtaken does not report its late failure, and a 200 answer that is not JSON is an error', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)]});
  await step;
  const older = store.refresh();
  const stale = io.sent.filter(entry => !entry.done);
  const newer = store.refresh();
  assert.deepEqual(stale.map(entry => entry.signal.aborted), [true, true, true]);
  for (const entry of io.sent.filter(entry => !entry.done && !stale.includes(entry))) {
    entry.done = true;
    entry.answer({AccountAssignments: [row(2)], AccountAssignmentsCreationStatus: [{RequestId: 'new'}], AccountAssignmentsDeletionStatus: []});
  }
  await newer;
  for (const entry of stale) {
    entry.done = true;
    entry.answer({Message: 'late failure'}, 500);
  }
  await older;
  await settle();
  const {assignments, creations, deletions} = store.state;
  assert.deepEqual([assignments.error, creations.error, deletions.error, assignments.loading, creations.loading], ['', '', '', false, false]);
  assert.deepEqual([assignments.items, creations.items], [[row(2)], [{RequestId: 'new'}]]);
  step = store.refresh();
  io.answer('ListAccountAssignments', '<html>login</html>');
  io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: []});
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: []});
  await step;
  assert.equal(store.state.assignments.error, 'HTTP 200');
});

test('a write that finishes after the selection changed reloads nothing for the new selection', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)]});
  await step;
  const writing = store.create('USER', USER);
  step = store.selectSet(AUDIT);
  io.answer('ListAccountAssignments', {AccountAssignments: []});
  await step;
  // The write was sent for the selection it was started on.
  assert.equal(io.answer('CreateAccountAssignment', {AccountAssignmentCreationStatus: {RequestId: 'r-2'}}).input.PermissionSetArn, ADMIN);
  await writing;
  assert.deepEqual([store.state.write.success, store.state.set, store.state.assignments.items], ['r-2', AUDIT, []]);
  assert.equal(io.sent.filter(entry => !entry.done).length, 0);
});

test('closing the panel aborts what is in flight and applies nothing afterwards', async () => {
  const io = transport();
  let notified = 0;
  const store = createAssignments({request: io.request, region: 'us-east-1', notify: () => notified++});
  await ready(io, store);
  const step = store.selectSet(ADMIN);
  const writing = store.create('USER', USER);
  const [list] = io.pending('ListAccountAssignments');
  const before = notified;
  store.close();
  assert.equal(list.signal.aborted, true);
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)]});
  io.answer('CreateAccountAssignment', {AccountAssignmentCreationStatus: {RequestId: 'r-3'}});
  await Promise.all([step, writing]);
  assert.deepEqual([store.state.assignments.items, store.state.write.success, notified], [[], '', before]);
});

test('a failed refresh shows its error and no rows of the previous load in each list', async () => {
  const io = transport();
  const store = createAssignments({request: io.request, region: 'us-east-1'});
  await ready(io, store);
  let step = store.selectSet(ADMIN);
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)], NextToken: 'n1'});
  await step;
  step = store.refresh();
  io.answer('ListAccountAssignmentCreationStatus', {AccountAssignmentsCreationStatus: [{RequestId: 'c1', Status: 'SUCCEEDED', CreatedDate: 1}]});
  io.answer('ListAccountAssignmentDeletionStatus', {AccountAssignmentsDeletionStatus: [{RequestId: 'd1', Status: 'IN_PROGRESS', CreatedDate: 2}]});
  io.answer('ListAccountAssignments', {AccountAssignments: [row(1)], NextToken: 'n1'});
  await step;
  assert.deepEqual([store.state.creations.items.length, store.state.deletions.items.length, store.state.assignments.items.length], [1, 1, 1]);
  step = store.refresh();
  io.answer('ListAccountAssignmentCreationStatus', {Message: 'creations failed'}, 500);
  io.answer('ListAccountAssignmentDeletionStatus', '<html>Bad Gateway</html>', 502);
  io.answer('ListAccountAssignments', {Message: 'list failed'}, 500);
  await step;
  const {assignments, creations, deletions} = store.state;
  assert.deepEqual([creations.error, deletions.error, assignments.error], ['creations failed', 'HTTP 502', 'list failed']);
  assert.deepEqual([creations.items, deletions.items, assignments.items, assignments.more], [[], [], [], false]);
});
