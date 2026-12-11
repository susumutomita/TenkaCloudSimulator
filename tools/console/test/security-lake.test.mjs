import assert from 'node:assert/strict';
import {test} from 'node:test';
import {awsSources, collectPages, detailLoader, errorText, firstPage, hasNext, operationRequest, pageLoaded, parseBody,
  sourceRows, sourcesLabel, subscriberProblem, subscriberSources} from '../src/security-lake.mjs';

const id1 = '11111111-1111-4111-8111-111111111111';
const id2 = '22222222-2222-4222-8222-222222222222';

test('an empty or 204 body parses to an empty object and other shapes are refused', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
  assert.throws(() => parseBody('[1]'));
  assert.throws(() => parseBody('null'));
  assert.equal(errorText(404, {message: 'gone'}), 'gone');
  assert.equal(errorText(400, {__type: 'BadRequestException'}), 'BadRequestException');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('operations use the official REST routes with the console routing headers', () => {
  const list = operationRequest('ListDataLakes', 'ap-northeast-1');
  assert.equal(list.path, '/v1/datalakes?regions=ap-northeast-1');
  assert.equal(list.options.method, 'GET');
  assert.equal(list.options.headers['X-Simulator-Service'], 'securitylake');
  assert.equal(list.options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(list.options.headers['Content-Type'], undefined);
  const create = operationRequest('CreateDataLake', 'us-east-1', {configurations: [{region: 'us-east-1'}]});
  assert.equal(create.path, '/v1/datalake');
  assert.equal(create.options.method, 'POST');
  assert.equal(create.options.headers['Content-Type'], 'application/json');
  assert.equal(create.options.body, '{"configurations":[{"region":"us-east-1"}]}');
  assert.equal(operationRequest('DeleteDataLake', 'us-east-1', {regions: ['us-east-1']}).path, '/v1/datalake/delete');
  assert.equal(operationRequest('DeleteAwsLogSource', 'us-east-1', {}).path, '/v1/datalake/logsources/aws/delete');
  assert.equal(operationRequest('ListLogSources', 'us-east-1', {}).path, '/v1/datalake/logsources/list');
  assert.deepEqual([operationRequest('GetSubscriber', 'us-east-1', {subscriberId: id1}).options.method,
    operationRequest('DeleteSubscriber', 'us-east-1', {subscriberId: id1}).options.method], ['GET', 'DELETE']);
  const custom = operationRequest('DeleteCustomLogSource', 'us-east-1', {sourceName: 'fw:1'});
  assert.equal(custom.path, '/v1/datalake/logsources/custom/fw%3A1');
  assert.throws(() => operationRequest('DeleteCustomLogSource', 'us-east-1', {sourceName: '../x'}));
  assert.throws(() => operationRequest('GetSubscriber', 'us-east-1', {subscriberId: '../tags'}));
  assert.throws(() => operationRequest('CreateSubscriberNotification', 'us-east-1', {}));
  assert.equal(operationRequest('ListSubscribers', 'us-east-1', {maxResults: 2}).path, '/v1/subscribers?maxResults=2');
  assert.equal(operationRequest('ListSubscribers', 'us-east-1', {maxResults: 2, nextToken: 'a b'}).path, '/v1/subscribers?maxResults=2&nextToken=a+b');
});

test('log source pages are followed from a tokenless request until no token is returned', async () => {
  const sent = [];
  const pages = [{sources: [], nextToken: 't1'}, {sources: [], nextToken: 't2'}, {sources: []}];
  const {pages: got, truncated} = await collectPages(async token => {sent.push(token); return pages[sent.length - 1];});
  assert.deepEqual(sent, [undefined, 't1', 't2']);
  assert.equal(got.length, 3);
  assert.equal(truncated, false);
  const bounded = await collectPages(async () => ({nextToken: 'again'}), 3);
  assert.equal(bounded.pages.length, 3);
  assert.equal(bounded.truncated, true);
});

test('source rows keep the Region, kind and stored version, and subscriber sources name each kind', () => {
  const pages = [{sources: [
    {account: '000000000000', region: 'us-east-1', sources: [{awsLogSource: {sourceName: 'ROUTE53', sourceVersion: '2.0'}}, {customLogSource: {sourceName: 'fw'}}]},
    {account: '000000000000', region: 'ap-northeast-1', sources: [{awsLogSource: {sourceName: 'WAF'}}]}]}];
  const rows = sourceRows(pages, 'us-east-1');
  assert.deepEqual(rows.map(r => [r.key, r.version]), [['aws:ROUTE53', '2.0'], ['custom:fw', '']]);
  assert.deepEqual(subscriberSources(rows, ['custom:fw', 'aws:ROUTE53']),
    [{awsLogSource: {sourceName: 'ROUTE53'}}, {customLogSource: {sourceName: 'fw'}}]);
  assert.equal(sourcesLabel([{awsLogSource: {sourceName: 'ROUTE53'}}, {customLogSource: {sourceName: 'fw'}}]), 'ROUTE53, fw');
  assert.equal(sourcesLabel(undefined), '');
  assert.deepEqual(awsSources.WAF, ['2.0']);
  assert.deepEqual(awsSources.EKS_AUDIT, ['2.0']);
});

test('subscriber pages keep the first page tokenless and store each token at the next index', () => {
  let state = firstPage();
  assert.deepEqual(state.tokens, [undefined]);
  state = pageLoaded(state, 0, 't1');
  assert.deepEqual(state, {tokens: [undefined, 't1'], index: 0});
  assert.equal(hasNext(state), true);
  // Next once.
  state = pageLoaded(state, 1, 't2');
  assert.deepEqual(state, {tokens: [undefined, 't1', 't2'], index: 1});
  // Next twice: the last page returns no token.
  state = pageLoaded(state, 2, undefined);
  assert.deepEqual(state, {tokens: [undefined, 't1', 't2'], index: 2});
  assert.equal(hasNext(state), false);
  // Previous keeps the earlier tokens; reloading page 0 drops the later ones it replaces.
  state = pageLoaded(state, 1, 't2');
  assert.equal(state.tokens[state.index], 't1');
  state = pageLoaded(state, 0, 'fresh');
  assert.deepEqual(state.tokens, [undefined, 'fresh']);
});

test('the create form refuses what the API would refuse', () => {
  assert.equal(subscriberProblem('siem', '444455556666', 'ext-1', []), '');
  assert.equal(subscriberProblem('siem', 'logs.amazonaws.com', 'ext-1', []), '');
  assert.equal(subscriberProblem('has space', '444455556666', 'ext-1', []), 'name');
  assert.equal(subscriberProblem('x'.repeat(65), '444455556666', 'ext-1', []), 'name');
  assert.equal(subscriberProblem('siem', '4444', 'ext-1', []), 'principal');
  assert.equal(subscriberProblem('siem', '444455556666', 'x', []), 'externalId');
  assert.equal(subscriberProblem('siem', '444455556666', 'ext-1', Array.from({length: 11}, (_, i) => 'k' + i)), 'sources');
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((ok, fail) => {resolve = ok; reject = fail;});
  return {promise, resolve, reject};
}

test('a detail that resolves after another subscriber was selected is dropped and its load aborted', async () => {
  const pending = {};
  const signals = {};
  const states = [];
  const loader = detailLoader((id, signal) => {pending[id] = deferred(); signals[id] = signal; return pending[id].promise;}, s => states.push(s));
  const first = loader.select(id1);
  const second = loader.select(id2);
  assert.equal(signals[id1].aborted, true);
  assert.equal(loader.current(), id2);
  pending[id2].resolve({subscriberId: id2, subscriberName: 'second'});
  await second;
  pending[id1].resolve({subscriberId: id1, subscriberName: 'first'});
  await first;
  const last = states.at(-1);
  assert.equal(last.id, id2);
  assert.equal(last.detail.subscriberName, 'second');
  assert.ok(!states.some(s => s.detail?.subscriberId === id1));
  // The second selection cleared the first selection's detail at once.
  assert.deepEqual(states[1], {id: id2, detail: null, error: null, loading: true});
});

test('a failure of an earlier selection never replaces the current detail', async () => {
  const pending = {};
  const states = [];
  const loader = detailLoader(id => {pending[id] = deferred(); return pending[id].promise;}, s => states.push(s));
  const first = loader.select(id1);
  const second = loader.select(id2);
  pending[id2].resolve({subscriberId: id2});
  await second;
  pending[id1].reject(Error('stale failure'));
  await first;
  assert.equal(states.at(-1).detail.subscriberId, id2);
  assert.ok(!states.some(s => s.error === 'stale failure'));
  // Its own failure is shown, and clearing the selection empties the detail.
  const third = loader.select(id1);
  pending[id1].reject(Error('not found'));
  await third;
  assert.deepEqual(states.at(-1), {id: id1, detail: null, error: 'not found', loading: false});
  await loader.select('');
  assert.deepEqual(states.at(-1), {id: '', detail: null, error: null, loading: false});
});
