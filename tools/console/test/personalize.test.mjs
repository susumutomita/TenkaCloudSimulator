import assert from 'node:assert/strict';
import {test} from 'node:test';
import {collectPages, controlRequest, errorText, itemRows, latestRequest, numResultsValue, parseBody, recommendRequest, statusType} from '../src/personalize.mjs';

test('an empty or 204 body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
  assert.throws(() => parseBody('[1]'));
  assert.throws(() => parseBody('null'));
});

test('a failure reports the service message or the status', () => {
  assert.equal(errorText(400, {message: 'bad'}), 'bad');
  assert.equal(errorText(400, {Message: 'Bad'}), 'Bad');
  assert.equal(errorText(404, {}), 'HTTP 404');
});

test('a control operation is the AmazonPersonalize JSON target with its Region', () => {
  const {path, options} = controlRequest('CreateSolutionVersion', 'ap-northeast-1', {solutionArn: 's'});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AmazonPersonalize.CreateSolutionVersion');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(options.body, '{"solutionArn":"s"}');
});

test('recommendations are POST /recommendations signed for personalize', () => {
  const {path, options} = recommendRequest('us-east-1', 'arn:c', 'u1', 3);
  assert.equal(path, '/recommendations');
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Simulator-Service'], 'personalize');
  assert.deepEqual(JSON.parse(options.body), {campaignArn: 'arn:c', userId: 'u1', numResults: 3});
  assert.deepEqual(JSON.parse(recommendRequest('us-east-1', 'arn:c', 'u1').options.body), {campaignArn: 'arn:c', userId: 'u1'});
});

test('pages are followed from a tokenless first request, storing each token for the next page', async () => {
  const sent = [];
  const pages = [{campaigns: [{name: 'a'}], nextToken: 't1'}, {campaigns: [{name: 'b'}], nextToken: 't2'}, {campaigns: [{name: 'c'}]}];
  const items = await collectPages(async token => {sent.push(token); return pages[sent.length - 1];}, 'campaigns');
  assert.deepEqual(sent, [undefined, 't1', 't2']);
  assert.deepEqual(items.map(i => i.name), ['a', 'b', 'c']);
});

test('a list that never ends is an error, not a truncated list', async () => {
  await assert.rejects(collectPages(async () => ({campaigns: [], nextToken: 'again'}), 'campaigns', 3), /did not end after 3 pages/);
});

test('numResults is empty for the default or a whole number from 1 to 500', () => {
  assert.deepEqual(numResultsValue(''), {value: undefined});
  assert.deepEqual(numResultsValue(' 7 '), {value: 7});
  assert.deepEqual(numResultsValue('500'), {value: 500});
  for (const bad of ['0', '501', '-1', '2.5', 'x', '1e2']) assert.deepEqual(numResultsValue(bad), {error: true}, bad);
});

test('recommended items are ranked from 1 in response order', () => {
  assert.deepEqual(itemRows({itemList: [{itemId: 'i02'}, {itemId: 'i01'}]}), [{rank: 1, itemId: 'i02'}, {rank: 2, itemId: 'i01'}]);
  assert.deepEqual(itemRows({}), []);
});

test('statuses map to indicators', () => {
  assert.equal(statusType('ACTIVE'), 'success');
  assert.equal(statusType('CREATE FAILED'), 'error');
  assert.equal(statusType('CREATE PENDING'), 'in-progress');
  assert.equal(statusType(''), 'pending');
});

test('an answer for an earlier selection that resolves last is dropped', async () => {
  const guard = latestRequest();
  let release;
  const slow = new Promise(resolve => {release = resolve;});
  const shown = [];
  const first = guard.begin('campaign-a');
  const pendingA = slow.then(items => {if (guard.current(first, 'campaign-a')) shown.push(['a', items]);});
  const second = guard.begin('campaign-b');
  assert.equal(first.controller.signal.aborted, true);
  if (guard.current(second, 'campaign-b')) shown.push(['b', ['x']]);
  release(['stale']);
  await pendingA;
  assert.deepEqual(shown, [['b', ['x']]]);
  assert.equal(guard.current(second, 'campaign-a'), false);
  guard.cancel();
  assert.equal(guard.current(second, 'campaign-b'), false);
});
