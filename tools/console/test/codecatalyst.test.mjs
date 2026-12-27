import assert from 'node:assert/strict';
import test from 'node:test';
import {codeCatalystAdvertised, codeCatalystClient, codeCatalystOperations, validDescription, validProjectName}
  from '../src/codecatalyst.mjs';

const space = {name:'lab', displayName:'Lab', regionName:'us-west-2'};
const project = {spaceName:space.name, name:'my-app', displayName:'My App', description:'App'};
const flow = {id:'11111111-0000-0000-0000-000000000001', name:'Check', definition:{path:'.codecatalyst/workflows/check.yml'},
  createdTime:'2026-06-01T00:00:00Z', lastUpdatedTime:'2026-06-01T00:00:00Z', runMode:'QUEUED', status:'ACTIVE',
  sourceRepositoryName:'app', sourceBranchName:'main'};
const signal = new AbortController().signal;
const spaces = '/v1/spaces', projects = spaces + '/lab/projects', app = projects + '/my-app', flows = app + '/workflows';

test('the console requires its whole operation set and validates editable fields', () => {
  const caps = operations => ({services:{codecatalyst:{console:true, operations}}});
  assert.equal(codeCatalystAdvertised(caps(codeCatalystOperations)), true);
  assert.equal(codeCatalystAdvertised({...caps(codeCatalystOperations), consoleScope:{}}), false);
  for (const op of codeCatalystOperations) assert.equal(codeCatalystAdvertised(caps(codeCatalystOperations.filter(x => x !== op))), false);
  for (const value of ['My App', 'A_b.c-d', 'a'.repeat(63)]) assert.ok(validProjectName(value));
  for (const value of ['aa', 'a'.repeat(64), 'a--b', 'trailing ', 'a/b']) assert.ok(!validProjectName(value));
  for (const value of ['', 'App / 2+3=5', 'a'.repeat(200)]) assert.ok(validDescription(value));
  for (const value of ['_abc', 'a'.repeat(201), 'a\nb']) assert.ok(!validDescription(value));
});

test('page through spaces and projects in JSON and workflows in the query string, then require scoped details', async () => {
  const page = (row, nextToken) => ({items:[row], nextToken});
  const detail = {...flow, spaceName:space.name, projectName:project.name};
  const replies = [page(space, 'space2'), page({...space, name:'dev'}), space, page(project, 'proj2'),
    page({...project, name:'api'}), project, page(flow, 'wf+/='), page({...flow, id:flow.id.slice(0, -1) + '2'}), detail];
  const calls = [];
  const client = codeCatalystClient(async (path, options) => {
    const {signal:sent, method, body, headers, mode, redirect} = options;
    assert.deepEqual([sent, mode, redirect], [signal, 'same-origin', 'error']);
    assert.deepEqual(headers, {'X-Simulator-Service':'codecatalyst', ...(body && {'Content-Type':'application/json'})});
    calls.push([method, path, body && JSON.parse(body)]);
    return Response.json(replies.shift());
  });
  assert.equal((await client.spaces(signal)).length, 2);
  assert.deepEqual(await client.getSpace('lab', signal), space);
  const api = client.projects('lab');
  assert.equal((await api.list(signal)).length, 2);
  assert.deepEqual(await api.get('my-app', signal), project);
  assert.equal((await api.workflows('my-app', signal)).length, 2);
  assert.deepEqual(await api.workflow('my-app', flow.id, signal), detail);
  assert.deepEqual(calls, [
    ['POST', spaces, {}], ['POST', spaces, {nextToken:'space2'}], ['GET', spaces + '/lab', undefined],
    ['POST', projects, {maxResults:100}], ['POST', projects, {maxResults:100, nextToken:'proj2'}], ['GET', app, undefined],
    ['POST', flows + '?maxResults=100', {}], ['POST', flows + '?maxResults=100&nextToken=wf%2B%2F%3D', {}],
    ['GET', flows + '/' + flow.id, undefined],
  ]);
});

test('send only editable fields and refuse stale or uncertain project acknowledgments', async () => {
  const calls = [];
  const replies = [project, {...project, description:''}, project, {...project, spaceName:'other'}, project];
  const api = codeCatalystClient(async (path, {method, body}) => {
    calls.push([method, path, body && JSON.parse(body)]);
    return Response.json(replies.shift(), {status:method === 'PUT' ? 201 : 200});
  }).projects('lab');
  await api.create('My App', 'App', signal);
  await api.update('my-app', '', signal);
  await api.remove('my-app', signal);
  assert.deepEqual(calls, [
    ['PUT', projects, {displayName:'My App', description:'App'}],
    ['PATCH', app, {description:''}], ['DELETE', app, undefined],
  ]);
  await assert.rejects(api.remove('my-app', signal), /Invalid CodeCatalyst/);
  await assert.rejects(api.update('my-app', 'changed', signal), /Invalid CodeCatalyst/);
  await assert.rejects(api.remove('../other', signal), /Invalid CodeCatalyst/);
  assert.equal(calls.length, 5);
});

test('discard incomplete, denied, mismatched or canceled reads', async () => {
  const client = data => codeCatalystClient(async () => Response.json(data));
  await assert.rejects(client({items:[space], nextToken:'same'}).spaces(signal), /Invalid CodeCatalyst/);
  await assert.rejects(client({items:[], nextToken:'next'}).spaces(signal), /Invalid CodeCatalyst/);
  await assert.rejects(client({...flow, spaceName:'lab', projectName:'other'}).projects('lab').workflow('my-app', flow.id, signal),
    /Invalid CodeCatalyst/);
  const denied = codeCatalystClient(async () => new Response('private', {status:403}));
  await assert.rejects(denied.spaces(signal), error => error.status === 403 && !error.message.includes('private'));
  const controller = new AbortController();
  const canceled = codeCatalystClient(async () => {
    controller.abort();
    return Response.json({items:[space]});
  });
  await assert.rejects(canceled.spaces(controller.signal), {name:'AbortError'});
});
