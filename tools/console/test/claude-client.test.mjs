import assert from 'node:assert/strict';
import test from 'node:test';
import {serviceAvailable, serviceFromHash} from '../src/console-navigation.mjs';
import {claudeAdvertised, claudeClient, claudeOperations} from '../src/claude-client.mjs';

const service = 'aws-external-anthropic';
const path = '/v1/organizations/workspaces';
const region = 'ap-northeast-1';
const signal = new AbortController().signal;
const workspace = {type: 'workspace', id: 'wrkspc_red', name: 'Red', tags: {Team: 'red'}, display_color: '#112233',
  created_at: '2026-10-31T00:00:00Z', archived_at: null};
const archived = {...workspace, archived_at: '2026-11-01T00:00:00Z'};
const model = {type: 'model', id: 'claude-local', display_name: 'Local model'};
const page = (data, has_more = false) => ({data, has_more, first_id: data[0]?.id ?? null, last_id: data.at(-1)?.id ?? null});

test('Claude workspace controls need all native operations in an ordinary console', () => {
  const capabilities = {services: {[service]: {console: true, operations: claudeOperations}}};
  assert.equal(serviceFromHash('#/claude-platform'), 'claude-platform');
  assert.equal(serviceAvailable('claude-platform', capabilities), true);
  assert.equal(serviceAvailable('claude-platform', {...capabilities, consoleScope: {}}), false);
  assert.equal(claudeAdvertised(capabilities), true);
  assert.equal(claudeAdvertised({...capabilities, consoleScope: {instanceId: 'i-123'}}), false);
  for (const scope of [undefined, {}, {console: false, operations: claudeOperations},
    ...claudeOperations.map(missing => ({console: true, operations: claudeOperations.filter(op => op !== missing)}))]) {
    assert.equal(serviceAvailable('claude-platform', {services: {[service]: scope}}), false);
  }
});

test('workspace calls keep the Region and cursor, only model calls select a workspace via a header', async () => {
  const input = {name: 'Red', tags: {Team: 'red'}};
  const changes = {name: 'Blue', tags: {Team: null}};
  const updated = {...workspace, name: 'Blue', tags: {}};
  const replies = [workspace, page([workspace], true), page([]), workspace, updated, page([model]), archived];
  const calls = [];
  const api = claudeClient(async (url, options) => {
    calls.push([options.method, url, options.headers, options.body && JSON.parse(options.body), options.signal, options.redirect]);
    return Response.json(replies.shift());
  }, region);
  assert.deepEqual(await api.create(input, signal), workspace);
  assert.deepEqual(await api.list({}, signal), {rows: [workspace], next: workspace.id});
  assert.deepEqual(await api.list({after: workspace.id, archived: true, includeDefault: true}, signal), {rows: [], next: ''});
  assert.deepEqual(await api.retrieve(workspace.id, signal), workspace);
  assert.deepEqual(await api.update(workspace.id, changes, signal), updated);
  assert.deepEqual(await api.models(workspace.id, signal), [model]);
  assert.deepEqual(await api.archive(workspace.id, signal), archived);
  const headers = {'X-Simulator-Service': service, 'X-Simulator-Region': region, 'Anthropic-Version': '2026-10-21'};
  const json = {...headers, 'Content-Type': 'application/json'};
  assert.deepEqual(calls, [
    ['POST', path, json, input, signal, 'error'],
    ['GET', path + '?limit=10', headers, undefined, signal, 'error'],
    ['GET', path + '?limit=10&after_id=wrkspc_red&include_archived=true&include_default=true', headers, undefined, signal, 'error'],
    ['GET', path + '/wrkspc_red', headers, undefined, signal, 'error'],
    ['POST', path + '/wrkspc_red', json, changes, signal, 'error'],
    ['GET', '/v1/models?limit=32', {...headers, 'Anthropic-Workspace-Id': workspace.id}, undefined, signal, 'error'],
    ['POST', path + '/wrkspc_red/archive', headers, undefined, signal, 'error'],
  ]);
});

test('refuse invalid IDs locally and reject mismatched acknowledgements, broken cursors and truncated model lists', async () => {
  const api = data => claudeClient(async () => Response.json(data), region);
  for (const id of ['wrkspc_a/b', 'wrkspc_a?include_archived=true', undefined]) {
    await assert.rejects(api(workspace).retrieve(id, signal), /Invalid workspace ID/);
    await assert.rejects(api(page([])).models(id, signal), /Invalid workspace ID/);
  }
  await assert.rejects(api(workspace).retrieve('wrkspc_other', signal), /Invalid Claude/);
  await assert.rejects(api(workspace).update(workspace.id, {name: 'Blue'}, signal), /Invalid Claude/);
  await assert.rejects(api(workspace).update(workspace.id, {tags: {Team: null}}, signal), /Invalid Claude/);
  await assert.rejects(api(workspace).archive(workspace.id, signal), /Invalid Claude/);
  for (const data of [page([], true), page([workspace, workspace]), page([archived]), {...page([workspace]), last_id: 'wrkspc_other'}]) {
    await assert.rejects(api(data).list({}, signal), /Invalid Claude/);
  }
  await assert.rejects(api(page([workspace])).list({after: workspace.id}, signal), /Invalid Claude/);
  await assert.rejects(api(page([model], true)).models(workspace.id, signal), /Invalid Claude/);
  assert.deepEqual(await api(page([])).models(workspace.id, signal), []);
});

test('separate HTTP refusal from uncertain completion, hide response bodies and discard canceled results', async () => {
  const failure = (status, rejected) => error => error.status === status && error.rejected === rejected
    && !error.message.includes('private');
  const denied = claudeClient(async () => { throw Object.assign(Error('private'), {status: 403}); }, region);
  await assert.rejects(denied.list({}, signal), failure(403, true));
  const broken = claudeClient(async () => new Response('private', {status: 503}), region);
  await assert.rejects(broken.archive(workspace.id, signal), failure(503, false));
  const unreadable = claudeClient(async () => new Response('private'), region);
  await assert.rejects(unreadable.list({}, signal), /Invalid Claude/);
  const unavailable = claudeClient(async () => { throw Error('private'); }, region);
  await assert.rejects(unavailable.list({}, signal), failure(0, false));
  const aborted = new AbortController();
  let calls = 0;
  const interrupted = claudeClient(async () => {
    calls++;
    aborted.abort();
    return Response.json(workspace);
  }, region);
  await assert.rejects(interrupted.retrieve(workspace.id, aborted.signal), {name: 'AbortError'});
  await assert.rejects(interrupted.retrieve(workspace.id, aborted.signal), {name: 'AbortError'});
  assert.equal(calls, 1);
});
