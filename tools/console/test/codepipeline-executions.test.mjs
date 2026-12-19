import test from 'node:test';
import assert from 'node:assert/strict';
import {call, createView, executionRows, executionsAvailable, formatTime, parseBody, stageRows} from '../src/codepipeline-executions.mjs';

const T0 = Date.UTC(2026, 10, 6, 12, 0, 0) / 1000;
const ID = n => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const service = {model: 'codepipeline', operations: ['StartPipelineExecution', 'StopPipelineExecution', 'GetPipelineState', 'ListPipelineExecutions', 'PutApprovalResult']};
const reply = (status, body) => ({ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

// A request double whose answers the test releases one by one, in any order.
function deferred() {
  const calls = [];
  const request = (path, options) => new Promise((resolve, reject) => {
    const entry = {operation: options.headers['X-Amz-Target'].split('.')[1], input: JSON.parse(options.body), options,
      resolve: (status, body) => resolve(reply(status, body)), reject};
    options.signal.addEventListener('abort', () => { entry.aborted = true; });
    calls.push(entry);
  });
  return {calls, request, last: operation => calls.filter(c => c.operation === operation).at(-1)};
}
const settle = () => new Promise(resolve => setTimeout(resolve, 0));
const summaries = (...ids) => ({pipelineExecutionSummaries: ids.map(n => ({pipelineExecutionId: ID(n), status: 'Succeeded', startTime: T0 + 0.25}))});

test('the panel is offered only for a pipeline row of a service that binds every operation it calls', () => {
  assert.equal(executionsAvailable(service, {kind: 'pipeline'}, {name: 'release'}), 'release');
  assert.equal(executionsAvailable({...service, operations: service.operations.slice(1)}, {kind: 'pipeline'}, {name: 'release'}), null);
  assert.equal(executionsAvailable({...service, model: 'codebuild'}, {kind: 'pipeline'}, {name: 'release'}), null);
  assert.equal(executionsAvailable(service, {kind: 'webhook'}, {name: 'release'}), null);
  for (const name of [undefined, '', 'has space', 'x'.repeat(101)]) assert.equal(executionsAvailable(service, {kind: 'pipeline'}, {name}), null);
});

test('a call sends the JSON 1.1 target and Region, reads an empty 204 body and reports the service message', async () => {
  const seen = [];
  const request = async (path, options) => { seen.push([path, options]); return reply(204); };
  assert.deepEqual(await call(request, 'ap-northeast-1', 'StopPipelineExecution', {pipelineName: 'p'}), {});
  const [path, options] = seen[0];
  assert.equal(path, '/');
  assert.equal(options.method, 'POST');
  assert.equal(options.redirect, 'error');
  assert.deepEqual(options.headers, {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Region': 'ap-northeast-1', 'X-Amz-Target': 'CodePipeline_20150709.StopPipelineExecution'});
  assert.equal(options.body, '{"pipelineName":"p"}');
  await assert.rejects(call(async () => reply(400, {__type: 'ValidationException', message: 'cannot run'}), 'us-east-1', 'StartPipelineExecution', {}), /cannot run/);
  await assert.rejects(call(async () => reply(403, {__type: 'AccessDeniedException'}), 'us-east-1', 'StartPipelineExecution', {}), /AccessDeniedException/);
  await assert.rejects(call(async () => reply(500), 'us-east-1', 'StartPipelineExecution', {}), /HTTP 500/);
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined), parseBody('{"a":1}')], [{}, {}, {}, {a: 1}]);
  assert.throws(() => parseBody('[]'));
  assert.throws(() => parseBody('{'));
});

test('timestamps are epoch seconds with milliseconds', () => {
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12, 0, 0, 250) / 1000), '2026-11-06T12:00:00.250Z');
  assert.deepEqual([formatTime('2026'), formatTime(undefined), formatTime(NaN)], ['', '', '']);
});

test('execution rows keep only well-formed executions and show revisions and the stop reason', () => {
  const rows = executionRows({pipelineExecutionSummaries: [
    {pipelineExecutionId: ID(1), status: 'Stopped', startTime: T0, lastUpdateTime: T0 + 60, sourceRevisions: [{actionName: 'Fetch', revisionId: 'v1'}, {actionName: 'Other'}], stopTrigger: {reason: 'bug fix'}},
    {pipelineExecutionId: 'not-an-id', status: 'Succeeded'}, null]});
  assert.deepEqual(rows, [{id: ID(1), status: 'Stopped', started: '2026-11-06T12:00:00.000Z', updated: '2026-11-06T12:01:00.000Z', revisions: 'v1', stopReason: 'bug fix'}]);
  assert.deepEqual(executionRows({}), []);
});

test('stage rows carry the latest and inbound executions, open approval tokens and action errors', () => {
  const stages = stageRows({stageStates: [
    {stageName: 'Source', latestExecution: {pipelineExecutionId: ID(1), status: 'Failed'}, actionStates: [
      {actionName: 'Fetch', latestExecution: {status: 'Failed', lastStatusChange: T0 + 0.5, errorDetails: {code: 'PermissionError', message: 'denied'}}}]},
    {stageName: 'Gate', inboundExecution: {pipelineExecutionId: ID(3), status: 'InProgress'}, latestExecution: {pipelineExecutionId: ID(2), status: 'InProgress'}, actionStates: [
      {actionName: 'Review', latestExecution: {status: 'InProgress', token: ID(9)}},
      {actionName: 'Done', latestExecution: {status: 'Succeeded', token: ID(8), summary: 'ok'}},
      {actionName: 'Never'}]},
    {stageName: 'Queue', inboundExecutions: [{pipelineExecutionId: ID(4)}, {pipelineExecutionId: 'bad'}, {pipelineExecutionId: ID(5)}], actionStates: []}]});
  assert.deepEqual(stages[0], {name: 'Source', status: 'Failed', execution: ID(1), inbound: [], actions: [
    {name: 'Fetch', status: 'Failed', summary: '', changed: '2026-11-06T12:00:00.500Z', token: '', error: 'PermissionError: denied'}]});
  assert.deepEqual(stages[1].inbound, [ID(3)]);
  assert.deepEqual(stages[1].actions.map(a => [a.name, a.status, a.token, a.summary]),
    [['Review', 'InProgress', ID(9), ''], ['Done', 'Succeeded', '', 'ok'], ['Never', '', '', '']]);
  assert.deepEqual(stages[2].inbound, [ID(4), ID(5)]);
  assert.deepEqual(stageRows({}), []);
});

test('the first page is tokenless, Next twice sends each returned token and Previous reuses the stored one', async () => {
  const d = deferred();
  let view;
  const controller = createView({request: d.request, region: 'us-east-1', name: 'release', onChange: v => { view = v; }, pageSize: 2});
  const run = async (step, body) => { const pending = step(); await settle(); d.last('ListPipelineExecutions').resolve(200, body); await pending; };
  await run(() => controller.refreshExecutions(), {...summaries(6, 5), nextToken: 't1'});
  assert.deepEqual(d.last('ListPipelineExecutions').input, {pipelineName: 'release', maxResults: 2});
  assert.deepEqual([view.executions.page, view.executions.hasNext, view.executions.rows.map(r => r.id)], [0, true, [ID(6), ID(5)]]);
  await run(() => controller.next(), {...summaries(4, 3), nextToken: 't2'});
  assert.deepEqual(d.last('ListPipelineExecutions').input, {pipelineName: 'release', maxResults: 2, nextToken: 't1'});
  await run(() => controller.next(), summaries(2));
  assert.deepEqual(d.last('ListPipelineExecutions').input, {pipelineName: 'release', maxResults: 2, nextToken: 't2'});
  assert.deepEqual([view.executions.page, view.executions.hasNext, view.executions.rows.map(r => r.id)], [2, false, [ID(2)]]);
  const before = d.calls.length;
  await controller.next();
  assert.equal(d.calls.length, before, 'Next on the last page sends nothing');
  await run(() => controller.previous(), {...summaries(4, 3), nextToken: 't2b'});
  assert.deepEqual(d.last('ListPipelineExecutions').input, {pipelineName: 'release', maxResults: 2, nextToken: 't1'});
  await run(() => controller.previous(), {...summaries(6, 5), nextToken: 't1'});
  assert.deepEqual(d.last('ListPipelineExecutions').input, {pipelineName: 'release', maxResults: 2});
  await controller.previous();
  assert.equal(view.executions.page, 0);
});

test('an older answer that resolves last never replaces the newer one', async () => {
  const d = deferred();
  let view;
  const controller = createView({request: d.request, region: 'us-east-1', name: 'release', onChange: v => { view = v; }});
  const first = controller.refreshExecutions();
  await settle();
  const second = controller.refreshExecutions();
  await settle();
  const [older, newer] = d.calls;
  assert.equal(older.aborted, true, 'the superseded request is aborted');
  newer.resolve(200, summaries(2));
  await second;
  older.resolve(200, summaries(1));
  await first;
  assert.deepEqual(view.executions.rows.map(r => r.id), [ID(2)]);
  assert.equal(view.executions.loading, false);
});

test('after the selection is disposed its late answers and failures change nothing', async () => {
  const d = deferred();
  const seen = [];
  const controller = createView({request: d.request, region: 'us-east-1', name: 'old', onChange: v => seen.push(v)});
  const loading = controller.load();
  await settle();
  const writing = controller.start();
  await settle();
  const published = seen.length;
  controller.dispose();
  assert.ok(d.calls.every(c => c.aborted), 'every request of the old selection is aborted');
  d.last('ListPipelineExecutions').resolve(200, summaries(1));
  d.last('GetPipelineState').reject(Error('late failure'));
  d.last('StartPipelineExecution').resolve(200, {pipelineExecutionId: ID(7)});
  await loading;
  assert.equal(await writing, false);
  assert.equal(seen.length, published, 'nothing is published for the previous selection');
  assert.equal(await controller.start(), false, 'a disposed view sends no write');
  assert.equal(d.calls.filter(c => c.operation === 'StartPipelineExecution').length, 1);
});

test('each section keeps its own error and a later success elsewhere does not hide it', async () => {
  const d = deferred();
  let view;
  const controller = createView({request: d.request, region: 'us-east-1', name: 'release', onChange: v => { view = v; }});
  const loading = controller.load();
  await settle();
  d.last('ListPipelineExecutions').resolve(500, {message: 'history is broken'});
  d.last('GetPipelineState').resolve(200, {stageStates: [{stageName: 'Gate', actionStates: [{actionName: 'Review', latestExecution: {status: 'InProgress', token: ID(9)}}]}]});
  await loading;
  assert.equal(view.executions.error, 'history is broken');
  assert.equal(view.state.error, '');
  assert.equal(view.state.stages[0].actions[0].token, ID(9));
  // The approval succeeds; the history still fails and still says so.
  const writing = controller.answer('Gate', 'Review', ID(9), 'Approved', 'fine');
  await settle();
  assert.equal(view.action.pending, true);
  assert.equal(await controller.start(), false, 'a second write waits for the first');
  assert.deepEqual(d.last('PutApprovalResult').input, {pipelineName: 'release', stageName: 'Gate', actionName: 'Review', token: ID(9), result: {summary: 'fine', status: 'Approved'}});
  d.last('PutApprovalResult').resolve(200, {approvedAt: T0});
  await settle();
  d.last('ListPipelineExecutions').resolve(500, {message: 'history is still broken'});
  d.last('GetPipelineState').resolve(200, {stageStates: []});
  assert.equal(await writing, true);
  assert.deepEqual([view.action.notice, view.action.error, view.executions.error, view.state.error], ['Approved Gate/Review', '', 'history is still broken', '']);
  // A refused write reports in the action section and reloads nothing.
  const calls = d.calls.length;
  const refused = controller.stop(ID(1), true);
  await settle();
  assert.deepEqual(d.last('StopPipelineExecution').input, {pipelineName: 'release', pipelineExecutionId: ID(1), abandon: true});
  d.last('StopPipelineExecution').resolve(400, {__type: 'PipelineExecutionNotStoppableException', message: 'not in progress'});
  assert.equal(await refused, false);
  assert.deepEqual([view.action.error, view.action.notice, view.executions.error], ['not in progress', '', 'history is still broken']);
  assert.equal(d.calls.length, calls + 1);
  // A state failure does not clear the stages already shown or the history error.
  const reading = controller.refreshState();
  await settle();
  d.last('GetPipelineState').resolve(403, {__type: 'AccessDeniedException'});
  await reading;
  assert.deepEqual([view.state.error, view.executions.error], ['AccessDeniedException', 'history is still broken']);
});

test('start reports the new execution and reloads the first page and the state', async () => {
  const d = deferred();
  let view;
  const controller = createView({request: d.request, region: 'us-east-1', name: 'release', onChange: v => { view = v; }});
  const writing = controller.start();
  await settle();
  assert.deepEqual(d.last('StartPipelineExecution').input, {name: 'release'});
  d.last('StartPipelineExecution').resolve(200, {pipelineExecutionId: ID(7)});
  await settle();
  d.last('ListPipelineExecutions').resolve(200, summaries(7));
  d.last('GetPipelineState').resolve(204);
  assert.equal(await writing, true);
  assert.deepEqual([view.action.notice, view.executions.rows.map(r => r.id), view.state.stages, view.executions.page], ['Started ' + ID(7), [ID(7)], [], 0]);
});
