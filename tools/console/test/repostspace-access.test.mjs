import assert from 'node:assert/strict';
import test from 'node:test';
import {accessCall, accessRoute, accessView, accessorProblem, accessorMax} from '../src/repostspace-access.mjs';

test('accessor identifiers follow the simulator bound', () => {
  assert.equal(accessorProblem('user-1'), '');
  assert.equal(accessorProblem(''), 'empty');
  assert.equal(accessorProblem('a b'), 'space');
  assert.equal(accessorProblem('a\u0000b'), 'space');
  assert.equal(accessorProblem('x'.repeat(accessorMax)), '');
  assert.equal(accessorProblem('x'.repeat(accessorMax + 1)), 'long');
});

test('each access operation uses its modeled REST route', () => {
  assert.deepEqual(accessRoute('RegisterAdmin', 's/1', {adminId: 'a b'}), {method: 'POST', path: '/spaces/s%2F1/admins/a%20b'});
  assert.deepEqual(accessRoute('DeregisterAdmin', 's', {adminId: 'a'}), {method: 'DELETE', path: '/spaces/s/admins/a'});
  assert.deepEqual(accessRoute('BatchAddRole', 's', {accessorIds: ['u'], role: 'EXPERT'}), {method: 'POST', path: '/spaces/s/roles', body: {accessorIds: ['u'], role: 'EXPERT'}});
  assert.equal(accessRoute('BatchRemoveRole', 's', {accessorIds: ['u'], role: 'EXPERT'}).method, 'PATCH');
  assert.throws(() => accessRoute('SendInvites', 's', {}), /Unknown/);
});

test('a space view lists administrators and sorted roles and rejects other responses', () => {
  const view = accessView({spaceId: 's', userAdmins: ['a'], roles: {u2: ['MODERATOR', 'EXPERT'], u1: ['ADMINISTRATOR']}}, 's');
  assert.deepEqual(view, {admins: ['a'], rows: [{accessorId: 'u1', roles: ['ADMINISTRATOR']}, {accessorId: 'u2', roles: ['EXPERT', 'MODERATOR']}]});
  assert.deepEqual(accessView({spaceId: 's'}, 's'), {admins: [], rows: []});
  assert.throws(() => accessView({spaceId: 'other'}, 's'), /Invalid/);
  assert.throws(() => accessView({spaceId: 's', roles: {u: ['OWNER']}}, 's'), /Invalid role/);
  assert.throws(() => accessView({spaceId: 's', userAdmins: [1]}, 's'), /Invalid administrator/);
});

const reply = (status, body) => async () => ({ok: status < 300, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('a changed response must match what was requested', async () => {
  const input = {accessorIds: ['u'], role: 'EXPERT'};
  await accessCall(reply(200, {addedAccessorIds: ['u'], errors: []}), 'us-east-1', 'BatchAddRole', 's', input);
  await assert.rejects(accessCall(reply(200, {addedAccessorIds: [], errors: []}), 'us-east-1', 'BatchAddRole', 's', input), /different update/);
  await assert.rejects(accessCall(reply(200, {removedAccessorIds: ['u'], errors: [{}]}), 'us-east-1', 'BatchRemoveRole', 's', input), /different update/);
  await assert.rejects(accessCall(reply(404, {message: 'gone'}), 'us-east-1', 'RegisterAdmin', 's', {adminId: 'a'}), /gone/);
  await accessCall(reply(200), 'us-east-1', 'DeregisterAdmin', 's', {adminId: 'a'});
});
