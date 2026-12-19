import test from 'node:test';
import assert from 'node:assert/strict';
import {PAGE_SIZE, call, createQueries, executionRow, parseBody, resultTable, startBody, when} from '../src/athena-queries.mjs';

const reply = (status, body) => ({ok: status < 300, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)});
const execution = (id, state, extra = {}) => ({QueryExecution: {QueryExecutionId: id, Query: 'SELECT 1', WorkGroup: 'wg', Status: {State: state, SubmissionDateTime: Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000, ...extra}}});

// A fake API whose answers are given per call; a function answer may return a promise the test resolves later.
function fakeAPI(answer) {
  const calls = [];
  const request = async (path, options) => {
    const operation = options.headers['X-Amz-Target'].split('.')[1], input = JSON.parse(options.body);
    calls.push({operation, input, region: options.headers['X-Simulator-Region'], signal: options.signal});
    const result = await answer(operation, input, options.signal);
    if (options.signal?.aborted) { const error = Error('aborted'); error.name = 'AbortError'; throw error; }
    return result;
  };
  return {calls, request};
}
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return {promise, resolve}; };
const settle = () => new Promise(resolve => setTimeout(resolve, 0));

test('call sends the JSON 1.1 target and reads errors, an empty error body and an empty success body', async () => {
  const api = fakeAPI(operation => operation === 'StopQueryExecution' ? reply(200, '') : operation === 'GetQueryResults' ? reply(400, {__type: 'InvalidRequestException', Message: 'not finished'}) : reply(500, ''));
  assert.deepEqual(await call(api.request, 'ap-northeast-1', 'StopQueryExecution', {QueryExecutionId: 'a'}), {});
  assert.equal(api.calls[0].region, 'ap-northeast-1');
  await assert.rejects(call(api.request, 'us-east-1', 'GetQueryResults', {}), /not finished/);
  await assert.rejects(call(api.request, 'us-east-1', 'GetQueryExecution', {}), /HTTP 500/);
  assert.deepEqual(parseBody('  '), {});
});

test('startBody needs a shown workgroup and a statement', () => {
  assert.deepEqual(startBody('wg', 'SELECT 1').body, {WorkGroup: 'wg', QueryString: 'SELECT 1'});
  assert.ok(startBody('', 'SELECT 1').error);
  assert.ok(startBody('has space', 'SELECT 1').error);
  assert.ok(startBody('wg', ' \n').error);
});

test('timestamps are epoch seconds and the header row is not a data row', () => {
  assert.equal(when(Date.UTC(2026, 10, 6, 12, 0, 2, 123) / 1000), '2026-11-06T12:00:02.123Z');
  assert.equal(when(undefined), '');
  assert.equal(when('2026-11-06T12:00:00Z'), '');
  assert.deepEqual(executionRow(execution('a', 'FAILED', {StateChangeReason: 'TABLE_NOT_FOUND'}).QueryExecution),
    {id: 'a', state: 'FAILED', submitted: '2026-11-06T12:00:00.123Z', completed: '', reason: 'TABLE_NOT_FOUND', query: 'SELECT 1'});
  const data = (...cells) => ({Data: cells.map(VarCharValue => ({VarCharValue}))});
  const pages = [{ResultSet: {Rows: [data('product', 'quantity'), data('mouse', '7')], ResultSetMetadata: {ColumnInfo: [{Name: 'product'}, {Name: 'quantity'}]}}}, {ResultSet: {Rows: [data('keyboard', '3')]}}];
  assert.deepEqual(resultTable(pages), {columns: ['product', 'quantity'], rows: [['mouse', '7'], ['keyboard', '3']]});
  assert.deepEqual(resultTable([{ResultSet: {Rows: [data('product')], ResultSetMetadata: {ColumnInfo: [{Name: 'product'}]}}}]), {columns: ['product'], rows: []});
});

test('the list shows what ListQueryExecutions returns, follows NextToken forward twice and back, and keeps the first page tokenless', async () => {
  const pages = {undefined: {QueryExecutionIds: ['a', 'b'], NextToken: 't1'}, t1: {QueryExecutionIds: ['c'], NextToken: 't2'}, t2: {QueryExecutionIds: ['d']}};
  const api = fakeAPI((operation, input) => operation === 'ListQueryExecutions' ? reply(200, pages[input.NextToken]) : reply(200, execution(input.QueryExecutionId, 'SUCCEEDED')));
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.showGroup('wg');
  assert.deepEqual(queries.snapshot().list.items.map(r => r.id + ':' + r.state), ['a:SUCCEEDED', 'b:SUCCEEDED']);
  assert.deepEqual(api.calls[0].input, {WorkGroup: 'wg', MaxResults: PAGE_SIZE});
  await queries.next();
  await queries.next();
  assert.deepEqual(queries.snapshot().list.items.map(r => r.id), ['d']);
  assert.equal(queries.snapshot().list.page, 2);
  await queries.next();
  assert.equal(queries.snapshot().list.page, 2, 'there is no page after the last token');
  await queries.previous();
  assert.deepEqual(queries.snapshot().list.items.map(r => r.id), ['c']);
  await queries.previous();
  await queries.previous();
  const lists = api.calls.filter(c => c.operation === 'ListQueryExecutions').map(c => c.input.NextToken);
  assert.deepEqual(lists, [undefined, 't1', 't2', 't1', undefined]);
  await queries.refresh();
  assert.deepEqual(queries.snapshot().list.items.map(r => r.id), ['a', 'b']);
});

test('opening a succeeded execution reads every result page; an unfinished one reads no results', async () => {
  const data = (...cells) => ({Data: cells.map(VarCharValue => ({VarCharValue}))});
  let state = 'RUNNING';
  const api = fakeAPI((operation, input) => {
    if (operation === 'GetQueryExecution') return reply(200, execution(input.QueryExecutionId, state));
    if (operation === 'GetQueryResults') return reply(200, input.NextToken ? {ResultSet: {Rows: [data('2')]}} : {NextToken: 'more', ResultSet: {Rows: [data('n'), data('1')], ResultSetMetadata: {ColumnInfo: [{Name: 'n'}]}}});
    return reply(200, {QueryExecutionIds: []});
  });
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.open('a');
  assert.equal(queries.snapshot().detail.table, null);
  assert.equal(api.calls.filter(c => c.operation === 'GetQueryResults').length, 0);
  state = 'SUCCEEDED';
  await queries.open('a');
  assert.deepEqual(queries.snapshot().detail.table, {columns: ['n'], rows: [['1'], ['2']]});
  assert.deepEqual(api.calls.filter(c => c.operation === 'GetQueryResults').map(c => c.input.NextToken), [undefined, 'more']);
});

test('a list answer for the previous workgroup that resolves last is dropped, and its opened execution is cleared', async () => {
  const slow = deferred();
  const api = fakeAPI((operation, input) => {
    if (operation === 'ListQueryExecutions') return input.WorkGroup === 'old' ? slow.promise : reply(200, {QueryExecutionIds: ['new-1']});
    return reply(200, execution(input.QueryExecutionId, 'SUCCEEDED'));
  });
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.showGroup('first');
  await queries.open('new-1');
  assert.equal(queries.snapshot().detail.id, 'new-1');
  const old = queries.showGroup('old');
  assert.equal(queries.snapshot().detail.id, '', 'changing the workgroup clears the opened execution at once');
  assert.deepEqual(queries.snapshot().list.items, []);
  const current = queries.showGroup('wg');
  assert.ok(api.calls.find(c => c.input.WorkGroup === 'old').signal.aborted, 'the load for the previous workgroup is aborted');
  await current;
  slow.resolve(reply(200, {QueryExecutionIds: ['old-1']}));
  await old;
  await settle();
  const view = queries.snapshot();
  assert.equal(view.group, 'wg');
  assert.deepEqual(view.list.items.map(r => r.id), ['new-1']);
  assert.equal(view.list.error, '');
});

test('a list failure for the previous workgroup never replaces the current list', async () => {
  const slow = deferred();
  const api = fakeAPI((operation, input) => {
    if (operation === 'ListQueryExecutions') return input.WorkGroup === 'old' ? slow.promise : reply(200, {QueryExecutionIds: []});
    return reply(200, execution(input.QueryExecutionId, 'QUEUED'));
  });
  // The fake ignores the abort signal here, as a server that already answered would.
  const request = (path, options) => api.request(path, {...options, signal: undefined});
  const queries = createQueries({request, region: 'us-east-1'});
  const old = queries.showGroup('old');
  await queries.showGroup('wg');
  slow.resolve(reply(400, {Message: 'WorkGroup old is not found.'}));
  await old;
  assert.equal(queries.snapshot().list.error, '');
  assert.equal(queries.snapshot().group, 'wg');
});

test('opening another execution drops the answer for the first one when it resolves last', async () => {
  const slow = deferred();
  const api = fakeAPI((operation, input) => input.QueryExecutionId === 'first' ? slow.promise : reply(200, execution(input.QueryExecutionId, 'QUEUED')));
  const request = (path, options) => api.request(path, {...options, signal: undefined});
  const queries = createQueries({request, region: 'us-east-1'});
  const first = queries.open('first');
  assert.equal(queries.snapshot().detail.execution, null, 'the previous detail is cleared while the next loads');
  await queries.open('second');
  slow.resolve(reply(200, execution('first', 'SUCCEEDED')));
  await first;
  assert.equal(queries.snapshot().detail.id, 'second');
  assert.equal(queries.snapshot().detail.execution.state, 'QUEUED');
});

test('each section keeps its own error: a start success or a later list never hides a detail failure', async () => {
  let listFails = false;
  const api = fakeAPI((operation, input) => {
    if (operation === 'GetQueryExecution' && input.QueryExecutionId === 'broken') return reply(500, {Message: 'damaged row'});
    if (operation === 'ListQueryExecutions') return listFails ? reply(400, {Message: 'list refused'}) : reply(200, {QueryExecutionIds: []});
    if (operation === 'StartQueryExecution') return input.QueryString.includes('SHOW') ? reply(400, {Message: 'not supported'}) : reply(200, {QueryExecutionId: 'new'});
    return reply(200, execution(input.QueryExecutionId, 'QUEUED'));
  });
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.showGroup('wg');
  await queries.open('broken');
  assert.equal(queries.snapshot().detail.error, 'damaged row');
  await queries.start('SELECT 1');
  let view = queries.snapshot();
  assert.equal(view.start.message, 'new');
  assert.equal(view.detail.error, 'damaged row', 'a start success must not hide the detail failure');
  listFails = true;
  await queries.refresh();
  view = queries.snapshot();
  assert.equal(view.list.error, 'list refused');
  assert.equal(view.detail.error, 'damaged row');
  assert.equal(view.start.message, 'new', 'a list failure must not erase the start result');
  await queries.start('SHOW TABLES');
  view = queries.snapshot();
  assert.equal(view.start.error, 'not supported');
  assert.equal(view.list.error, 'list refused', 'a start failure must not clear the list failure');
  await queries.start('');
  assert.equal(queries.snapshot().start.error, 'Enter a SELECT statement.');
  assert.equal(api.calls.filter(c => c.operation === 'StartQueryExecution').length, 2);
});

test('a start runs in the workgroup shown when it was pressed and is not reported in another one', async () => {
  const slow = deferred();
  const api = fakeAPI(operation => operation === 'StartQueryExecution' ? slow.promise : reply(200, {QueryExecutionIds: []}));
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.showGroup('first');
  const starting = queries.start('SELECT 1');
  await queries.start('SELECT 2');
  await queries.showGroup('second');
  slow.resolve(reply(200, {QueryExecutionId: 'in-first'}));
  await starting;
  const starts = api.calls.filter(c => c.operation === 'StartQueryExecution');
  assert.deepEqual(starts.map(c => c.input), [{WorkGroup: 'first', QueryString: 'SELECT 1'}], 'one start, in the workgroup that was shown');
  assert.deepEqual(queries.snapshot().start, {error: '', message: '', busy: false});
  assert.equal(queries.snapshot().group, 'second');
});

test('stop names the opened execution, accepts the empty answer and reloads it; its failure stays beside the detail', async () => {
  let state = 'RUNNING', stopStatus = 200;
  const api = fakeAPI((operation, input) => {
    if (operation === 'StopQueryExecution') { if (stopStatus === 200) state = 'CANCELLED'; return reply(stopStatus, stopStatus === 200 ? '' : {Message: 'stop refused'}); }
    if (operation === 'ListQueryExecutions') return reply(200, {QueryExecutionIds: ['a']});
    return reply(200, execution(input.QueryExecutionId, state));
  });
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.stop();
  assert.equal(api.calls.length, 0, 'nothing is opened, so nothing is stopped');
  await queries.showGroup('wg');
  await queries.open('a');
  stopStatus = 403;
  await queries.stop();
  assert.equal(queries.snapshot().stop.error, 'stop refused');
  assert.equal(queries.snapshot().detail.execution.state, 'RUNNING');
  stopStatus = 200;
  await queries.stop();
  const view = queries.snapshot();
  assert.deepEqual(api.calls.filter(c => c.operation === 'StopQueryExecution').map(c => c.input), [{QueryExecutionId: 'a'}, {QueryExecutionId: 'a'}]);
  assert.equal(view.detail.execution.state, 'CANCELLED');
  assert.equal(view.list.items[0].state, 'CANCELLED');
  assert.equal(view.stop.error, '');
});

test('an invalid workgroup name is refused without a request, and dispose aborts what is in flight', async () => {
  const slow = deferred();
  const api = fakeAPI(() => slow.promise);
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.showGroup('has space');
  assert.equal(api.calls.length, 0);
  assert.match(queries.snapshot().list.error, /workgroup name/);
  await queries.refresh();
  assert.equal(api.calls.length, 0);
  const loading = queries.showGroup('wg');
  queries.dispose();
  assert.ok(api.calls[0].signal.aborted);
  slow.resolve(reply(200, {QueryExecutionIds: ['late']}));
  await loading;
  assert.deepEqual(queries.snapshot().list.items, []);
});

test('list IDs and completed execution metadata survive separate detail and result failures', async () => {
  const api = fakeAPI((operation, input) => {
    if (operation === 'ListQueryExecutions') return reply(200, {QueryExecutionIds: ['restricted', 'expired']});
    if (operation === 'GetQueryResults') return reply(400, {Message: 'expired results'});
    if (input.QueryExecutionId === 'restricted') return reply(403, {Message: 'access denied'});
    return reply(200, execution('expired', 'SUCCEEDED'));
  });
  const queries = createQueries({request: api.request, region: 'us-east-1'});
  await queries.showGroup('wg');
  const {items} = queries.snapshot().list;
  assert.deepEqual(items.map(item => item.id), ['restricted', 'expired']);
  assert.equal(items[0].error, 'access denied');
  assert.equal(items[1].state, 'SUCCEEDED');
  await queries.open('expired');
  const {detail} = queries.snapshot();
  assert.equal(detail.execution.state, 'SUCCEEDED');
  assert.equal(detail.table, null);
  assert.equal(detail.error, 'expired results');
});
