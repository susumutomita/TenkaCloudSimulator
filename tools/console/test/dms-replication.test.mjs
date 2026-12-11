import assert from 'node:assert/strict';
import {test} from 'node:test';
import {currentToken, dmsCall, dmsPage, dmsRequest, dmsTime, endpointRow, firstPager, latestOnly, nextPager, parseBody, previousPager,
  replicationRow, startInput, startTypes, tableRow, taskRow} from '../src/dms-replication.mjs';

const respond = (status, text) => async () => ({ok: status < 400, status, text: async () => text});

test('an operation is sent as the signed JSON 1.1 target with its Region', () => {
  const {path, options} = dmsRequest('DescribeEndpoints', 'ap-northeast-1', {MaxRecords: 20});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AmazonDMSv20160101.DescribeEndpoints');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(options.body, '{"MaxRecords":20}');
  assert.throws(() => dmsRequest('DeleteEndpoint', 'us-east-1', {}));
});

test('an empty or 204 body is an empty object and a failure carries the code', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.throws(() => parseBody('[1]'));
  assert.deepEqual(await dmsCall(respond(204, ''), 'us-east-1', 'StartReplication', {}), {});
  await assert.rejects(dmsCall(respond(400, '{"__type":"InvalidResourceStateFault","message":"not running"}'), 'us-east-1', 'StartReplication', {}),
    error => error.message === 'not running' && error.code === 'InvalidResourceStateFault');
  await assert.rejects(dmsCall(respond(500, ''), 'us-east-1', 'StartReplication', {}), /HTTP 500/);
});

test('a list that matches nothing is an empty first page, but a missing resource stays an error', async () => {
  const notFound = respond(400, '{"__type":"ResourceNotFoundFault","message":"No Endpoints found matching provided filters."}');
  assert.deepEqual(await dmsPage(notFound, 'us-east-1', 'DescribeEndpoints', 'Endpoints'), {items: [], marker: undefined});
  await assert.rejects(dmsPage(notFound, 'us-east-1', 'DescribeEndpoints', 'Endpoints', 'm1'), /No Endpoints/);
  await assert.rejects(dmsPage(notFound, 'us-east-1', 'DescribeTableStatistics', 'TableStatistics', undefined, undefined, {ReplicationTaskArn: 'arn'}), /No Endpoints/);
  await assert.rejects(dmsPage(respond(200, '{}'), 'us-east-1', 'DescribeEndpoints', 'Endpoints'), /Invalid DMS list response/);
});

test('Next twice and Previous follow the stored markers from a tokenless first page', async () => {
  const sent = [];
  const pages = {'': {Endpoints: [{EndpointArn: 'a'}], Marker: 'm1'}, m1: {Endpoints: [{EndpointArn: 'b'}], Marker: 'm2'}, m2: {Endpoints: [{EndpointArn: 'c'}]}};
  const request = async (_, options) => {
    const input = JSON.parse(options.body);
    sent.push(input.Marker);
    return {ok: true, status: 200, text: async () => JSON.stringify(pages[input.Marker ?? ''])};
  };
  let pager = firstPager();
  let page = await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  pager = nextPager(pager, page.marker);
  page = await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  pager = nextPager(pager, page.marker);
  page = await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  assert.deepEqual(page, {items: [{EndpointArn: 'c'}], marker: undefined});
  assert.equal(nextPager(pager, page.marker), pager);
  pager = previousPager(pager);
  await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  assert.deepEqual(sent, [undefined, 'm1', 'm2', 'm1']);
  assert.deepEqual(previousPager(firstPager()), firstPager());
});

test('a response for an earlier selection that resolves last is dropped', async () => {
  const latest = latestOnly();
  const applied = [];
  let releaseFirst;
  const first = new Promise(resolve => { releaseFirst = resolve; });
  const isFirstCurrent = latest.begin();
  const load = first.then(value => { if (isFirstCurrent()) applied.push(value); });
  const isSecondCurrent = latest.begin();
  if (isSecondCurrent()) applied.push('task-b');
  releaseFirst('task-a');
  await load;
  assert.deepEqual(applied, ['task-b']);
});

test('rows map wire timestamps in epoch seconds and keep the status', () => {
  const at = Date.UTC(2026, 11, 1, 12, 0, 0, 123) / 1000;
  assert.equal(dmsTime(at), '2026-12-01T12:00:00.123Z');
  assert.equal(dmsTime('2026-12-01'), '');
  const task = taskRow({ReplicationTaskArn: 'arn:t', ReplicationTaskIdentifier: 'load', Status: 'stopped', ReplicationTaskStartDate: at,
    StopReason: 'Stop Reason FULL_LOAD_ONLY_FINISHED', ReplicationTaskStats: {FullLoadProgressPercent: 50, TablesLoaded: 1, TablesErrored: 1}});
  assert.deepEqual([task.status, task.progress, task.loaded, task.errored, task.ran, task.started], ['stopped', '50%', 1, 1, true, '2026-12-01T12:00:00.123Z']);
  assert.equal(taskRow({ReplicationTaskArn: 'arn:t', Status: 'ready'}).ran, false);
  const replication = replicationRow({ReplicationConfigArn: 'arn:c', Status: 'failed', FailureMessages: ['a', 'b']});
  assert.deepEqual([replication.failure, replication.ran], ['a b', true]);
  assert.equal(replicationRow({ReplicationConfigArn: 'arn:c', Status: 'created'}).ran, false);
  assert.equal(endpointRow({EndpointArn: 'e', S3Settings: {BucketName: 'b', BucketFolder: '/out/'}}).location, 's3://b/out/');
  assert.equal(endpointRow({EndpointArn: 'e', S3Settings: {BucketName: 'b'}}).location, 's3://b/');
  const table = tableRow({SchemaName: 'hr', TableName: 'dept', TableState: 'Table error', FullLoadRows: 0, FullLoadStartTime: at});
  assert.deepEqual([table.id, table.state, table.rows, table.started, table.ended], ['hr.dept', 'Table error', 0, '2026-12-01T12:00:00.123Z', '']);
});

test('start types follow the first-run rule of each kind', () => {
  assert.deepEqual(startTypes('task', false), ['start-replication']);
  assert.deepEqual(startTypes('task', true), ['resume-processing', 'reload-target']);
  assert.deepEqual(startTypes('replication', true), ['reload-target']);
  assert.deepEqual(startInput('task', 'arn:t', 'resume-processing'), {ReplicationTaskArn: 'arn:t', StartReplicationTaskType: 'resume-processing'});
  assert.deepEqual(startInput('replication', 'arn:c', 'start-replication'), {ReplicationConfigArn: 'arn:c', StartReplicationType: 'start-replication'});
  assert.throws(() => startInput('replication', 'arn:c', 'resume-processing'));
  assert.throws(() => startInput('task', '', 'reload-target'));
});
