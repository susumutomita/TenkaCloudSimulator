import test from 'node:test';
import assert from 'node:assert/strict';
import {
  PAGE, collectPages, detailOf, entityRows, eventRows, formatTime, hasNext, loadEvent, pageRequest, parseBody, selectionLoader,
  statusType, storeNextToken, targetFor,
} from '../src/health-events.mjs';

const A = 'arn:aws:health:us-east-1::event/EC2/AWS_EC2_X/A';
const B = 'arn:aws:health:us-east-1::event/EC2/AWS_EC2_X/B';

test('requests target the AWS Health JSON 1.1 prefix and an empty body is an empty object', () => {
  assert.equal(targetFor('DescribeEvents'), 'AWSHealth_20160804.DescribeEvents');
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"events":[]}'), {events: []});
});

test('the first page is tokenless and each token is kept at the next page index through two Next steps', () => {
  let tokens = [];
  assert.deepEqual(pageRequest(tokens, 0, PAGE), {maxResults: 10});
  tokens = storeNextToken(tokens, 0, 'aaa');
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, PAGE), {maxResults: 10, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 1, 'bbb');
  assert.deepEqual(pageRequest(tokens, 2, PAGE), {maxResults: 10, nextToken: 'bbb'});
  assert.deepEqual(pageRequest(tokens, 1, PAGE), {maxResults: 10, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  assert.deepEqual(storeNextToken(['', 'aaa', 'bbb'], 0, 'zzz'), ['', 'zzz']);
});

test('epoch-second timestamps are shown as UTC and rows keep the wire members', () => {
  const start = Date.UTC(2026, 10, 10, 0, 0, 0) / 1000;
  assert.equal(formatTime(start + 0.25), '2026-11-10T00:00:00.250Z');
  assert.equal(formatTime(undefined), '');
  assert.equal(formatTime('2026-11-10'), '');
  const [row] = eventRows({events: [{arn: A, eventTypeCode: 'AWS_EC2_X', service: 'EC2', region: 'us-east-1', availabilityZone: 'us-east-1a',
    eventTypeCategory: 'issue', statusCode: 'open', eventScopeCode: 'PUBLIC', startTime: start, lastUpdatedTime: start}]});
  assert.deepEqual(row, {arn: A, code: 'AWS_EC2_X', service: 'EC2', region: 'us-east-1', zone: 'us-east-1a', category: 'issue', status: 'open',
    scope: 'PUBLIC', start: '2026-11-10T00:00:00.000Z', end: '', updated: '2026-11-10T00:00:00.000Z'});
  assert.deepEqual(eventRows({}), []);
  assert.deepEqual(entityRows([{entityArn: 'e', entityValue: 'i-1', awsAccountId: '000000000000', statusCode: 'IMPAIRED', lastUpdatedTime: start}]),
    [{arn: 'e', value: 'i-1', account: '000000000000', status: 'IMPAIRED', updated: '2026-11-10T00:00:00.000Z', url: ''}]);
  assert.deepEqual(['open', 'upcoming', 'closed', 'IMPAIRED', 'UNIMPAIRED', 'other'].map(statusType), ['warning', 'pending', 'stopped', 'error', 'success', 'info']);
});

test('the detail of an event comes from successfulSet and its failure from failedSet', () => {
  const ok = detailOf({successfulSet: [{event: {arn: A}, eventDescription: {latestDescription: 'd'}, eventMetadata: {b: '2', a: '1'}}], failedSet: []}, A);
  assert.deepEqual(ok, {detail: {description: 'd', metadata: [['a', '1'], ['b', '2']]}});
  assert.deepEqual(detailOf({successfulSet: [], failedSet: [{eventArn: A, errorName: 'ResourceNotFoundException', errorMessage: 'gone'}]}, A),
    {error: 'ResourceNotFoundException: gone'});
  assert.deepEqual(detailOf({}, A), {error: 'The event was not returned.'});
});

test('collectPages follows nextToken to the last page', async () => {
  const seen = [];
  const items = await collectPages(async token => {
    seen.push(token);
    return token === undefined ? {entities: [1, 2], nextToken: 't1'} : token === 't1' ? {entities: [3], nextToken: 't2'} : {entities: [4]};
  }, r => r.entities);
  assert.deepEqual(items, [1, 2, 3, 4]);
  assert.deepEqual(seen, [undefined, 't1', 't2']);
  await assert.rejects(collectPages(async () => ({nextToken: 'again'}), r => r.x, 3), /Too many pages/);
});

function deferred() {
  let resolve;
  const promise = new Promise(r => { resolve = r; });
  return {promise, resolve};
}

test('a new selection clears the old detail, aborts the old load and drops its late result', async () => {
  const pending = {};
  const signals = {};
  const call = (operation, input, signal) => {
    const arn = input.eventArns?.[0] || input.filter.eventArns[0];
    signals[arn] = signal;
    const key = operation + ' ' + arn;
    pending[key] = deferred();
    return pending[key].promise;
  };
  const updates = [];
  const loader = selectionLoader();
  const first = loadEvent(loader, A, call, value => updates.push(value));
  assert.deepEqual(updates.at(-1), {arn: A, detail: null, detailError: null, entities: [], entitiesError: null, loading: true});
  const second = loadEvent(loader, B, call, value => updates.push(value));
  // The previous selection's detail is cleared at once and its load is aborted.
  assert.deepEqual(updates.at(-1), {arn: B, detail: null, detailError: null, entities: [], entitiesError: null, loading: true});
  assert.equal(signals[A].aborted, true);
  assert.equal(signals[B].aborted, false);
  pending['DescribeEventDetails ' + B].resolve({successfulSet: [{event: {arn: B}, eventDescription: {latestDescription: 'b'}}]});
  pending['DescribeAffectedEntities ' + B].resolve({entities: [{entityArn: 'eb', entityValue: 'vb', awsAccountId: '0', statusCode: 'UNKNOWN', lastUpdatedTime: 0}]});
  assert.equal(await second, true);
  // The old selection resolves last; its result must not replace the current one.
  pending['DescribeEventDetails ' + A].resolve({successfulSet: [{event: {arn: A}, eventDescription: {latestDescription: 'a'}}]});
  pending['DescribeAffectedEntities ' + A].resolve({entities: [{entityArn: 'ea', entityValue: 'va'}]});
  assert.equal(await first, false);
  const last = updates.at(-1);
  assert.equal(last.arn, B);
  assert.equal(last.detail.description, 'b');
  assert.deepEqual(last.entities.map(e => e.value), ['vb']);
  assert.equal(updates.filter(u => u.arn === A && !u.loading).length, 0);
});

test('a failed detail and a failed entity list keep their own errors', async () => {
  const loader = selectionLoader();
  let update;
  const call = async operation => {
    if (operation === 'DescribeEventDetails') throw Error('details denied');
    return {entities: [{entityArn: 'e', entityValue: 'v'}]};
  };
  assert.equal(await loadEvent(loader, A, call, value => { update = value; }), true);
  assert.equal(update.detailError, 'details denied');
  assert.equal(update.entitiesError, null);
  assert.deepEqual(update.entities.map(e => e.value), ['v']);
  const entityFailure = async operation => {
    if (operation === 'DescribeAffectedEntities') throw Error('entities denied');
    return {successfulSet: [{event: {arn: A}, eventDescription: {latestDescription: 'd'}}]};
  };
  await loadEvent(loader, A, entityFailure, value => { update = value; });
  assert.equal(update.detailError, null);
  assert.equal(update.detail.description, 'd');
  assert.equal(update.entitiesError, 'entities denied');
  // Clearing the selection aborts a load in flight and drops its result.
  let signal;
  const gate = deferred();
  const slow = (operation, input, s) => { signal = s; return gate.promise; };
  const updates = [];
  const running = loadEvent(loader, B, slow, value => updates.push(value));
  loader.stop();
  assert.equal(signal.aborted, true);
  gate.resolve({successfulSet: [], entities: []});
  assert.equal(await running, false);
  assert.equal(updates.length, 1);
});
