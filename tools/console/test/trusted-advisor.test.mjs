import test from 'node:test';
import assert from 'node:assert/strict';
import {checkRows, exclusionFailure, exclusionInput, hasNext, lifecycleInput, lifecycleTargets, listPath, parseBody, recommendationPath,
  recommendationRows, resourceRows, selectionLoader, statusType, storeNextToken} from '../src/trusted-advisor.mjs';

test('an empty success body (UpdateRecommendationLifecycle) is an empty object', () => {
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined), parseBody('{"a":1}')], [{}, {}, {}, {a: 1}]);
});

test('the first page is tokenless and each returned token fetches the next page', () => {
  let tokens = storeNextToken([], 0, 't1');
  assert.equal(listPath('/v1/recommendations', tokens, 0, 10), '/v1/recommendations?maxResults=10');
  assert.equal(hasNext(tokens, 0), true);
  assert.equal(listPath('/v1/recommendations', tokens, 1, 10), '/v1/recommendations?maxResults=10&nextToken=t1');
  tokens = storeNextToken(tokens, 1, 't2');
  assert.equal(listPath('/v1/recommendations', tokens, 2, 10), '/v1/recommendations?maxResults=10&nextToken=t2');
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  // Going back to page 0 keeps it tokenless and drops later tokens only when a page answers without one.
  assert.equal(listPath('/v1/recommendations', tokens, 0, 10), '/v1/recommendations?maxResults=10');
  assert.equal(listPath('/v1/checks', [], 0, 5, {pillar: 'security', source: ''}), '/v1/checks?pillar=security&maxResults=5');
});

test('recommendation identifiers are escaped into the path', () => {
  assert.equal(recommendationPath('arn:aws:trustedadvisor::000000000000:recommendation/r1', '/resources'),
    '/v1/recommendations/arn%3Aaws%3Atrustedadvisor%3A%3A000000000000%3Arecommendation%2Fr1/resources');
});

test('lifecycle targets follow the documented console actions and only priority recommendations have them', () => {
  assert.deepEqual(lifecycleTargets({type: 'priority', lifecycleStage: 'pending_response'}), ['in_progress', 'dismissed', 'resolved']);
  assert.deepEqual(lifecycleTargets({type: 'priority', lifecycleStage: 'in_progress'}), ['dismissed', 'resolved']);
  assert.deepEqual(lifecycleTargets({type: 'priority', lifecycleStage: 'dismissed'}), ['in_progress']);
  assert.deepEqual(lifecycleTargets({type: 'priority', lifecycleStage: 'resolved'}), []);
  assert.deepEqual(lifecycleTargets({type: 'standard'}), []);
  assert.deepEqual(lifecycleTargets(null), []);
});

test('a lifecycle body names the field to fix before it is sent', () => {
  assert.deepEqual(lifecycleInput('pending_response', 'in_progress', undefined, ''), {input: {lifecycleStage: 'in_progress'}});
  assert.deepEqual(lifecycleInput('pending_response', 'dismissed', undefined, ''), {error: 'code'});
  assert.deepEqual(lifecycleInput('pending_response', 'dismissed', 'low_priority', ''), {input: {lifecycleStage: 'dismissed', updateReasonCode: 'low_priority'}});
  assert.deepEqual(lifecycleInput('pending_response', 'resolved', 'other', ''), {error: 'reason'});
  assert.deepEqual(lifecycleInput('dismissed', 'in_progress', undefined, ''), {error: 'reason'});
  assert.deepEqual(lifecycleInput('dismissed', 'in_progress', undefined, 'short'), {error: 'reason'});
  assert.deepEqual(lifecycleInput('dismissed', 'in_progress', undefined, ' Reopened for review '), {input: {lifecycleStage: 'in_progress', updateReason: 'Reopened for review'}});
  assert.deepEqual(lifecycleInput('in_progress', 'resolved', undefined, 'x'.repeat(4097)), {error: 'reason'});
});

test('exclusion requests carry one ARN and per-entry errors are failures', () => {
  assert.deepEqual(exclusionInput('arn:r', true), {recommendationResourceExclusions: [{arn: 'arn:r', isExcluded: true}]});
  assert.equal(exclusionFailure({batchUpdateRecommendationResourceExclusionErrors: []}), '');
  assert.equal(exclusionFailure({}), '');
  assert.equal(exclusionFailure({batchUpdateRecommendationResourceExclusionErrors: [{arn: 'a', errorCode: '404', errorMessage: 'gone'}]}), '404 gone');
});

test('rows show what the API lists', () => {
  const recs = recommendationRows({recommendationSummaries: [{id: 'r', arn: 'a', name: 'n', type: 'priority', status: 'warning', lifecycleStage: 'in_progress',
    pillars: ['security', 'performance'], lastUpdatedAt: '2026-11-06T12:00:00.123Z', resourcesAggregates: {errorCount: 1, warningCount: 2, okCount: 3}}, {id: 's', arn: 'b', name: 'm', type: 'standard', status: 'ok'}]});
  assert.deepEqual(recs.map(r => [r.id, r.stage, r.pillars, r.counts]), [['r', 'in_progress', 'security, performance', '1 / 2 / 3'], ['s', '', '', '0 / 0 / 0']]);
  assert.deepEqual(checkRows({checkSummaries: [{id: 'c', arn: 'x', name: 'n', source: 'manual', pillars: ['security'], awsServices: ['s3', 'ec2']}]})[0].services, 's3, ec2');
  assert.deepEqual(resourceRows({recommendationResourceSummaries: [{id: 'x', arn: 'y', awsResourceId: 'b', regionCode: 'us-east-1', status: 'ok', exclusionStatus: 'excluded'}]})[0].excluded, true);
  assert.deepEqual([recommendationRows({}), checkRows(undefined), resourceRows(null)], [[], [], []]);
  // The origin comes from the reserved ID prefix and metadata entry, never from a name.
  assert.deepEqual(recommendationRows({recommendationSummaries: [{id: 'simulator-evaluated-x'}, {id: 'x', name: 'simulator-evaluated-x'}]}).map(r => r.evaluated), [true, false]);
  assert.equal(checkRows({checkSummaries: [{metadata: {0: 'Region', simulatorProvenance: 'p'}}]})[0].provenance, 'p');
  assert.equal(resourceRows({recommendationResourceSummaries: [{metadata: {0: 'us-east-1', 1: '', 2: 'sg-1', simulatorProvenance: 'p'}}]})[0].details, 'us-east-1 / sg-1');
  assert.deepEqual(['ok', 'warning', 'error', 'x'].map(statusType), ['success', 'warning', 'error', 'info']);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return {promise, resolve, reject};
}

test('a detail load of an older selection that resolves last is dropped and aborted', async () => {
  const loader = selectionLoader();
  const first = deferred(), second = deferred();
  let firstSignal;
  const a = loader.load('rec-a', signal => { firstSignal = signal; return first.promise; });
  const b = loader.load('rec-b', () => second.promise);
  assert.equal(firstSignal.aborted, true);
  second.resolve('detail of b');
  first.resolve('detail of a');
  assert.deepEqual(await b, {result: 'detail of b'});
  assert.deepEqual(await a, {stale: true});
  assert.equal(loader.current(), 'rec-b');
});

test('a failure of an older selection never hides the newer one, and its own failure is reported', async () => {
  const loader = selectionLoader();
  const first = deferred();
  const a = loader.load('rec-a', () => first.promise);
  const b = loader.load('rec-b', async () => { throw new Error('b failed'); });
  first.reject(new Error('a failed'));
  assert.equal((await b).error.message, 'b failed');
  assert.deepEqual(await a, {stale: true});
  const c = loader.load('rec-c', () => new Promise(() => {}));
  loader.clear();
  assert.equal(loader.current(), undefined);
  void c;
});
