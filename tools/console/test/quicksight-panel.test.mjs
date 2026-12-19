import assert from 'node:assert/strict';
import test from 'node:test';
import {dashboardDetail, errorMessage, ingestionResult, loadSections, validDataSetId, publishVersion, qsCall, qsPages, quickSightOperations, quickSightPanel, readBody, refreshDataSet, selectionLoader, validId} from '../src/quicksight-panel.mjs';

// A fake request that records calls and answers from a function of the path.
function fake(answer) {
  const calls = [];
  const request = async (path, init) => {
    calls.push({path, init});
    const reply = await answer(path, init, calls.length);
    return {ok: (reply.status ?? 200) < 400, status: reply.status ?? 200, text: async () => reply.text ?? JSON.stringify(reply.body ?? {})};
  };
  return {request, calls};
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((a, b) => { resolve = a; reject = b; });
  return {promise, resolve, reject};
}

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'quicksight', operations: [...quickSightOperations, 'CreateFolder']};
  assert.equal(quickSightPanel(service), true);
  for (const operation of quickSightOperations) assert.equal(quickSightPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(quickSightPanel({...service, model: 'quicksight2'}), false);
  assert.equal(quickSightPanel(undefined), false);
});

test('bodies, errors and identifiers', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('<html>'), {unreadable: true});
  assert.equal(errorMessage(404, readBody('{"Message":"Gone."}')), 'Gone.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  assert.equal(validId('sales-1_a'), true);
  for (const bad of ['', 'a/b', 'a.b', 'x'.repeat(513), undefined]) assert.equal(validId(bad), false, String(bad));
  assert.equal(ingestionResult({RowInfo: {RowsIngested: 3, RowsDropped: 1}}), '3 ingested, 1 dropped');
  assert.equal(ingestionResult({ErrorInfo: {Type: 'S3_MANIFEST_ERROR', Message: 'No.'}}), 'S3_MANIFEST_ERROR: No.');
  assert.equal(ingestionResult({}), '-');
});

test('a call is a REST JSON request of the account in the selected Region, and an empty 204 body is an empty answer', async () => {
  const {request, calls} = fake(() => ({status: 204, text: ''}));
  assert.deepEqual(await qsCall(request, 'ap-northeast-1', '000000000000', 'PUT', '/dashboards/d/versions/2', undefined), {});
  assert.equal(calls[0].path, '/accounts/000000000000/dashboards/d/versions/2');
  assert.equal(calls[0].init.headers['X-Simulator-Service'], 'quicksight');
  assert.equal(calls[0].init.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(calls[0].init.body, undefined);
  const refused = fake(() => ({status: 401, body: {Message: 'Denied.'}}));
  await assert.rejects(qsCall(refused.request, 'us-east-1', '000000000000', 'GET', '/dashboards'), /Denied\./);
  const html = fake(() => ({status: 200, text: '<html>'}));
  await assert.rejects(qsCall(html.request, 'us-east-1', '000000000000', 'GET', '/dashboards'), /HTTP 200/);
});

test('lists follow every NextToken from a tokenless first page', async () => {
  const pages = {'': {DataSources: [{DataSourceId: 'a'}], NextToken: 't1'}, t1: {DataSources: [{DataSourceId: 'b'}], NextToken: 't2'}, t2: {DataSources: [{DataSourceId: 'c'}]}};
  const {request, calls} = fake(path => ({body: pages[new URL(path, 'http://x').searchParams.get('next-token') ?? '']}));
  const items = await qsPages(request, 'us-east-1', '000000000000', '/data-sources', 'DataSources');
  assert.deepEqual(items.map(item => item.DataSourceId), ['a', 'b', 'c']);
  assert.deepEqual(calls.map(call => call.path), ['/accounts/000000000000/data-sources', '/accounts/000000000000/data-sources?next-token=t1', '/accounts/000000000000/data-sources?next-token=t2']);
  const bad = fake(() => ({body: {}}));
  await assert.rejects(qsPages(bad.request, 'us-east-1', '000000000000', '/data-sources', 'DataSources'), /Unexpected/);
  const endless = fake(() => ({body: {DataSources: [], NextToken: 'again'}}));
  await assert.rejects(qsPages(endless.request, 'us-east-1', '000000000000', '/data-sources', 'DataSources'), /did not finish/);
});

test('refresh and publish send the documented requests and refuse bad identifiers', async () => {
  const {request, calls} = fake(() => ({body: {IngestionStatus: 'COMPLETED'}}));
  await refreshDataSet(request, 'us-east-1', '000000000000', 'sales', undefined, 'r1');
  assert.equal(calls[0].path, '/accounts/000000000000/data-sets/sales/ingestions/r1');
  assert.equal(calls[0].init.method, 'PUT');
  assert.deepEqual(JSON.parse(calls[0].init.body), {IngestionType: 'FULL_REFRESH'});
  await assert.rejects(refreshDataSet(request, 'us-east-1', '000000000000', 'a/b'), /Invalid dataset/);
  await publishVersion(request, 'us-east-1', '000000000000', 'd', 2);
  assert.equal(calls[1].path, '/accounts/000000000000/dashboards/d/versions/2');
  await assert.rejects(publishVersion(request, 'us-east-1', '000000000000', 'd', 0), /Invalid dashboard version/);
  await assert.rejects(dashboardDetail(request, 'us-east-1', '000000000000', 'a b'), /Invalid dashboard ID/);
});

test('dashboard detail pages the versions and reads the permissions', async () => {
  const {request} = fake(path => path.endsWith('/permissions') ? {body: {Permissions: [{Principal: 'g', Actions: ['quicksight:DescribeDashboard']}]}}
    : path.includes('next-token') ? {body: {DashboardVersionSummaryList: [{VersionNumber: 2}]}} : {body: {DashboardVersionSummaryList: [{VersionNumber: 1}], NextToken: 'n'}});
  const detail = await dashboardDetail(request, 'us-east-1', '000000000000', 'd');
  assert.deepEqual(detail.versions.map(v => v.VersionNumber), [1, 2]);
  assert.equal(detail.permissions[0].Principal, 'g');
  const broken = fake(path => path.endsWith('/permissions') ? {body: {}} : {body: {DashboardVersionSummaryList: []}});
  await assert.rejects(dashboardDetail(broken.request, 'us-east-1', '000000000000', 'd'), /Unexpected permissions/);
});

test('a new selection drops the previous load, even when the previous answer arrives last', async () => {
  const pending = {a: deferred(), b: deferred()};
  const signals = {};
  const applied = [];
  const loader = selectionLoader((key, signal) => { signals[key] = signal; return pending[key].promise; }, (key, value, error) => applied.push([key, value, error?.message ?? null]));
  const first = loader.select('a');
  const second = loader.select('b');
  assert.equal(signals.a.aborted, true);
  pending.b.resolve('detail of b');
  await second;
  pending.a.resolve('detail of a');
  await first;
  assert.deepEqual(applied, [['a', null, null], ['b', null, null], ['b', 'detail of b', null]]);
  assert.equal(loader.key, 'b');
});

test('a failure of the previous selection never shows under the new one', async () => {
  const pending = {a: deferred(), b: deferred()};
  const applied = [];
  const loader = selectionLoader(key => pending[key].promise, (key, value, error) => applied.push([key, value, error?.message ?? null]));
  const first = loader.select('a');
  const second = loader.select('b');
  pending.a.reject(Error('a failed'));
  await first;
  pending.b.reject(Error('b failed'));
  await second;
  assert.deepEqual(applied, [['a', null, null], ['b', null, null], ['b', null, 'b failed']]);
  loader.select(null);
  assert.deepEqual(applied.at(-1), [null, null, null]);
  loader.stop();
  assert.equal(loader.key, null);
});

test('one list the caller may not read leaves the others loaded and keeps its own error', async () => {
  const result = await loadSections({
    sources: async () => [{DataSourceId: 'a'}],
    sets: async () => { throw Error('Denied.'); },
    dashboards: async () => [],
  });
  assert.deepEqual(result.sources, {items: [{DataSourceId: 'a'}], error: null});
  assert.deepEqual(result.sets, {items: null, error: 'Denied.'});
  assert.deepEqual(result.dashboards, {items: [], error: null});
});

test('a dataset ID with dots or spaces the API accepts can be refreshed', async () => {
  for (const good of ['sales.v1', 'sales v1', 'x'.repeat(96)]) assert.equal(validDataSetId(good), true, good);
  for (const bad of ['', 'a/b', 'a\u0001', 'x'.repeat(97), undefined]) assert.equal(validDataSetId(bad), false, String(bad));
  const {request, calls} = fake(() => ({body: {IngestionStatus: 'COMPLETED'}}));
  await refreshDataSet(request, 'us-east-1', '000000000000', 'sales.v1 x', undefined, 'r1');
  assert.equal(calls[0].path, '/accounts/000000000000/data-sets/sales.v1%20x/ingestions/r1');
});
