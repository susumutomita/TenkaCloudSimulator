import assert from 'node:assert/strict';
import test from 'node:test';
import {AuroraView, auroraClusters, auroraPanel, clusterSnapshots, executeStatement, fieldValue, queryFailure, readJSON, resultTable,
  validSecretArn, validSnapshotName} from '../src/aurora.mjs';

const xml = (action, inner) => `<?xml version="1.0" encoding="UTF-8"?><${action}Response xmlns="http://rds.amazonaws.com/doc/2014-10-31/"><${action}Result>${inner}</${action}Result><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></${action}Response>`;
const cluster = (id, engine = 'aurora-postgresql', members = '') => `<DBCluster><DBClusterIdentifier>${id}</DBClusterIdentifier><DBClusterArn>arn:aws:rds:us-east-1:000000000000:cluster:${id}</DBClusterArn><Engine>${engine}</Engine><EngineVersion>16.4</EngineVersion><Status>available</Status><HttpEndpointEnabled>true</HttpEndpointEnabled><MasterUsername>admin</MasterUsername><DBClusterMembers>${members}</DBClusterMembers></DBCluster>`;
const snapshot = id => `<DBClusterSnapshot><DBClusterSnapshotIdentifier>${id}</DBClusterSnapshotIdentifier><Status>available</Status><PercentProgress>100</PercentProgress><SnapshotCreateTime>2026-12-01T00:00:00.123Z</SnapshotCreateTime></DBClusterSnapshot>`;

// A fake request whose answers the test releases one by one, in any order.
function deferred() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    const form = path === '/' ? Object.fromEntries(new URLSearchParams(init.body)) : JSON.parse(init.body);
    init.signal?.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
    pending.push({path, form, headers: init.headers,
      answer: (body, status = 200, type = '') => resolve({ok: status < 400, status, headers: {get: name => name === 'x-amzn-errortype' ? type : null}, text: async () => body})});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));

test('the panel needs the rds-data model and ExecuteStatement', () => {
  assert.equal(auroraPanel({model: 'rds-data', operations: ['ExecuteStatement']}), true);
  assert.equal(auroraPanel({model: 'rds-data', operations: []}), false);
  assert.equal(auroraPanel({model: 'rds', operations: ['ExecuteStatement']}), false);
  assert.equal(auroraPanel(undefined), false);
});

test('identifiers and secret ARNs follow the documented rules', () => {
  for (const good of ['a', 'snap-1', 'A'.repeat(63)]) assert.equal(validSnapshotName(good), true, good);
  for (const bad of ['', '1a', 'a-', 'a--b', 'a_b', 'a'.repeat(64)]) assert.equal(validSnapshotName(bad), false, bad);
  assert.equal(validSecretArn('arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf'), true);
  assert.equal(validSecretArn('db-AbCdEf'), false);
  assert.equal(validSecretArn('arn:aws:secretsmanager:us-east-1:000000000000:secret:' + 'x'.repeat(60)), false);
});

test('the cluster list follows every Marker and keeps only Aurora engines', async () => {
  const {request, pending} = deferred();
  const listed = auroraClusters(request, 'us-east-1');
  await tick();
  assert.equal(pending[0].form.Action, 'DescribeDBClusters');
  assert.equal(pending[0].form.Marker, undefined);
  assert.equal(pending[0].headers['X-Simulator-Service'], 'rds');
  pending[0].answer(xml('DescribeDBClusters', `<DBClusters>${cluster('a', 'aurora-mysql', '<DBClusterMember><DBInstanceIdentifier>a-1</DBInstanceIdentifier><IsClusterWriter>true</IsClusterWriter></DBClusterMember>')}${cluster('m', 'mysql')}</DBClusters><Marker>m1</Marker>`));
  await tick();
  assert.equal(pending[1].form.Marker, 'm1');
  pending[1].answer(xml('DescribeDBClusters', `<DBClusters>${cluster('b')}</DBClusters><Marker>m2</Marker>`));
  await tick();
  assert.equal(pending[2].form.Marker, 'm2');
  pending[2].answer(xml('DescribeDBClusters', `<DBClusters>${cluster('c')}</DBClusters>`));
  const rows = await listed;
  assert.deepEqual(rows.map(row => row.id), ['a', 'b', 'c']);
  assert.deepEqual(rows[0].members, [{id: 'a-1', writer: true}]);
  assert.equal(rows[1].dataApi, true);
});

test('errors carry the code and message of the service', async () => {
  assert.equal(queryFailure(400, '<ErrorResponse><Error><Code>InvalidDBClusterStateFault</Code><Message>busy</Message></Error></ErrorResponse>'), 'InvalidDBClusterStateFault: busy');
  assert.equal(queryFailure(502, ''), 'HTTP 502');
  assert.deepEqual(readJSON(''), {});
  assert.deepEqual(readJSON('[1]'), {unreadable: true});
  assert.deepEqual(readJSON('{'), {unreadable: true});
  const {request, pending} = deferred();
  const failed = executeStatement(request, 'us-east-1', {sql: 'x'});
  await tick();
  pending[0].answer('{"message":"syntax error at or near \\"x\\""}', 400, 'DatabaseErrorException:http://internal');
  await assert.rejects(failed, /DatabaseErrorException: syntax error/);
  const empty = executeStatement(request, 'us-east-1', {sql: 'x'});
  await tick();
  pending[1].answer('', 504);
  await assert.rejects(empty, /HTTP 504/);
  const snapshots = clusterSnapshots(request, 'us-east-1', 'a');
  await tick();
  pending[2].answer('<ErrorResponse><Error><Code>AccessDenied</Code><Message>no</Message></Error></ErrorResponse>', 403);
  await assert.rejects(snapshots, /AccessDenied: no/);
});

test('results render every field kind and the update count', () => {
  assert.equal(fieldValue({isNull: true}), 'NULL');
  assert.equal(fieldValue({longValue: -5}), '-5');
  assert.equal(fieldValue({booleanValue: false}), 'false');
  assert.equal(fieldValue({stringValue: ''}), '');
  assert.equal(fieldValue(undefined), 'NULL');
  assert.deepEqual(resultTable({numberOfRecordsUpdated: 2}), {columns: [], rows: [], updated: 2});
  assert.deepEqual(resultTable({records: [[{longValue: 1}, {stringValue: 'a'}]], columnMetadata: [{label: 'id'}, {label: 'name'}], numberOfRecordsUpdated: 0}),
    {columns: ['id', 'name'], rows: [['1', 'a']], updated: 0});
  assert.deepEqual(resultTable({records: [[{longValue: 1}]]}).columns, ['column 1']);
  assert.deepEqual(resultTable({records: [], columnMetadata: [{label: 'id'}]}), {columns: ['id'], rows: [], updated: 0});
});

async function loaded() {
  const {request, pending} = deferred();
  const states = [];
  const view = new AuroraView(request, 'us-east-1', state => states.push(state));
  const load = view.load();
  await tick();
  pending[0].answer(xml('DescribeDBClusters', `<DBClusters>${cluster('a')}${cluster('b')}</DBClusters>`));
  await load;
  return {view, pending, states};
}

test('a selection change drops the snapshots that arrive for the previous cluster', async () => {
  const {view, pending} = await loaded();
  const first = view.select('a');
  await tick();
  const second = view.select('b');
  await tick();
  assert.equal(pending[2].form.DBClusterIdentifier, 'b');
  pending[2].answer(xml('DescribeDBClusterSnapshots', `<DBClusterSnapshots>${snapshot('b-snap')}</DBClusterSnapshots>`));
  await second;
  await first;
  assert.equal(view.state.selected, 'b');
  assert.deepEqual(view.state.snapshots.map(row => row.id), ['b-snap']);
  assert.equal(view.state.snapshotError, null);
});

test('a statement answer for a cluster that is no longer selected is not shown', async () => {
  const {view, pending} = await loaded();
  const select = view.select('a');
  await tick();
  pending[1].answer(xml('DescribeDBClusterSnapshots', '<DBClusterSnapshots/>'));
  await select;
  const run = view.run('arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf', 'SELECT * FROM t');
  await tick();
  assert.equal(pending[2].path, '/Execute');
  assert.equal(pending[2].form.resourceArn, 'arn:aws:rds:us-east-1:000000000000:cluster:a');
  assert.equal(pending[2].form.includeResultMetadata, true);
  const other = view.select('b');
  await tick();
  pending[2].answer(JSON.stringify({records: [[{longValue: 1}]], numberOfRecordsUpdated: 0}));
  await run;
  assert.equal(view.state.result, null);
  pending[3].answer(xml('DescribeDBClusterSnapshots', '<DBClusterSnapshots/>'));
  await other;
  assert.deepEqual(view.state.snapshots, []);
  assert.equal(view.state.running, false);
});

test('statements, snapshots and their failures keep separate errors', async () => {
  const {view, pending} = await loaded();
  const select = view.select('a');
  await tick();
  pending[1].answer(xml('DescribeDBClusterSnapshots', `<DBClusterSnapshots>${snapshot('s1')}</DBClusterSnapshots><Marker>next</Marker>`));
  await tick();
  assert.equal(pending[2].form.Marker, 'next');
  pending[2].answer(xml('DescribeDBClusterSnapshots', `<DBClusterSnapshots>${snapshot('s2')}</DBClusterSnapshots>`));
  await select;
  assert.deepEqual(view.state.snapshots.map(row => row.id), ['s1', 's2']);
  const failing = view.run('arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf', 'bad');
  await tick();
  pending[3].answer('{"message":"syntax error"}', 400, 'DatabaseErrorException');
  await failing;
  assert.match(view.state.sqlError, /DatabaseErrorException: syntax error/);
  const snap = view.snapshot('s3');
  await tick();
  assert.equal(pending[4].form.Action, 'CreateDBClusterSnapshot');
  assert.equal(pending[4].form.DBClusterIdentifier, 'a');
  pending[4].answer(xml('CreateDBClusterSnapshot', '<DBClusterSnapshot><DBClusterSnapshotIdentifier>s3</DBClusterSnapshotIdentifier></DBClusterSnapshot>'));
  await tick();
  pending[5].answer(xml('DescribeDBClusterSnapshots', `<DBClusterSnapshots>${snapshot('s3')}</DBClusterSnapshots>`));
  await snap;
  assert.match(view.state.sqlError, /syntax error/, 'a later success does not hide the statement failure');
  assert.equal(view.state.snapshotMessage, 's3');
  assert.deepEqual(view.state.snapshots.map(row => row.id), ['s3']);
  const refused = view.snapshot('s4');
  await tick();
  pending[6].answer('<ErrorResponse><Error><Code>InvalidDBClusterStateFault</Code><Message>creating</Message></Error></ErrorResponse>', 400);
  await refused;
  assert.equal(view.state.snapshotRequestError, 'InvalidDBClusterStateFault: creating');
  assert.equal(view.state.snapshotting, false);
  await view.snapshot('bad--name');
  assert.equal(pending.length, 7, 'an invalid identifier is not sent');
  const ok = view.run('arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf', 'INSERT INTO t VALUES (1)');
  await tick();
  pending[7].answer('{"numberOfRecordsUpdated":1}');
  await ok;
  assert.deepEqual(view.state.result, {columns: [], rows: [], updated: 1});
  assert.equal(view.state.sqlError, null);
});

test('a failed cluster list is reported and disposal silences later answers', async () => {
  const {request, pending} = deferred();
  const states = [];
  const view = new AuroraView(request, 'us-east-1', state => states.push(state));
  const load = view.load();
  await tick();
  pending[0].answer('', 500);
  await load;
  assert.deepEqual(view.state.clusters, []);
  assert.equal(view.state.listError, 'HTTP 500');
  await view.run('x', 'SELECT 1');
  assert.equal(pending.length, 1, 'no statement without a selected cluster');
  const reload = view.load();
  await tick();
  const count = states.length;
  view.dispose();
  await reload;
  assert.equal(states.length, count);
});
