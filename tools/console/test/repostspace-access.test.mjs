import assert from 'node:assert/strict';
import test from 'node:test';
import {accessCall, accessRoute, accessView, accessorProblem, accessorMax, rePostTarget} from '../src/repostspace-access.mjs';

const service = {model: 'repostspace', operations: ['GetSpace', 'BatchAddRole', 'BatchRemoveRole', 'RegisterAdmin', 'DeregisterAdmin',
  'GetChannel', 'BatchAddChannelRoleToAccessors', 'BatchRemoveChannelRoleFromAccessors']};
const space = rePostTarget(service, {kind: 'space'}, {spaceId: 's/1'});
const channel = rePostTarget(service, {kind: 'channel'}, {spaceId: 's/1', channelId: 'c'});

test('accessor identifiers follow the simulator bound', () => {
  assert.equal(accessorProblem('user-1'), '');
  assert.equal(accessorProblem(''), 'empty');
  assert.equal(accessorProblem('a b'), 'space');
  assert.equal(accessorProblem('a\u0000b'), 'space');
  assert.equal(accessorProblem('..'), 'dots');
  assert.equal(accessorProblem('x'.repeat(accessorMax)), '');
  assert.equal(accessorProblem('x'.repeat(accessorMax + 1)), 'long');
});

test('a panel needs the identifiers and every operation of its own record', () => {
  assert.deepEqual(space.ids, {spaceId: 's/1'});
  assert.deepEqual(channel.ids, {spaceId: 's/1', channelId: 'c'});
  assert.equal(rePostTarget(service, {kind: 'channel'}, {spaceId: 's'}), null);
  assert.equal(rePostTarget(service, {kind: 'channel'}, null), null);
  assert.equal(rePostTarget(service, {kind: 'constructor'}, {spaceId: 's'}), null);
  assert.equal(rePostTarget({...service, operations: ['GetChannel']}, {kind: 'channel'}, {spaceId: 's', channelId: 'c'}), null);
  assert.equal(rePostTarget({...service, model: 'kendra'}, {kind: 'space'}, {spaceId: 's'}), null);
});

test('each access operation uses the modeled REST route of its record', () => {
  assert.deepEqual(accessRoute('RegisterAdmin', space, {adminId: 'a b'}), {method: 'POST', path: '/spaces/s%2F1/admins/a%20b'});
  assert.deepEqual(accessRoute('DeregisterAdmin', space, {adminId: 'a'}), {method: 'DELETE', path: '/spaces/s%2F1/admins/a'});
  assert.deepEqual(accessRoute('BatchAddRole', space, {accessorIds: ['u'], role: 'EXPERT'}), {method: 'POST', path: '/spaces/s%2F1/roles', body: {accessorIds: ['u'], role: 'EXPERT'}});
  assert.equal(accessRoute('BatchRemoveRole', space, {accessorIds: ['u'], role: 'EXPERT'}).method, 'PATCH');
  assert.deepEqual(accessRoute('GetChannel', channel, {}), {method: 'GET', path: '/spaces/s%2F1/channels/c'});
  assert.deepEqual(accessRoute('BatchAddChannelRoleToAccessors', channel, {accessorIds: ['u'], role: 'ASKER'}),
    {method: 'POST', path: '/spaces/s%2F1/channels/c/roles', body: {accessorIds: ['u'], channelRole: 'ASKER'}});
  assert.equal(accessRoute('BatchRemoveChannelRoleFromAccessors', channel, {accessorIds: ['u'], role: 'ASKER'}).method, 'PATCH');
  // An operation of the other record is refused, so a space role never reaches a channel.
  for (const [operation, target] of [['SendInvites', space], ['BatchAddRole', channel], ['RegisterAdmin', channel], ['GetChannel', space]])
    assert.throws(() => accessRoute(operation, target, {accessorIds: ['u'], role: 'EXPERT', adminId: 'a'}), /Unknown/);
});

test('a view lists administrators and sorted roles and rejects other responses', () => {
  const view = accessView({spaceId: 's/1', userAdmins: ['a'], roles: {u2: ['MODERATOR', 'EXPERT'], u1: ['ADMINISTRATOR']}}, space);
  assert.deepEqual(view, {admins: ['a'], rows: [{accessorId: 'u1', roles: ['ADMINISTRATOR']}, {accessorId: 'u2', roles: ['EXPERT', 'MODERATOR']}]});
  assert.deepEqual(accessView({spaceId: 's/1'}, space), {admins: [], rows: []});
  assert.throws(() => accessView({spaceId: 'other'}, space), /Invalid/);
  assert.throws(() => accessView({spaceId: 's/1', roles: {u: ['ASKER']}}, space), /Invalid role/);
  assert.throws(() => accessView({spaceId: 's/1', userAdmins: [1]}, space), /Invalid administrator/);
  const held = {spaceId: 's/1', channelId: 'c', channelRoles: {u: ['MODERATOR', 'ASKER']}};
  assert.deepEqual(accessView(held, channel), {admins: [], rows: [{accessorId: 'u', roles: ['ASKER', 'MODERATOR']}]});
  assert.throws(() => accessView({...held, channelId: 'd'}, channel), /Invalid/);
  assert.throws(() => accessView({...held, channelRoles: {u: ['ADMINISTRATOR']}}, channel), /Invalid role/);
});

const reply = (status, body) => async () => ({ok: status < 300, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('a changed response must match what was requested', async () => {
  const input = {accessorIds: ['u'], role: 'EXPERT'};
  for (const target of [space, channel]) {
    await accessCall(reply(200, {addedAccessorIds: ['u'], errors: []}), 'us-east-1', target.grant, target, input);
    await assert.rejects(accessCall(reply(200, {addedAccessorIds: [], errors: []}), 'us-east-1', target.grant, target, input), /different update/);
    await assert.rejects(accessCall(reply(200, {removedAccessorIds: ['u'], errors: [{}]}), 'us-east-1', target.revoke, target, input), /different update/);
    await assert.rejects(accessCall(reply(403, {message: 'denied'}), 'us-east-1', target.grant, target, input), /denied/);
  }
  await assert.rejects(accessCall(reply(404, {message: 'gone'}), 'us-east-1', 'RegisterAdmin', space, {adminId: 'a'}), /gone/);
  let sent;
  await accessCall((path, options) => { sent = options.headers; return reply(200)(); }, 'us-east-1', 'DeregisterAdmin', space, {adminId: 'a'});
  // An unsigned request without the service name reaches Amazon S3.
  assert.equal(sent['X-Simulator-Service'], 'repostspace');
});
