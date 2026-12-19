import assert from 'node:assert/strict';
import test from 'node:test';
import {WorkSpacesView, allowedActions, errorMessage, formatTime, readBody, wspCall, wspList, wspOperations, wspPanel} from '../src/workspaces-native.mjs';

// A fake request whose answers the test releases one by one, in any order.
function deferred() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    init.signal?.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
    pending.push({operation, input: JSON.parse(init.body), headers: init.headers,
      answer: (body, status = 200) => resolve({ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)})});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));
const take = (pending, operation) => {
  const i = pending.findIndex(p => p.operation === operation);
  assert.ok(i >= 0, operation + ' was not sent');
  return pending.splice(i, 1)[0];
};
const ws = (WorkspaceId, State, RunningMode = 'AUTO_STOP') => ({WorkspaceId, State, WorkspaceProperties: {RunningMode}});

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'workspaces', operations: [...wspOperations, 'CreateIpGroup']};
  assert.equal(wspPanel(service), true);
  for (const operation of wspOperations) assert.equal(wspPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(wspPanel({...service, model: 'workspaces-web'}), false);
  assert.equal(wspPanel(undefined), false);
});

test('responses: empty bodies, unreadable bodies and errors', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('  '), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('{'), {unreadable: true});
  assert.equal(errorMessage(400, {message: 'denied'}), 'denied');
  assert.equal(errorMessage(500, {unreadable: true}), 'HTTP 500');
  const {request, pending} = deferred();
  const deleted = wspCall(request, 'us-east-1', 'TerminateWorkspaces', {});
  await tick();
  assert.equal(pending[0].headers['X-Amz-Target'], 'WorkspacesService.TerminateWorkspaces');
  assert.equal(pending[0].headers['X-Simulator-Region'], 'us-east-1');
  pending[0].answer('', 204);
  assert.deepEqual(await deleted, {});
  const failed = wspCall(request, 'us-east-1', 'DescribeWorkspaces', {});
  await tick();
  pending[1].answer({__type: 'AccessDeniedException', message: 'IAM evaluation: explicitDeny'}, 400);
  await assert.rejects(failed, /explicitDeny/);
  assert.equal(formatTime(1793966400.5), '2026-11-06T12:00:00.500Z');
  assert.equal(formatTime(undefined), '-');
});

test('lists follow NextToken page by page, the first page without one', async () => {
  const {request, pending} = deferred();
  const listed = wspList(request, 'us-east-1', 'bundles');
  await tick();
  assert.deepEqual(pending[0].input, {});
  pending.shift().answer({Bundles: [{BundleId: 'wsb-1'}], NextToken: 'wsp1.wsb-1'});
  await tick();
  assert.deepEqual(pending[0].input, {NextToken: 'wsp1.wsb-1'});
  pending.shift().answer({Bundles: [{BundleId: 'wsb-2'}], NextToken: 'wsp1.wsb-2'});
  await tick();
  assert.deepEqual(pending[0].input, {NextToken: 'wsp1.wsb-2'});
  pending.shift().answer({Bundles: [{BundleId: 'wsb-3'}]});
  assert.deepEqual((await listed).map(b => b.BundleId), ['wsb-1', 'wsb-2', 'wsb-3']);
  const bad = wspList(request, 'us-east-1', 'images');
  await tick();
  pending.shift().answer({});
  await assert.rejects(bad, /Unexpected DescribeWorkspaceImages/);
});

test('documented action rules', () => {
  assert.deepEqual(allowedActions(ws('ws-1', 'AVAILABLE')), ['StopWorkspaces', 'TerminateWorkspaces']);
  assert.deepEqual(allowedActions(ws('ws-1', 'STOPPED')), ['StartWorkspaces', 'TerminateWorkspaces']);
  assert.deepEqual(allowedActions(ws('ws-1', 'AVAILABLE', 'ALWAYS_ON')), ['TerminateWorkspaces']);
  assert.deepEqual(allowedActions(ws('ws-1', 'TERMINATING')), []);
  assert.deepEqual(allowedActions(ws('ws-1', 'SUSPENDED')), []);
  assert.deepEqual(allowedActions(undefined), []);
});

test('each list keeps its own error, and a reload drops the older answer that arrives last', async () => {
  const {request, pending} = deferred();
  const view = new WorkSpacesView(request, 'us-east-1');
  const all = view.loadAll();
  await tick();
  take(pending, 'DescribeWorkspaceDirectories').answer({__type: 'AccessDeniedException', message: 'directories denied'}, 400);
  take(pending, 'DescribeWorkspaceBundles').answer({Bundles: []});
  take(pending, 'DescribeWorkspaceImages').answer({Images: [{ImageId: 'wsi-1'}]});
  const first = take(pending, 'DescribeWorkspaces');
  const reload = view.load('workspaces');
  await tick();
  take(pending, 'DescribeWorkspaces').answer({Workspaces: [ws('ws-new', 'AVAILABLE')]});
  await reload;
  first.answer({Workspaces: [ws('ws-old', 'AVAILABLE')]});
  await all;
  assert.deepEqual(view.state.workspaces.map(w => w.WorkspaceId), ['ws-new']);
  assert.equal(view.state.directoriesError, 'directories denied');
  assert.equal(view.state.workspacesError, null);
  assert.equal(view.state.images.length, 1);
  // A later success elsewhere does not hide the earlier failure.
  const bundles = view.load('bundles');
  await tick();
  take(pending, 'DescribeWorkspaceBundles').answer({Bundles: [{BundleId: 'wsb-1'}]});
  await bundles;
  assert.equal(view.state.directoriesError, 'directories denied');
});

test('an action is sent for the WorkSpace selected when it started, and selection waits for it', async () => {
  const {request, pending} = deferred();
  const view = new WorkSpacesView(request, 'us-east-1');
  assert.equal(view.select('ws-a'), true);
  const acting = view.act('StopWorkspaces');
  await tick();
  assert.equal(view.select('ws-b'), false);
  assert.equal(view.state.selected, 'ws-a');
  const stop = take(pending, 'StopWorkspaces');
  assert.deepEqual(stop.input, {StopWorkspaceRequests: [{WorkspaceId: 'ws-a'}]});
  stop.answer({FailedRequests: [{WorkspaceId: 'ws-a', ErrorCode: 'InvalidResourceStateException', ErrorMessage: 'The WorkSpace ws-a is PENDING.'}]});
  await tick();
  take(pending, 'DescribeWorkspaces').answer({Workspaces: [ws('ws-a', 'PENDING')]});
  await acting;
  assert.match(view.state.actionError, /InvalidResourceStateException/);
  assert.equal(view.state.acting, false);
  assert.equal(view.select('ws-b'), true);
  const start = view.act('StartWorkspaces');
  await tick();
  take(pending, 'StartWorkspaces').answer({FailedRequests: []});
  await tick();
  take(pending, 'DescribeWorkspaces').answer({Workspaces: []});
  await start;
  assert.equal(view.state.actionDone, 'StartWorkspaces ws-b');
  assert.equal(view.state.actionError, null);
  const denied = view.act('TerminateWorkspaces');
  await tick();
  take(pending, 'TerminateWorkspaces').answer({__type: 'AccessDeniedException', message: 'denied'}, 400);
  await tick();
  take(pending, 'DescribeWorkspaces').answer({Workspaces: []});
  await denied;
  assert.equal(view.state.actionError, 'denied');
  await view.act('RebootWorkspaces');
  assert.equal(pending.length, 0);
});

test('nothing is reported after dispose', async () => {
  const {request, pending} = deferred();
  const states = [];
  const view = new WorkSpacesView(request, 'us-east-1', state => states.push(state));
  view.select('ws-a');
  const acting = view.act('TerminateWorkspaces');
  await tick();
  view.dispose();
  const count = states.length;
  take(pending, 'TerminateWorkspaces').answer({FailedRequests: []});
  await acting;
  assert.equal(states.length, count);
  assert.equal(pending.length, 0);
});
