import test from 'node:test';
import assert from 'node:assert/strict';
import {collectPages, deploymentRows, dryRunPassed, errorCode, loadLatest, selectionAfterPage, eventRows, fieldRows, formatTime, hasNext, latestLoader, lwCall, lwPanel, pageRequest,
  parseBody, parseSpecifications, pathFor, statusType, storeNextToken, validDeploymentName} from '../src/launch-wizard.mjs';

function fakeResponse(status, text, errorType) {
  return {ok: status >= 200 && status < 300, status, text: async () => text,
    headers: {get: name => name.toLowerCase() === 'x-amzn-errortype' ? errorType || null : null}};
}

test('each operation posts to its documented lower-camel path with the service and Region headers', async () => {
  assert.equal(pathFor('CreateDeployment'), '/createDeployment');
  assert.equal(pathFor('ListWorkloadDeploymentPatterns'), '/listWorkloadDeploymentPatterns');
  const seen = [];
  const body = await lwCall(async (path, init) => { seen.push([path, init]); return fakeResponse(200, '{"deploymentId":"d-1"}'); },
    'ap-northeast-1', 'CreateDeployment', {name: 'x'});
  assert.deepEqual(body, {deploymentId: 'd-1'});
  assert.equal(seen[0][0], '/createDeployment');
  assert.equal(seen[0][1].headers['X-Simulator-Service'], 'launchwizard');
  assert.equal(seen[0][1].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(seen[0][1].body, '{"name":"x"}');
});

test('a 204 or empty body is an empty object and errors carry the error type', async () => {
  assert.deepEqual([parseBody(''), parseBody(undefined), parseBody('{"a":1}')], [{}, {}, {a: 1}]);
  assert.deepEqual(await lwCall(async () => fakeResponse(204, ''), 'us-east-1', 'TagResource', {}), {});
  await assert.rejects(lwCall(async () => fakeResponse(400, '{"message":"would succeed"}', 'DryRunOperation:http://x'), 'us-east-1', 'CreateDeployment', {}),
    /^Error: DryRunOperation: would succeed$/);
  await assert.rejects(lwCall(async () => fakeResponse(500, 'not json'), 'us-east-1', 'ListDeployments', {}), /HTTP 500/);
});

test('the panel is used only when the service binds every operation it calls', () => {
  const operations = ['ListWorkloads', 'ListWorkloadDeploymentPatterns', 'GetWorkloadDeploymentPattern', 'CreateDeployment', 'ListDeployments', 'ListDeploymentEvents', 'DeleteDeployment'];
  assert.equal(lwPanel({model: 'launch-wizard', operations}), true);
  assert.equal(lwPanel({model: 'launch-wizard', operations: operations.slice(1)}), false);
  assert.equal(lwPanel({model: 'swf', operations}), false);
});

test('paging follows nextToken from a tokenless first request and reports a long list as truncated', async () => {
  const seen = [];
  const pages = {undefined: {items: [1], nextToken: 'a'}, a: {items: [2], nextToken: 'b'}, b: {items: [3]}};
  const all = await collectPages(async token => { seen.push(token); return pages[token]; }, page => page.items);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  assert.deepEqual(all, {items: [1, 2, 3], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => ({items: [++calls], nextToken: 't' + calls}), page => page.items);
  assert.equal(endless.truncated, true);
  assert.equal(endless.items.length, 50);
});

test('the deployment table keeps the first page tokenless and moves forward twice with the stored tokens', () => {
  let tokens = storeNextToken([], 0, 't1');
  assert.deepEqual(pageRequest(tokens, 0, 10), {maxResults: 10});
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, 10), {maxResults: 10, nextToken: 't1'});
  tokens = storeNextToken(tokens, 1, 't2');
  assert.deepEqual(pageRequest(tokens, 2, 10), {maxResults: 10, nextToken: 't2'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  // Going back to the first page drops the later tokens it no longer leads to.
  assert.deepEqual(storeNextToken(tokens, 0, 't9'), [undefined, 't9']);
});

test('specifications must be one JSON object of 1 to 100 strings', () => {
  assert.deepEqual(parseSpecifications('{"KeyPairName":"k"}'), {value: {KeyPairName: 'k'}});
  assert.equal(parseSpecifications('{').error, 'json');
  assert.equal(parseSpecifications('[]').error, 'object');
  assert.equal(parseSpecifications('null').error, 'object');
  assert.equal(parseSpecifications('{}').error, 'count');
  assert.equal(parseSpecifications(JSON.stringify(Object.fromEntries(Array.from({length: 101}, (_, i) => ['k' + i, 'v'])))).error, 'count');
  assert.equal(parseSpecifications('{"a":1}').error, 'string');
});

test('deployment names follow the model pattern and length', () => {
  for (const good of ['a', 'my_dep.1-x', 'x'.repeat(50)]) assert.equal(validDeploymentName(good), true, good);
  for (const bad of ['', 'has space', 'x'.repeat(51), 'a/b']) assert.equal(validDeploymentName(bad), false, bad);
});

test('specification fields, deployments and events become table rows', () => {
  const fields = fieldRows({specifications: [{name: 'A', required: 'Yes', allowedValues: ['Yes', 'No']},
    {name: 'B', required: 'Yes', conditionals: [{name: 'A', comparator: 'Equal', value: 'Yes'}, {name: 'C', comparator: 'NotEqual', value: 'No'}]}]});
  assert.deepEqual(fields.map(f => [f.name, f.required, f.allowed, f.conditions]), [['A', 'Yes', 'Yes, No', ''], ['B', 'Yes', '', 'A = Yes and C ≠ No']]);
  assert.deepEqual(fieldRows(null), []);
  const rows = deploymentRows({deployments: [{id: 'd', name: 'n', workloadName: 'W', patternName: 'P', status: 'FAILED', createdAt: 1.5}]});
  assert.deepEqual(rows, [{id: 'd', name: 'n', workloadName: 'W', patternName: 'P', status: 'FAILED', createdAt: 1.5}]);
  assert.deepEqual(deploymentRows({}), []);
  const events = eventRows([{name: 'ResourceProvisioning', status: 'FAILED', statusReason: 'r', timestamp: 2}]);
  assert.deepEqual(events[0], {key: 0, name: 'ResourceProvisioning', status: 'FAILED', statusReason: 'r', description: '', timestamp: 2});
  assert.deepEqual([statusType('FAILED'), statusType('COMPLETED'), statusType('DELETED'), statusType('CREATING')], ['error', 'success', 'stopped', 'in-progress']);
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(0), '');
});

test('a new selection aborts the previous load and drops its result when that result resolves last', async () => {
  const loader = latestLoader();
  const applied = [];
  let releaseOld;
  const first = loader.start();
  const old = new Promise(resolve => { releaseOld = resolve; }).then(value => { if (first.latest()) applied.push(value); });
  const second = loader.start();
  assert.equal(first.signal.aborted, true);
  assert.equal(second.signal.aborted, false);
  await Promise.resolve('new events').then(value => { if (second.latest()) applied.push(value); });
  releaseOld('old events');
  await old;
  assert.deepEqual(applied, ['new events']);
  loader.cancel();
  assert.equal(second.signal.aborted, true);
  assert.equal(second.latest(), false);
});

test('a dry run passes when the refusal is DryRunOperation, from the shared request or from lwCall', async () => {
  const shared = Object.assign(Error('400: The request would have succeeded'), {code: 'DryRunOperation'});
  assert.equal(dryRunPassed(shared), true);
  const own = await lwCall(async () => fakeResponse(400, '{"message":"m"}', 'DryRunOperation'), 'us-east-1', 'CreateDeployment', {}).catch(e => e);
  assert.equal(dryRunPassed(own), true);
  assert.equal(dryRunPassed(Object.assign(Error('400: no'), {code: 'UnauthorizedOperation'})), false);
  assert.equal(dryRunPassed(Error('400: The request would have succeeded')), false);
  assert.equal(errorCode(Error('ValidationException: bad')), 'ValidationException');
});

test('a deployment selection is cleared on another page and kept on a reload of the same page only while listed', () => {
  const page = [{id: 'a'}, {id: 'b'}];
  assert.equal(selectionAfterPage('a', page, true), 'a');
  assert.equal(selectionAfterPage('a', page, false), null);
  assert.equal(selectionAfterPage('a', [{id: 'a'}], false), null);
  assert.equal(selectionAfterPage('gone', page, true), null);
  assert.equal(selectionAfterPage(null, page, true), null);
});

test('the events table is loading while its request is in flight and an older load that resolves last changes nothing', async () => {
  const loader = latestLoader();
  const log = [];
  const handlers = name => ({start: () => log.push(name + ':loading'), result: v => log.push(name + ':' + v),
    failure: e => log.push(name + ':error ' + e.message), done: () => log.push(name + ':done')});
  let releaseOld, oldSignal;
  const old = loadLatest(loader, signal => { oldSignal = signal; return new Promise(resolve => { releaseOld = resolve; }); }, handlers('old'));
  assert.deepEqual(log, ['old:loading']);
  const fresh = loadLatest(loader, async () => 'new events', handlers('new'));
  await fresh;
  assert.equal(oldSignal.aborted, true);
  releaseOld('old events');
  await old;
  assert.deepEqual(log, ['old:loading', 'new:loading', 'new:new events', 'new:done']);
  log.length = 0;
  await loadLatest(loader, async () => { throw Error('denied'); }, handlers('failed'));
  assert.deepEqual(log, ['failed:loading', 'failed:error denied', 'failed:done']);
});
