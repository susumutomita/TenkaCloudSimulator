import assert from 'node:assert/strict';
import {test} from 'node:test';
import {collectPages, collectionContent, collectionPath, collectionUpdate, detailLoader, devopsGuruPanel, errorText, guruRequest, insightQuery, insightRows,
  pageTokens, parseBody, severityType, splitNames, statusType, when, writeTarget} from '../src/devops-guru.mjs';

test('the panel is offered only where its operations are bound', () => {
  const operations = ['ListInsights', 'DescribeInsight', 'GetResourceCollection', 'UpdateResourceCollection'];
  assert.equal(devopsGuruPanel({model: 'devops-guru', operations}), true);
  assert.equal(devopsGuruPanel({model: 'devops-guru', operations: operations.slice(1)}), false);
  assert.equal(devopsGuruPanel({model: 'codeguruprofiler', operations}), false);
  assert.equal(devopsGuruPanel(undefined), false);
});

test('an empty or 204 body parses to an empty object and failures show the service message', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.throws(() => parseBody('[1]'));
  assert.throws(() => parseBody('null'));
  assert.equal(errorText(400, {Message: 'bad'}), 'bad');
  assert.equal(errorText(400, {message: 'low'}), 'low');
  assert.equal(errorText(403, {}), 'HTTP 403');
});

test('requests name the service and Region and send a body only when there is one', () => {
  const get = guruRequest('ap-northeast-1', 'GET', '/insights/a', undefined);
  assert.deepEqual(get.options.headers, {'X-Simulator-Service': 'devops-guru', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.equal(get.options.body, undefined);
  const put = guruRequest('us-east-1', 'PUT', '/feedback', {InsightFeedback: {Id: 'a'}});
  assert.equal(put.options.headers['Content-Type'], 'application/json');
  assert.equal(put.options.body, '{"InsightFeedback":{"Id":"a"}}');
  assert.equal(collectionPath('AWS_TAGS'), '/resource-collections/AWS_TAGS');
  assert.equal(collectionPath('AWS_TAGS', 'a b'), '/resource-collections/AWS_TAGS?NextToken=a%20b');
});

test('every collection page is read from a tokenless first request and joined', async () => {
  const sent = [];
  const answers = [
    {ResourceCollection: {CloudFormation: {StackNames: ['a', 'b']}}, NextToken: 't1'},
    {ResourceCollection: {CloudFormation: {StackNames: ['c']}}, NextToken: 't2'},
    {ResourceCollection: {CloudFormation: {StackNames: ['d']}}}];
  const {pages, truncated} = await collectPages(async token => {sent.push(token); return answers[sent.length - 1];});
  assert.deepEqual(sent, [undefined, 't1', 't2']);
  assert.equal(truncated, false);
  assert.deepEqual(collectionContent(pages), {stacks: ['a', 'b', 'c', 'd'], key: '', values: []});
  const tags = collectionContent([{ResourceCollection: {Tags: [{AppBoundaryKey: 'Devops-guru-app', TagValues: ['x']}]}}, {ResourceCollection: {Tags: [{AppBoundaryKey: 'Devops-guru-app', TagValues: ['y']}]}}]);
  assert.deepEqual(tags, {stacks: [], key: 'Devops-guru-app', values: ['x', 'y']});
  assert.deepEqual(collectionContent([{ResourceCollection: {Tags: []}}, {}]), {stacks: [], key: '', values: []});
  const bounded = await collectPages(async () => ({NextToken: 'again'}), 3);
  assert.equal(bounded.pages.length, 3);
  assert.equal(bounded.truncated, true);
});

test('typed names are split without blanks or repeats and become one update', () => {
  assert.deepEqual(splitNames(' a, b,,a\nc '), ['a', 'b', 'c']);
  assert.deepEqual(splitNames(''), []);
  assert.deepEqual(collectionUpdate('ADD', 'stacks', ['a'], 'ignored'), {Action: 'ADD', ResourceCollection: {CloudFormation: {StackNames: ['a']}}});
  assert.deepEqual(collectionUpdate('REMOVE', 'tags', [], 'Devops-guru-k'), {Action: 'REMOVE', ResourceCollection: {Tags: [{AppBoundaryKey: 'Devops-guru-k', TagValues: []}]}});
});

test('insight queries take one status filter and carry a token only after the first page', () => {
  assert.deepEqual(insightQuery('REACTIVE', 'ONGOING'), {StatusFilter: {Ongoing: {Type: 'REACTIVE'}}, MaxResults: 20});
  assert.deepEqual(insightQuery('PROACTIVE', 'CLOSED', 't', 5), {StatusFilter: {Closed: {Type: 'PROACTIVE', EndTimeRange: {}}}, MaxResults: 5, NextToken: 't'});
  assert.deepEqual(insightQuery('REACTIVE', 'ANY').StatusFilter, {Any: {Type: 'REACTIVE', StartTimeRange: {FromTime: 0}}});
});

test('rows read epoch-second times and an open insight has no end', () => {
  const rows = insightRows({ReactiveInsights: [{Id: 'r', Name: 'n', Severity: 'HIGH', Status: 'ONGOING', InsightTimeRange: {StartTime: 1793491200.25}}],
    ProactiveInsights: [{Id: 'p', Name: 'm', Severity: 'LOW', Status: 'CLOSED', InsightTimeRange: {StartTime: 0, EndTime: 60}}]});
  assert.deepEqual(rows, [
    {id: 'r', name: 'n', severity: 'HIGH', status: 'ONGOING', start: '2026-11-01T00:00:00.250Z', end: ''},
    {id: 'p', name: 'm', severity: 'LOW', status: 'CLOSED', start: '1970-01-01T00:00:00.000Z', end: '1970-01-01T00:01:00.000Z'}]);
  assert.deepEqual(insightRows({}), []);
  assert.equal(when('2026'), '');
  assert.equal(severityType('HIGH'), 'error');
  assert.equal(severityType('MEDIUM'), 'warning');
  assert.equal(severityType('LOW'), 'info');
  assert.equal(statusType('CLOSED'), 'stopped');
  assert.equal(statusType('ONGOING'), 'in-progress');
});

test('Next twice keeps each returned token at the next page index and Previous returns to the tokenless page', () => {
  let tokens = pageTokens([undefined], 0, 't1');
  assert.deepEqual(tokens, [undefined, 't1']);
  tokens = pageTokens(tokens, 1, 't2');
  assert.deepEqual(tokens, [undefined, 't1', 't2']);
  tokens = pageTokens(tokens, 2, undefined);
  assert.deepEqual(tokens, [undefined, 't1', 't2']);
  // Reloading the first page forgets later tokens it no longer returns.
  assert.deepEqual(pageTokens(tokens, 0, undefined), [undefined]);
  assert.equal(pageTokens(tokens, 0, 't9')[0], undefined);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((ok, fail) => {resolve = ok; reject = fail;});
  return {promise, resolve, reject};
}

test('a slower detail of an earlier selection never replaces the detail of the later one', async () => {
  const pending = {a: deferred(), b: deferred()};
  const signals = {};
  const loader = detailLoader((id, signal) => {signals[id] = signal; return pending[id].promise;});
  const shown = [];
  const first = loader.select('a', detail => shown.push(detail));
  const second = loader.select('b', detail => shown.push(detail));
  assert.equal(signals.a.aborted, true);
  pending.b.resolve({id: 'b'});
  assert.equal(await second, true);
  pending.a.resolve({id: 'a'});
  assert.equal(await first, false);
  assert.deepEqual(shown, [{id: 'b'}]);
  assert.equal(loader.current(), 'b');
});

test('a failure of an abandoned selection is dropped and a failure of the current one is reported', async () => {
  const pending = {a: deferred(), b: deferred()};
  const loader = detailLoader(id => pending[id].promise);
  const first = loader.select('a', () => assert.fail('a applied'));
  const second = loader.select('b', () => assert.fail('b applied'));
  pending.a.reject(Error('aborted'));
  assert.equal(await first, false);
  pending.b.reject(Error('denied'));
  await assert.rejects(second, /denied/);
  // Clearing the selection aborts what is in flight.
  const c = deferred();
  const third = detailLoader(() => c.promise);
  const shown = [];
  const run = third.select('c', d => shown.push(d));
  assert.equal(await third.select(null, () => {}), false);
  c.resolve({id: 'c'});
  assert.equal(await run, false);
  assert.deepEqual(shown, []);
});

test('a write uses the selected id only when the loaded detail belongs to it', () => {
  assert.equal(writeTarget('b', {id: 'b'}), 'b');
  assert.equal(writeTarget('b', {id: 'a'}), null);
  assert.equal(writeTarget('b', null), null);
  assert.equal(writeTarget(null, {id: 'a'}), null);
});
