import assert from 'node:assert/strict';
import test from 'node:test';
import {collectPages, executeInput, executeProblem, fieldText, latestOnly, listInput, loadDetail, parseBody, PAGE_LIMIT, resultTable, statementRows, targetFor} from '../src/redshift-data.mjs';

const form = {cluster: 'app-wh', database: 'dev', dbUser: 'dbadmin', name: '', sql: 'SELECT 1'};

test('targets use the RedshiftData JSON prefix and an empty or 204 body is an empty object', () => {
  assert.equal(targetFor('ListStatements'), 'RedshiftData.ListStatements');
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  '), {});
  assert.deepEqual(parseBody('{"Id":"x"}'), {Id: 'x'});
});

test('the statement list follows NextToken from a tokenless first page through two further pages', async () => {
  const sent = [];
  const pages = {'': {Statements: [{Id: 'a'}], NextToken: 't1'}, t1: {Statements: [{Id: 'b'}], NextToken: 't2'}, t2: {Statements: [{Id: 'c'}]}};
  const result = await collectPages(async token => { const input = listInput(token); sent.push(input); return pages[token || '']; }, r => r.Statements);
  assert.deepEqual(result.items.map(s => s.Id), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(sent, [{Status: 'ALL', MaxResults: 100}, {Status: 'ALL', MaxResults: 100, NextToken: 't1'}, {Status: 'ALL', MaxResults: 100, NextToken: 't2'}]);
});

test('the statement list says it is truncated instead of looking complete', async () => {
  let calls = 0;
  const result = await collectPages(async () => { calls++; return {Statements: [{Id: String(calls)}], NextToken: 'more'}; }, r => r.Statements);
  assert.equal(calls, PAGE_LIMIT);
  assert.equal(result.truncated, true);
});

test('rows keep the listed members', () => {
  assert.deepEqual(statementRows([{Id: 'a', Status: 'FAILED', QueryString: 'SELECT 1', CreatedAt: 1.5, StatementName: 'n'}, {Id: 'b', Status: 'FINISHED'}]),
    [{id: 'a', name: 'n', status: 'FAILED', query: 'SELECT 1', created: 1.5}, {id: 'b', name: '', status: 'FINISHED', query: '', created: 0}]);
});

test('the run form refuses what ExecuteStatement would refuse and sends only filled members', () => {
  assert.equal(executeProblem(form), '');
  assert.deepEqual(executeInput(form), {ClusterIdentifier: 'app-wh', Database: 'dev', DbUser: 'dbadmin', Sql: 'SELECT 1'});
  assert.equal(executeInput({...form, name: 'probe'}).StatementName, 'probe');
  for (const [key, value, want] of [['cluster', 'App', 'cluster'], ['cluster', 'a--b', 'cluster'], ['cluster', 'a'.repeat(64), 'cluster'], ['cluster', '', 'cluster'],
    ['database', '', 'database'], ['database', 'd\u0000', 'database'], ['dbUser', '', 'dbUser'], ['dbUser', 'a\nb', 'dbUser'],
    ['name', 'a\u0001', 'name'], ['name', 'n'.repeat(2049), 'name'], ['sql', '  ', 'sql'], ['sql', 'SELECT\u00001', 'sql']]) {
    assert.equal(executeProblem({...form, [key]: value}), want, key + '=' + JSON.stringify(value));
  }
  assert.equal(executeProblem({...form, cluster: 'a'.repeat(63), name: 'n'.repeat(2048), sql: 'SELECT\n\t1'}), '');
});

test('the documented SELECT 1 result renders as one int4 column', () => {
  const table = resultTable({ColumnMetadata: [{label: '?column?', name: '?column?', typeName: 'int4'}, {name: 'answer', typeName: 'int4'}],
    Records: [[{longValue: 1}, {longValue: -42}]], TotalNumRows: 1});
  assert.deepEqual(table.columns, [{id: 'c0', name: '?column?', type: 'int4'}, {id: 'c1', name: 'answer', type: 'int4'}]);
  assert.deepEqual(table.rows, [{key: 'r0', c0: '1', c1: '-42'}]);
  assert.equal(fieldText({isNull: true}), 'NULL');
  assert.equal(fieldText({booleanValue: false}), 'false');
  assert.deepEqual(resultTable({}), {columns: [], rows: []});
});

test('a finished statement loads its result and a failed one does not ask for it', async () => {
  const calls = [];
  const call = async (operation, input) => {
    calls.push(operation + ' ' + input.Id);
    if (operation === 'DescribeStatement') return input.Id === 'ok' ? {Status: 'FINISHED', HasResultSet: true} : {Status: 'FAILED', HasResultSet: false, Error: 'database "x" does not exist'};
    return {ColumnMetadata: [{name: '?column?', typeName: 'int4'}], Records: [[{longValue: 1}]]};
  };
  const ok = await loadDetail(call, 'ok');
  assert.deepEqual(ok.table.rows, [{key: 'r0', c0: '1'}]);
  const failed = await loadDetail(call, 'bad');
  assert.equal(failed.table, null);
  assert.deepEqual(calls, ['DescribeStatement ok', 'GetStatementResult ok', 'DescribeStatement bad']);
});

test('the detail of a statement selected earlier is dropped when it answers after a later selection', async () => {
  const guard = latestOnly();
  const shown = [];
  let releaseFirst;
  const first = new Promise(resolve => { releaseFirst = resolve; });
  const call = async (operation, input) => {
    if (operation === 'DescribeStatement' && input.Id === 'old') await first;
    return operation === 'DescribeStatement' ? {Id: input.Id, Status: 'FAILED'} : {};
  };
  const load = async id => {
    const ticket = guard.begin();
    const detail = await loadDetail(call, id);
    if (guard.current(ticket)) shown.push(detail.description.Id);
  };
  const old = load('old');
  await load('new');
  releaseFirst();
  await old;
  assert.deepEqual(shown, ['new']);
  const ticket = guard.begin();
  guard.cancel();
  assert.equal(guard.current(ticket), false, 'clearing the selection drops a pending load');
});
