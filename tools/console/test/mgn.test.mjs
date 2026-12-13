import assert from 'node:assert/strict';
import test from 'node:test';
import {errorMessage, importRows, importSource, mgnCall, mgnList, mgnOperations, mgnPanel, readBody, runAction, serverActions, serverRows} from '../src/mgn.mjs';

// A fake request that records calls and answers from a script.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const operation = path.slice(1);
    const input = JSON.parse(init.body);
    calls.push({path, operation, input, headers: init.headers, method: init.method});
    const answer = await answers[operation](input, calls.length);
    return {ok: (answer.status ?? 200) < 400, status: answer.status ?? 200, headers: new Map(Object.entries(answer.headers ?? {})), text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

test('the panel needs the mgn model and every operation it calls', () => {
  const service = {model: 'mgn', operations: [...mgnOperations, 'ListApplications']};
  assert.equal(mgnPanel(service), true);
  for (const operation of mgnOperations) assert.equal(mgnPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(mgnPanel({...service, model: 'drs'}), false);
});

test('a call posts to /<Operation> with the routing headers and reads 204 as empty', async () => {
  const {request, calls} = fake({DeleteSourceServer: () => ({status: 204, text: ''})});
  assert.deepEqual(await mgnCall(request, 'ap-northeast-1', 'DeleteSourceServer', {sourceServerID: 's-1'}), {});
  assert.equal(calls[0].path, '/DeleteSourceServer');
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].headers['X-Simulator-Service'], 'mgn');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
});

test('refusals name the code, status and message; unreadable bodies name the status', async () => {
  assert.equal(errorMessage(409, {__type: 'ConflictException', message: 'already archived'}), 'ConflictException (HTTP 409): already archived');
  assert.equal(errorMessage(500, {unreadable: true}), 'HTTP 500');
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('not json'), {unreadable: true});
  const {request} = fake({MarkAsArchived: () => ({status: 409, body: {__type: 'ConflictException', message: 'only DISCONNECTED'}})});
  await assert.rejects(mgnCall(request, 'us-east-1', 'MarkAsArchived', {}), /ConflictException \(HTTP 409\): only DISCONNECTED/);
  const ok = fake({DescribeSourceServers: () => ({text: '<html>'})});
  await assert.rejects(mgnCall(ok.request, 'us-east-1', 'DescribeSourceServers', {}), /HTTP 200/);
});

test('lists follow every nextToken and refuse a repeated token', async () => {
  const pages = {'': {items: [{importID: 'import-1'}], nextToken: 'a'}, a: {items: [{importID: 'import-2'}], nextToken: 'b'}, b: {items: [{importID: 'import-3'}]}};
  const {request, calls} = fake({ListImports: input => ({body: pages[input.nextToken ?? '']})});
  const items = await mgnList(request, 'us-east-1', 'ListImports', {}, undefined);
  assert.deepEqual(items.map(i => i.importID), ['import-1', 'import-2', 'import-3']);
  assert.deepEqual(calls.map(c => c.input.nextToken), [undefined, 'a', 'b']);
  const loop = fake({ListImports: () => ({body: {items: [], nextToken: 'same'}})});
  await assert.rejects(mgnList(loop.request, 'us-east-1', 'ListImports', {}, undefined), /repeated a page token/);
  const endless = fake({ListImports: (_, n) => ({body: {items: [], nextToken: 't' + n}})});
  await assert.rejects(mgnList(endless.request, 'us-east-1', 'ListImports', {}, undefined), /did not finish within 50 pages/);
  const bad = fake({ListImports: () => ({body: {items: 'x'}})});
  await assert.rejects(mgnList(bad.request, 'us-east-1', 'ListImports', {}, undefined), /Unexpected ListImports response/);
});

test('the import form needs a bucket and a .csv key before any request', () => {
  assert.deepEqual(importSource(' inventory ', 'wave1.csv'), {s3Bucket: 'inventory', s3Key: 'wave1.csv'});
  assert.throws(() => importSource('', 'a.csv'), /bucket/);
  assert.throws(() => importSource('bad bucket', 'a.csv'), /bucket/);
  assert.throws(() => importSource('inventory', 'a.txt'), /\.csv/);
  assert.throws(() => importSource('inventory', 'x'.repeat(1021) + '.csv'), /\.csv/);
});

test('server actions follow the lifecycle state and archival', () => {
  assert.deepEqual(serverActions(undefined), []);
  assert.deepEqual(serverActions({lifeCycle: {state: 'PENDING_INSTALLATION'}}), ['DisconnectFromService', 'DeleteSourceServer']);
  assert.deepEqual(serverActions({lifeCycle: {state: 'DISCONNECTED'}}), ['MarkAsArchived', 'DeleteSourceServer']);
  assert.deepEqual(serverActions({lifeCycle: {state: 'DISCONNECTED'}, isArchived: true}), ['DeleteSourceServer']);
  assert.deepEqual(serverRows([{sourceServerID: 's-1', userProvidedID: 'web', lifeCycle: {state: 'DISCONNECTED'}, isArchived: true}]).map(r => [r.id, r.name, r.state, r.application, r.archived]),
    [['s-1', 'web', 'DISCONNECTED', '-', true]]);
  assert.deepEqual(importRows([{importID: 'import-1', status: 'SUCCEEDED', s3BucketSource: {s3Bucket: 'b', s3Key: 'k.csv'}, summary: {servers: {createdCount: 2, modifiedCount: 1}}}]),
    [{id: 'import-1', status: 'SUCCEEDED', source: 's3://b/k.csv', created: 2, modified: 1}]);
});

test('a refused action keeps its error after the reload and the next action clears it', async () => {
  const log = [];
  let error = '';
  const setError = value => {error = value; log.push('error:' + value);};
  const setBusy = value => log.push('busy:' + value);
  const {request} = fake({MarkAsArchived: () => ({status: 409, body: {__type: 'ConflictException', message: 'only DISCONNECTED'}}), DisconnectFromService: () => ({body: {}})});
  const reload = async () => {log.push('reload');};
  await runAction({setError, setBusy, perform: () => mgnCall(request, 'us-east-1', 'MarkAsArchived', {sourceServerID: 's-1'}), reload});
  assert.equal(error, 'ConflictException (HTTP 409): only DISCONNECTED');
  assert.deepEqual(log, ['error:', 'busy:true', 'error:ConflictException (HTTP 409): only DISCONNECTED', 'busy:false', 'reload']);
  log.length = 0;
  await runAction({setError, setBusy, perform: () => mgnCall(request, 'us-east-1', 'DisconnectFromService', {sourceServerID: 's-1'}), reload});
  assert.equal(error, '');
  assert.deepEqual(log, ['error:', 'busy:true', 'busy:false', 'reload']);
  // The form's own refusal is reported the same way, before any request.
  await runAction({setError, setBusy, perform: async () => importSource('', 'a.csv'), reload});
  assert.equal(error, 'Enter an S3 bucket name.');
});

test('the exception name comes from X-Amzn-ErrorType when the body has none', async () => {
  const {request} = fake({MarkAsArchived: () => ({status: 409, headers: {'x-amzn-errortype': 'ConflictException:http://internal.amazon.com/coral/'}, body: {message: 'only DISCONNECTED'}})});
  await assert.rejects(mgnCall(request, 'us-east-1', 'MarkAsArchived', {}), /ConflictException \(HTTP 409\): only DISCONNECTED/);
});
