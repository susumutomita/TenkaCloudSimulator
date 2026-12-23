import test from 'node:test';
import assert from 'node:assert/strict';
import {environmentRows, listEnvironments, maxPages, nextToken, readAnswer, thinClientOperations, thinClientService} from '../src/thinclient-environments.mjs';

const arn = (id, region = 'us-east-1') => `arn:aws:thinclient:${region}:000000000000:environment/${id}`;
const env = (id, extra = {}) => ({id, arn: arn(id), activationCode: 'ab12cd34', createdAt: 1793966400.5, ...extra});
const answer = (status, text) => ({ok: status < 400, status, text: async () => text});

test('the panel needs every operation it calls', () => {
  assert.equal(thinClientService({model: 'workspaces-thin-client', operations: thinClientOperations}), true);
  assert.equal(thinClientService({model: 'workspaces-thin-client', operations: ['ListEnvironments']}), false);
  assert.equal(thinClientService({model: 'workspaces', operations: thinClientOperations}), false);
  assert.equal(thinClientService(null), false);
});

test('rows show the activation code and epoch-second creation time, ordered by name and ID', () => {
  const rows = environmentRows({environments: [env('bbbbbbbbb', {name: 'b'}), env('aaaaaaaa2', {name: 'a', desktopType: 'workspaces', softwareSetUpdateMode: 'USE_LATEST'}),
    env('aaaaaaaa1', {name: 'a'})]}, 'us-east-1');
  assert.deepEqual(rows.map(r => r.id), ['aaaaaaaa1', 'aaaaaaaa2', 'bbbbbbbbb']);
  assert.equal(rows[1].code, 'ab12cd34');
  assert.equal(rows[1].desktopType, 'workspaces');
  assert.equal(rows[1].updateMode, 'USE_LATEST');
  assert.equal(rows[0].created, '2026-11-06T12:00:00.500Z');
  assert.deepEqual(environmentRows({environments: []}, 'us-east-1'), []);
});

test('an environment stored before activation codes were issued shows none', () => {
  const [row] = environmentRows({environments: [{id: 'aaaaaaaa1', arn: arn('aaaaaaaa1')}]}, 'us-east-1');
  assert.equal(row.code, '');
  assert.equal(row.name, '');
  assert.equal(row.created, '');
});

test('another Region, a mismatched ID, a malformed ARN or code, or no list is refused', () => {
  assert.throws(() => environmentRows({environments: [env('aaaaaaaa1')]}, 'us-west-2'), /another Region/);
  assert.throws(() => environmentRows({environments: [{...env('aaaaaaaa1'), id: 'aaaaaaaa9'}]}, 'us-east-1'), /another Region/);
  assert.throws(() => environmentRows({environments: [{...env('aaaaaaaa1'), arn: 'nope'}]}, 'us-east-1'), /another Region/);
  assert.throws(() => environmentRows({environments: [env('aaaaaaaa1', {activationCode: '12abcdef'})]}, 'us-east-1'), /activation code/);
  assert.throws(() => environmentRows({}, 'us-east-1'), /Invalid/);
});

test('an answer without a body is empty, and an error is shown as reported', async () => {
  assert.deepEqual(await readAnswer(answer(204, '')), {});
  assert.deepEqual(await readAnswer(answer(200, '  ')), {});
  assert.deepEqual(await readAnswer(answer(200, '{"a":1}')), {a: 1});
  await assert.rejects(readAnswer(answer(404, '{"message":"The environment aaaaaaaa1 does not exist."}')), /does not exist/);
  await assert.rejects(readAnswer(answer(500, '')), /HTTP 500/);
  await assert.rejects(readAnswer(answer(200, '[1]')), /unreadable/);
  await assert.rejects(readAnswer(answer(200, 'not json')), /unreadable/);
});

test('each page token is followed once', () => {
  const seen = new Set();
  assert.equal(nextToken({}, seen), '');
  assert.equal(nextToken({nextToken: null}, seen), '');
  assert.equal(nextToken({nextToken: 'a'}, seen), 'a');
  assert.throws(() => nextToken({nextToken: 'a'}, seen), /Invalid/);
  assert.throws(() => nextToken({nextToken: ''}, seen), /Invalid/);
  assert.throws(() => nextToken({nextToken: 5}, seen), /Invalid/);
});

test('the first page has no token and each later page sends the token of the page before', async () => {
  const pages = {
    '/environments?maxResults=50': {environments: [env('ccccccccc', {name: 'c'})], nextToken: 'p2'},
    '/environments?maxResults=50&nextToken=p2': {environments: [env('aaaaaaaa1', {name: 'a'})], nextToken: 'p+3'},
    '/environments?maxResults=50&nextToken=p%2B3': {environments: [env('bbbbbbbbb', {name: 'b'})]},
  };
  const asked = [];
  const rows = await listEnvironments(async path => {asked.push(path); return pages[path];}, 'us-east-1');
  assert.deepEqual(asked, Object.keys(pages));
  assert.deepEqual(rows.map(r => r.name), ['a', 'b', 'c']);
});

test('a repeated token or more pages than a Region can hold fails instead of showing a partial list', async () => {
  await assert.rejects(listEnvironments(async () => ({environments: [], nextToken: 'same'}), 'us-east-1'), /Invalid Thin Client page token/);
  let n = 0;
  await assert.rejects(listEnvironments(async () => ({environments: [], nextToken: 't' + n++}), 'us-east-1'), /more pages/);
  assert.equal(n, maxPages);
});
