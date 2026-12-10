import test from 'node:test';
import assert from 'node:assert/strict';
import {EXECUTION_PAGE, MAX_PAGES, acceptPage, active, call, emptyView, executionInput, executionRow, listAll, locationBody, pageRequest, parseBody, storeToken, switchTask, taskBody, when} from '../src/datasync-transfers.mjs';

const role = 'arn:aws:iam::000000000000:role/ds';

test('locationBody builds CreateLocationS3 and refuses what the simulator refuses', () => {
  assert.deepEqual(locationBody({bucket: ' src ', role, subdirectory: '/data', storageClass: 'INTELLIGENT_TIERING'}).body,
    {S3BucketArn: 'arn:aws:s3:::src', S3StorageClass: 'INTELLIGENT_TIERING', S3Config: {BucketAccessRoleArn: role}, Subdirectory: '/data'});
  assert.equal(locationBody({bucket: 'src', role}).body.S3StorageClass, 'STANDARD');
  assert.equal(locationBody({bucket: 'src', role}).body.Subdirectory, undefined);
  for (const bad of [{bucket: ''}, {bucket: 'a b'}, {role: 'arn:aws:iam::000000000000:user/x'}, {storageClass: 'GLACIER'}]) {
    assert.ok(locationBody({bucket: 'src', role, ...bad}).error, JSON.stringify(bad));
  }
});

test('taskBody needs both locations and sends an exclude filter only when given', () => {
  assert.ok(taskBody({source: 'a'}).error);
  assert.deepEqual(taskBody({source: 'a', destination: 'b'}).body, {SourceLocationArn: 'a', DestinationLocationArn: 'b'});
  assert.deepEqual(taskBody({source: 'a', destination: 'b', name: ' n ', excludes: '*.tmp|/logs'}).body,
    {SourceLocationArn: 'a', DestinationLocationArn: 'b', Name: 'n', Excludes: [{FilterType: 'SIMPLE_PATTERN', Value: '*.tmp|/logs'}]});
});

test('parseBody treats an empty body, such as a 204, as an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"Status":"SUCCESS"}'), {Status: 'SUCCESS'});
});

const fake = replies => {
  const seen = [], headers = [];
  const request = async (path, options) => {
    seen.push(JSON.parse(options.body));
    headers.push(options.headers);
    const [status, body] = replies.shift();
    return {ok: status < 300, status, text: async () => body};
  };
  return {request, seen, headers};
};

test('call sends the JSON 1.1 target, handles a 204 and reports API errors', async () => {
  const {request, headers} = fake([[204, ''], [400, '{"message":"nope"}'], [500, '']]);
  assert.deepEqual(await call(request, 'us-east-1', 'CancelTaskExecution', {TaskExecutionArn: 'x'}), {});
  assert.equal(headers[0]['X-Amz-Target'], 'FmrsService.CancelTaskExecution');
  assert.equal(headers[0]['X-Simulator-Service'], 'datasync');
  assert.equal(headers[0]['X-Simulator-Region'], 'us-east-1');
  await assert.rejects(call(request, 'us-east-1', 'DescribeTask', {}), /nope/);
  await assert.rejects(call(request, 'us-east-1', 'DescribeTask', {}), /HTTP 500/);
});

test('listAll follows NextToken until the list ends', async () => {
  const {request, seen} = fake([[200, '{"Locations":[{"LocationArn":"a"}],"NextToken":"t1"}'], [200, '{"Locations":[{"LocationArn":"b"}],"NextToken":"t2"}'], [200, '{"Locations":[]}']]);
  assert.deepEqual((await listAll(request, 'us-east-1', 'ListLocations', 'Locations')).map(l => l.LocationArn), ['a', 'b']);
  assert.deepEqual(seen, [{}, {NextToken: 't1'}, {NextToken: 't2'}]);
  const endless = fake(Array.from({length: MAX_PAGES}, () => [200, '{"Tasks":[],"NextToken":"again"}']));
  await assert.rejects(listAll(endless.request, 'us-east-1', 'ListTasks', 'Tasks'), /did not end/);
});

test('execution pages keep the first page tokenless and store each NextToken at the next index (Next twice, then Previous)', () => {
  let tokens = [undefined];
  assert.deepEqual(executionInput('task', tokens, 0, 10), {TaskArn: 'task', MaxResults: 10});
  tokens = storeToken(tokens, 0, 'p1');
  assert.deepEqual(tokens, [undefined, 'p1']);
  assert.deepEqual(executionInput('task', tokens, 1, 10), {TaskArn: 'task', MaxResults: 10, NextToken: 'p1'});
  tokens = storeToken(tokens, 1, 'p2');
  assert.deepEqual(executionInput('task', tokens, 2, 10), {TaskArn: 'task', MaxResults: 10, NextToken: 'p2'});
  tokens = storeToken(tokens, 2, undefined);
  assert.deepEqual(tokens, [undefined, 'p1', 'p2']);
  // Going back to the first page drops the tokens after it until they are read again.
  tokens = storeToken(tokens, 0, 'p1');
  assert.deepEqual(tokens, [undefined, 'p1']);
  assert.deepEqual(executionInput('task', tokens, 0, 10), {TaskArn: 'task', MaxResults: 10});
});

test('executionRow reads JSON 1.1 epoch seconds and the result error', () => {
  assert.equal(when(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(when(undefined), '');
  const row = executionRow('arn/exec-1', {Status: 'ERROR', StartTime: 1793966400, FilesTransferred: 0, BytesWritten: 0,
    Result: {ErrorCode: 'SimulatorCancelled', ErrorDetail: 'cancelled'}});
  assert.equal(row.started, '2026-11-06T12:00:00.000Z');
  assert.equal(row.ended, '');
  assert.equal(row.error, 'SimulatorCancelled: cancelled');
  assert.deepEqual([row.transferred, row.verified, row.skipped, row.bytes], [0, 0, 0, 0]);
  assert.equal(executionRow('a', {}).error, '');
  assert.ok(active('LAUNCHING') && active('QUEUED') && !active('SUCCESS') && !active('ERROR'));
});

test('the panel renders its sections without sending a request', async () => {
  const {createRequire} = await import('node:module');
  const {fileURLToPath} = await import('node:url');
  const {build} = await import('esbuild');
  const require = createRequire(import.meta.url);
  const {outputFiles} = await build({absWorkingDir: fileURLToPath(new URL('..', import.meta.url)), entryPoints: ['src/datasync-transfers.jsx'],
    bundle: true, platform: 'node', format: 'cjs', write: false, loader: {'.css': 'empty'},
    external: ['react', 'react-dom', 'react/jsx-runtime'], define: {'process.env.NODE_ENV': '"production"'}});
  const module = {exports: {}};
  Function('require', 'module', 'exports', outputFiles[0].text)(require, module, module.exports);
  const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');
  const html = renderToStaticMarkup(createElement(module.exports.default, {region: 'us-east-1', request: assert.fail}));
  for (const label of ['DataSync transfers', 'S3 locations', 'Create S3 location', 'Tasks', 'Create task', 'Bucket access role ARN']) assert.ok(html.includes(label), label);
  assert.doesNotMatch(html, /Task executions/);
});

test('switching task clears the previous rows and page tokens at once and drops responses for the old task', () => {
  let view = switchTask(emptyView, 'task-a');
  const first = pageRequest(view, 0);
  assert.deepEqual(first.input, {TaskArn: 'task-a', MaxResults: EXECUTION_PAGE});
  view = acceptPage(view, first, 'a-p1', [{key: 'a-1'}]);
  const second = pageRequest(view, 1);
  assert.equal(second.input.NextToken, 'a-p1');
  // Open task B while A's second page is still loading.
  view = switchTask(view, 'task-b');
  assert.deepEqual([view.task, view.rows, view.tokens, view.page], ['task-b', [], [undefined], 0]);
  // B's first request never carries A's token.
  const forB = pageRequest(view, 0);
  assert.deepEqual(forB.input, {TaskArn: 'task-b', MaxResults: EXECUTION_PAGE});
  // A's late page is dropped; B's page is applied.
  assert.equal(acceptPage(view, second, 'a-p2', [{key: 'a-2'}]), view);
  view = acceptPage(view, forB, undefined, [{key: 'b-1'}]);
  assert.deepEqual(view.rows, [{key: 'b-1'}]);
  assert.equal(view.tokens[1], undefined);
  // Reopening the same task is a new epoch: an earlier response for it is dropped too.
  const stale = pageRequest(view, 0);
  view = switchTask(view, 'task-b');
  assert.equal(acceptPage(view, stale, 'x', [{key: 'old'}]), view);
  assert.deepEqual(view.rows, []);
  // Deleting the task leaves an empty view.
  assert.deepEqual(switchTask(view, '').task, '');
});
