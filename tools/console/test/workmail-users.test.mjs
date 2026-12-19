import test from 'node:test';
import assert from 'node:assert/strict';
import {WorkMailUsersView, readBody, readableError, validDisplayName, validEmail, validOrganization, validQuota, validUserName,
  workMailCall, workMailPanel, workMailUsers} from '../src/workmail-users.mjs';

const org = 'm-' + '0123456789abcdef'.repeat(2);
const other = 'm-' + 'fedcba9876543210'.repeat(2);

function reply(status, body) {
  return {ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body)};
}

// A fake WorkMail endpoint: answers by operation, or hands the call to a test.
function endpoint(answers) {
  const calls = [];
  const request = async (path, options) => {
    const operation = options.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(options.body);
    calls.push({operation, input, options});
    const answer = answers[operation];
    return typeof answer === 'function' ? answer(input, options) : reply(200, answer ?? {});
  };
  return {request, calls};
}

test('the panel appears only when every operation it calls is served', () => {
  const operations = ['CreateUser', 'DescribeUser', 'ListUsers', 'DeleteUser', 'RegisterToWorkMail', 'DeregisterFromWorkMail', 'GetMailboxDetails', 'UpdateMailboxQuota'];
  assert.ok(workMailPanel({model: 'workmail', operations}));
  assert.equal(workMailPanel({model: 'workmail', operations: operations.slice(1)}), false);
  assert.equal(workMailPanel({model: 'outposts', operations}), false);
});

test('inputs follow the pinned model patterns and limits', () => {
  assert.ok(validOrganization(org) && validOrganization(' ' + org + ' '));
  for (const bad of ['', 'm-123', org.toUpperCase(), 'x' + org.slice(1), org + '0']) assert.equal(validOrganization(bad), false, bad);
  assert.ok(validUserName('alice') && validUserName('a.b-c_d') && validUserName('x'.repeat(64)) && validUserName('al@example.com'));
  for (const bad of ['', 'x'.repeat(65), 'has space', 'a/b']) assert.equal(validUserName(bad), false, bad);
  assert.ok(validEmail('alice@acme.awsapps.com'));
  for (const bad of ['alice', 'a@b', 'a b@c.com', 'x'.repeat(65) + '@acme.com']) assert.equal(validEmail(bad), false, bad);
  assert.ok(validDisplayName('Alice') && !validDisplayName('') && !validDisplayName('  ') && !validDisplayName('a\nb') && !validDisplayName('x'.repeat(257)));
  assert.ok(validQuota('1') && validQuota('51200') && validQuota(' 2048 '));
  for (const bad of ['0', '51201', '1.5', '-1', 'ten', '']) assert.equal(validQuota(bad), false, bad);
});

test('bodies and errors are read without showing raw JSON', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('<html>'), {unreadable: true});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(readableError(Error('400: {"__type":"EntityStateException","message":"The user must be DISABLED."}')), '400: The user must be DISABLED.');
  assert.equal(readableError(Error('400: {"Message":"capital"}')), '400: capital');
  assert.equal(readableError(Error('HTTP 502')), 'HTTP 502');
});

test('a call sends the JSON 1.1 target, the service and the Region, and accepts an empty body', async () => {
  const {request, calls} = endpoint({RegisterToWorkMail: () => reply(200)});
  assert.deepEqual(await workMailCall(request, 'ap-northeast-1', 'RegisterToWorkMail', {OrganizationId: org}), {});
  const {options} = calls[0];
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Amz-Target'], 'WorkMailService.RegisterToWorkMail');
  assert.equal(options.headers['X-Simulator-Service'], 'workmail');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  await assert.rejects(workMailCall(async () => reply(400, {message: 'bad'}), 'us-east-1', 'ListUsers', {}), /400: bad/);
  await assert.rejects(workMailCall(async () => reply(200, '<html>'), 'us-east-1', 'ListUsers', {}), /HTTP 200/);
});

test('the user list follows every NextToken, the first page without one', async () => {
  const pages = [{Users: [{Id: 'u1'}], NextToken: 't1'}, {Users: [{Id: 'u2'}], NextToken: 't2'}, {Users: [{Id: 'u3'}]}];
  let page = 0;
  const {request, calls} = endpoint({ListUsers: () => reply(200, pages[page++])});
  assert.deepEqual((await workMailUsers(request, 'us-east-1', org)).map(u => u.Id), ['u1', 'u2', 'u3']);
  assert.deepEqual(calls.map(c => c.input), [{OrganizationId: org}, {OrganizationId: org, NextToken: 't1'}, {OrganizationId: org, NextToken: 't2'}]);
  await assert.rejects(workMailUsers(endpoint({ListUsers: {}}).request, 'us-east-1', org), /Unexpected ListUsers response/);
});

test('loading another organization aborts the first and drops its answer when it resolves last', async () => {
  const pending = [];
  const signals = [];
  const request = (path, options) => new Promise(resolve => {
    const input = JSON.parse(options.body);
    signals.push({org: input.OrganizationId, signal: options.signal});
    pending.push({org: input.OrganizationId, release: () => resolve(reply(200, {Users: [{Id: 'from-' + input.OrganizationId, State: 'DISABLED'}]}))});
  });
  const view = new WorkMailUsersView(request, 'us-east-1');
  const first = view.load(org);
  const second = view.load(other);
  assert.equal(signals[0].signal.aborted, true);
  pending.find(p => p.org === other).release();
  await second;
  pending.find(p => p.org === org).release();
  await first;
  assert.equal(view.state.org, other);
  assert.deepEqual(view.state.users.map(u => u.Id), ['from-' + other]);
});

test('selecting another user drops the first mailbox answer when it resolves last', async () => {
  const pending = {};
  const users = [{Id: 'u1', State: 'ENABLED'}, {Id: 'u2', State: 'ENABLED'}];
  const {request} = endpoint({
    ListUsers: {Users: users},
    GetMailboxDetails: input => new Promise(resolve => { pending[input.UserId] = () => resolve(reply(200, {MailboxQuota: input.UserId === 'u1' ? 1 : 2, MailboxSize: 0})); }),
  });
  const view = new WorkMailUsersView(request, 'us-east-1');
  await view.load(org);
  const first = view.select('u1');
  const second = view.select('u2');
  pending.u2();
  await second;
  pending.u1();
  await first;
  assert.equal(view.state.userId, 'u2');
  assert.equal(view.state.mailbox.MailboxQuota, 2);
});

test('a mailbox error of the earlier user is dropped too, and each section keeps its own error', async () => {
  const fail = {};
  const {request} = endpoint({
    ListUsers: {Users: [{Id: 'u1', State: 'ENABLED'}, {Id: 'u2', State: 'DISABLED'}]},
    GetMailboxDetails: input => new Promise((_, reject) => { fail[input.UserId] = () => reject(Error('400: {"message":"late"}')); }),
  });
  const view = new WorkMailUsersView(request, 'us-east-1');
  await view.load(org);
  const first = view.select('u1');
  await view.select('u2');
  fail.u1();
  await first;
  assert.equal(view.state.userId, 'u2');
  assert.equal(view.state.mailboxError, null);
  assert.equal(view.state.usersError, null);
});

test('a refused change keeps its error, leaves the list and is sent for the user selected at the start', async () => {
  const {request, calls} = endpoint({
    ListUsers: {Users: [{Id: 'u1', State: 'DISABLED'}, {Id: 'u2', State: 'DISABLED'}]},
    RegisterToWorkMail: () => reply(400, {message: 'The mail domain example.com is not a domain of the organization.'}),
  });
  const view = new WorkMailUsersView(request, 'us-east-1');
  await view.load(org);
  await view.select('u1');
  const running = view.enable('u1@example.com');
  assert.equal(view.state.changing, true);
  await view.select('u2');
  assert.equal(view.state.userId, 'u1', 'the selection cannot move while a change runs');
  await running;
  const sent = calls.find(c => c.operation === 'RegisterToWorkMail').input;
  assert.deepEqual(sent, {OrganizationId: org, EntityId: 'u1', Email: 'u1@example.com'});
  assert.equal(view.state.changeError, '400: The mail domain example.com is not a domain of the organization.');
  assert.equal(view.state.users.length, 2);
  assert.equal(view.state.changing, false);
});

test('a successful change reloads the list and the selected user, and a delete clears the selection', async () => {
  let enabled = false;
  const {request, calls} = endpoint({
    ListUsers: () => reply(200, {Users: [{Id: 'u1', State: enabled ? 'ENABLED' : 'DISABLED'}]}),
    RegisterToWorkMail: () => { enabled = true; return reply(200); },
    GetMailboxDetails: {MailboxQuota: 51200, MailboxSize: 0},
    UpdateMailboxQuota: () => reply(200),
    DeleteUser: () => reply(200),
    DeregisterFromWorkMail: () => { enabled = false; return reply(200); },
  });
  const view = new WorkMailUsersView(request, 'us-east-1');
  await view.load(org);
  await view.select('u1');
  assert.equal(view.state.mailbox, null, 'a disabled user has no mailbox to read');
  await view.enable('u1@acme.awsapps.com');
  assert.equal(view.state.changed, 'Mailbox enabled');
  assert.equal(view.state.userId, 'u1');
  assert.equal(view.state.mailbox.MailboxQuota, 51200);
  await view.setQuota('2048');
  assert.deepEqual(calls.find(c => c.operation === 'UpdateMailboxQuota').input, {OrganizationId: org, UserId: 'u1', MailboxQuota: 2048});
  await view.setQuota('0');
  assert.equal(calls.filter(c => c.operation === 'UpdateMailboxQuota').length, 1, 'an out-of-range quota is not sent');
  await view.disable();
  await view.remove();
  assert.equal(view.state.userId, null);
  assert.equal(view.state.changed, 'User deleted');
});

test('an invalid organization sends nothing, and dispose stops notifications', async () => {
  const notes = [];
  const {request, calls} = endpoint({ListUsers: {Users: []}});
  const view = new WorkMailUsersView(request, 'us-east-1', state => notes.push(state));
  await view.load('m-123');
  assert.equal(calls.length, 0);
  await view.createUser('bad name', 'X');
  assert.equal(calls.length, 0);
  view.dispose();
  const count = notes.length;
  await view.load(org);
  assert.equal(notes.length, count);
});
