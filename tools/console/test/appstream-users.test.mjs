import assert from 'node:assert/strict';
import test from 'node:test';
import {AppStreamUsersView, appStreamAll, appStreamCall, appStreamUserOperations, appStreamUsersPanel, createUserInput, readBody, validName} from '../src/appstream-users.mjs';

// A fake request whose answers the test releases one by one, in any order.
// Like the console's request, a non-2xx answer rejects with "<status>: ...".
function deferred() {
  const pending = [];
  const request = (path, init = {}) => new Promise((resolve, reject) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    pending.push({operation, input: JSON.parse(init.body), headers: init.headers, answer: (body, status = 200) => {
      const text = body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body);
      if (status >= 400) reject(Error(status + ': ' + text));
      else resolve({ok: true, status, text: async () => text});
    }});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));
function take(pending, operation, match = () => true) {
  const index = pending.findIndex(p => p.operation === operation && match(p.input));
  assert.notEqual(index, -1, 'no ' + operation + ' in ' + pending.map(p => p.operation));
  return pending.splice(index, 1)[0];
}

test('the panel needs the appstream model and every operation it calls', () => {
  const service = {model: 'appstream', operations: ['CreateStack', ...appStreamUserOperations]};
  assert.equal(appStreamUsersPanel(service), true);
  for (const op of appStreamUserOperations) assert.equal(appStreamUsersPanel({...service, operations: service.operations.filter(o => o !== op)}), false, op);
  assert.equal(appStreamUsersPanel({...service, model: 'workspaces'}), false);
});

test('inputs: users are created with SUPPRESS and documented name rules', () => {
  assert.deepEqual(createUserInput({email: ' ana@example.com ', first: 'Ana', last: ''}),
    {UserName: 'ana@example.com', AuthenticationType: 'USERPOOL', MessageAction: 'SUPPRESS', FirstName: 'Ana'});
  assert.throws(() => createUserInput({email: ''}), /email/);
  assert.throws(() => createUserInput({email: 'a b@example.com'}), /email/);
  assert.throws(() => createUserInput({email: 'ana@example.com', first: 'Ana!'}), /FirstName/);
  assert.equal(validName('front-desk_1.a'), true);
  for (const bad of ['', '-x', 'has space', 'x'.repeat(102)]) assert.equal(validName(bad), false, bad);
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
});

test('a call is a JSON 1.1 target request; an empty 200 is an empty answer', async () => {
  const {request, pending} = deferred();
  const call = appStreamCall(request, 'ap-northeast-1', 'EnableUser', {UserName: 'a'});
  pending[0].answer(undefined, 200);
  assert.deepEqual(await call, {});
  assert.equal(pending[0].headers['X-Amz-Target'], 'PhotonAdminProxyService.EnableUser');
  assert.equal(pending[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(pending[0].headers['X-Simulator-Service'], 'appstream');
});

test('lists follow every NextToken; the first page has none', async () => {
  const {request, pending} = deferred();
  const all = appStreamAll(request, 'us-east-1', 'DescribeUsers', {AuthenticationType: 'USERPOOL'}, 'Users');
  await tick();
  assert.deepEqual(pending[0].input, {AuthenticationType: 'USERPOOL'});
  pending.shift().answer({Users: [{UserName: 'a'}], NextToken: '1'});
  await tick();
  assert.deepEqual(pending[0].input, {AuthenticationType: 'USERPOOL', NextToken: '1'});
  pending.shift().answer({Users: [{UserName: 'b'}], NextToken: '2'});
  await tick();
  assert.equal(pending[0].input.NextToken, '2');
  pending.shift().answer({Users: [{UserName: 'c'}]});
  assert.deepEqual((await all).map(u => u.UserName), ['a', 'b', 'c']);
  const broken = appStreamAll(request, 'us-east-1', 'ListAssociatedStacks', {FleetName: 'f'}, 'Names');
  await tick();
  pending.shift().answer({});
  await assert.rejects(broken, /Unexpected ListAssociatedStacks/);
});

test('a late answer for the previous user never shows under the next one', async () => {
  const {request, pending} = deferred();
  const view = new AppStreamUsersView(request, 'us-east-1');
  view.selectUser('a@example.com');
  await tick();
  const second = view.selectUser('b@example.com');
  await tick();
  take(pending, 'DescribeUserStackAssociations', i => i.UserName === 'b@example.com').answer({UserStackAssociations: [{StackName: 'back'}]});
  await second;
  take(pending, 'DescribeUserStackAssociations', i => i.UserName === 'a@example.com').answer({UserStackAssociations: [{StackName: 'front'}]});
  await tick();
  assert.equal(view.state.user, 'b@example.com');
  assert.deepEqual(view.state.userStacks, ['back']);
});

test('a late answer for the previous fleet never shows under the next one', async () => {
  const {request, pending} = deferred();
  const view = new AppStreamUsersView(request, 'us-east-1');
  view.selectFleet('kiosk');
  await tick();
  const second = view.selectFleet('lab');
  await tick();
  take(pending, 'ListAssociatedStacks', i => i.FleetName === 'lab').answer({Names: ['back']});
  await second;
  take(pending, 'ListAssociatedStacks', i => i.FleetName === 'kiosk').answer({Names: ['front']});
  await tick();
  assert.deepEqual(view.state.fleetStacks, ['back']);
  view.selectFleet('bad name');
  assert.equal(view.state.fleet, null);
  assert.match(view.state.fleetStacksError, /fleet name/);
});

test('a write answered after the selection changed reports nothing and reloads nothing', async () => {
  const {request, pending} = deferred();
  const view = new AppStreamUsersView(request, 'us-east-1');
  view.selectUser('a@example.com');
  await tick();
  take(pending, 'DescribeUserStackAssociations').answer({UserStackAssociations: []});
  await tick();
  const assigning = view.assignStack('front', true);
  await tick();
  const write = take(pending, 'BatchAssociateUserStack');
  assert.deepEqual(write.input, {UserStackAssociations: [{StackName: 'front', UserName: 'a@example.com', AuthenticationType: 'USERPOOL'}]});
  view.selectUser('b@example.com');
  await tick();
  write.answer({errors: [{ErrorCode: 'STACK_NOT_FOUND', ErrorMessage: 'x'}]});
  await assigning;
  assert.equal(view.state.writeError, null);
  assert.ok(pending.every(p => p.input.UserName !== 'a@example.com'), 'no reload of the previous user');
});

test('per-item batch errors are shown; sessions and other sections keep their own errors', async () => {
  const {request, pending} = deferred();
  const view = new AppStreamUsersView(request, 'us-east-1');
  view.selectUser('a@example.com');
  await tick();
  take(pending, 'DescribeUserStackAssociations').answer({Message: 'boom'}, 500);
  await tick();
  assert.match(view.state.userStacksError, /^500/);
  const assigning = view.assignStack('absent', true);
  await tick();
  take(pending, 'BatchAssociateUserStack').answer({errors: [{ErrorCode: 'STACK_NOT_FOUND', ErrorMessage: 'The stack absent does not exist.'}]});
  await tick();
  take(pending, 'DescribeUserStackAssociations').answer({UserStackAssociations: []});
  await assigning;
  assert.equal(view.state.writeError, 'STACK_NOT_FOUND: The stack absent does not exist.');
  view.selectFleet('kiosk');
  await tick();
  take(pending, 'ListAssociatedStacks').answer({Names: []});
  await tick();
  const checking = view.checkSessions('front');
  await tick();
  const sessions = take(pending, 'DescribeSessions');
  assert.deepEqual(sessions.input, {StackName: 'front', FleetName: 'kiosk'});
  sessions.answer({Sessions: []});
  await checking;
  assert.deepEqual(view.state.sessions, {stack: 'front', items: []});
  const created = view.createUser({email: ''});
  await created;
  assert.match(view.state.writeError, /email/);
  const user = view.createUser({email: 'c@example.com'});
  await tick();
  const create = take(pending, 'CreateUser');
  assert.equal(create.input.MessageAction, 'SUPPRESS');
  create.answer(undefined, 200);
  await tick();
  take(pending, 'DescribeUsers').answer({Users: [{UserName: 'c@example.com', Enabled: true}]});
  await user;
  assert.equal(view.state.written, 'Created c@example.com');
  assert.equal(view.state.users.length, 1);
});
