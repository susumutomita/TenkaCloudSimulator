import assert from 'node:assert/strict';
import {test} from 'node:test';
import {cancelRows, clusterRow, currentToken, emrCall, emrRequest, emrTime, firstPager, listPage, nextPager, parsePrefix, previousPager, stepPayload, stepRow} from '../src/emr-clusters.mjs';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output instanceof Error) throw output;
    const text = output === undefined ? '' : typeof output === 'string' ? output : JSON.stringify(output.body ?? output);
    return {ok: output?.status === undefined, status: output?.status ?? 200, text: async () => text};
  };
  return {request, calls};
}

test('a request names the EMR target, JSON 1.1 and the Region', () => {
  const {path, options} = emrRequest('ListClusters', 'ap-northeast-1', {ClusterStates: ['WAITING']});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'ElasticMapReduce.ListClusters');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.throws(() => emrRequest('RunJobFlow', 'us-east-1', {}), /Unknown EMR panel operation/);
});

test('Next twice stores each Marker at the next index and Previous reuses it', () => {
  let pager = firstPager();
  assert.equal(currentToken(pager), undefined);
  pager = nextPager(pager, 'm1');
  pager = nextPager(pager, 'm2');
  assert.deepEqual(pager, {index: 2, tokens: [undefined, 'm1', 'm2']});
  assert.equal(currentToken(pager), 'm2');
  pager = previousPager(pager);
  assert.equal(currentToken(pager), 'm1');
  assert.equal(previousPager(firstPager()).index, 0);
  assert.equal(nextPager(firstPager(), undefined).index, 0);
  // Going back and forward again replaces the later tokens.
  assert.deepEqual(nextPager(pager, 'x'), {index: 2, tokens: [undefined, 'm1', 'x']});
});

test('listPage follows the Marker the service returns and refuses a malformed list', () => {
  assert.deepEqual(listPage({Clusters: [{Id: 'j-1'}], Marker: 'abc'}, 'Clusters'), {items: [{Id: 'j-1'}], marker: 'abc'});
  assert.equal(listPage({Clusters: []}, 'Clusters').marker, undefined);
  assert.throws(() => listPage({}, 'Clusters'), /Invalid EMR list response/);
});

test('TerminateJobFlows answers 200 with an empty body and a failure carries the message', async () => {
  const {request, calls} = answering(undefined, {status: 400, body: {__type: 'ValidationException', message: 'Cluster id is not valid.'}});
  assert.deepEqual(await emrCall(request, 'us-east-1', 'TerminateJobFlows', {JobFlowIds: ['j-ABCDEFGHIJKLM']}), {});
  assert.deepEqual(JSON.parse(calls[0].options.body), {JobFlowIds: ['j-ABCDEFGHIJKLM']});
  await assert.rejects(emrCall(request, 'us-east-1', 'TerminateJobFlows', {JobFlowIds: ['j-X']}), /Cluster id is not valid/);
});

test('timestamps are epoch seconds on the wire and ISO strings in the panel', () => {
  assert.equal(emrTime(1796126402.5), '2026-12-01T12:00:02.500Z');
  assert.equal(emrTime('2026-12-01T12:00:00Z'), '');
  assert.equal(emrTime(undefined), '');
  const row = clusterRow({Id: 'j-1', Name: 'n', ClusterArn: 'arn', Status: {State: 'TERMINATED', StateChangeReason: {Message: 'Steps completed'}, Timeline: {CreationDateTime: 1796126400, EndDateTime: 1796126410}}});
  assert.deepEqual([row.state, row.created, row.ended, row.reason], ['TERMINATED', '2026-12-01T12:00:00.000Z', '2026-12-01T12:00:10.000Z', 'Steps completed']);
});

test('a failed step shows its failure details and its prefixes', () => {
  const row = stepRow({Id: 's-1', Name: 'copy', Config: {Jar: 'command-runner.jar', Args: ['s3-dist-cp', '--src=s3://a/b/', '--dest=s3://c/d/']},
    Status: {State: 'FAILED', FailureDetails: {Reason: 'AccessDenied', Message: 'no'}, Timeline: {CreationDateTime: 1796126400}}});
  assert.deepEqual([row.src, row.dest, row.failure, row.started], ['s3://a/b/', 's3://c/d/', 'AccessDenied: no', '']);
});

test('prefix rules match the server', () => {
  for (const good of ['s3://abc/a/', 's3://my.bucket-1/a/b c/日本/', 's3://' + 'a'.repeat(63) + '/p/'])
    assert.ok(parsePrefix(good), good);
  for (const bad of ['s3://ab/a/', 's3://' + 'a'.repeat(64) + '/p/', 's3://ABC/a/', 's3://-abc/a/', 's3://abc/', 's3://abc', 's3://abc/a', 's3://abc/a//b/',
    's3://abc/./', 's3://abc/a/../', 's3://abc/a*/', 's3://abc/a?/', 's3://abc/a\\b/', 's3://abc/a\u0001/', 'hdfs:///a/', 's3n://abc/a/', '', undefined, 's3://abc/' + 'x'.repeat(1025) + '/'])
    assert.equal(parsePrefix(bad), null, String(bad));
});

test('stepPayload builds the documented S3DistCp step and refuses what the server refuses', () => {
  const built = stepPayload('j-ABCDEFGHIJKLM', ' copy ', 's3://inbkt/a/', 's3://outbkt/b/');
  assert.deepEqual(built.input, {JobFlowId: 'j-ABCDEFGHIJKLM', Steps: [{Name: 'copy', ActionOnFailure: 'CONTINUE',
    HadoopJarStep: {Jar: 'command-runner.jar', Args: ['s3-dist-cp', '--src=s3://inbkt/a/', '--dest=s3://outbkt/b/']}}]});
  assert.equal(stepPayload('j-1', '', 's3://inbkt/a/', 's3://outbkt/b/').error, 'name');
  assert.equal(stepPayload('j-1', 'x', 's3://inbkt/a', 's3://outbkt/b/').error, 'src');
  assert.equal(stepPayload('j-1', 'x', 's3://inbkt/a/', 'b/').error, 'dest');
  assert.equal(stepPayload('j-1', 'x', 's3://inbkt/a/', 's3://inbkt/a/b/').error, 'overlap');
  assert.equal(stepPayload('j-1', 'x', 's3://inbkt/a/', 's3://inbkt/b/').error, undefined);
});

test('CancelSteps results keep each step status and reason', () => {
  assert.deepEqual(cancelRows({CancelStepsInfoList: [{StepId: 's-1', Status: 'SUBMITTED'}, {StepId: 's-2', Status: 'FAILED', Reason: 'done'}]}),
    [{id: 's-1', status: 'SUBMITTED', reason: ''}, {id: 's-2', status: 'FAILED', reason: 'done'}]);
  assert.throws(() => cancelRows({}), /Invalid EMR cancel response/);
});

test('a failure whose message is capitalised (InvalidRequestException) is shown, not just the status', async () => {
  const {request} = answering({status: 400, body: {__type: 'InvalidRequestException', Message: 'Cluster id is not valid.'}});
  await assert.rejects(emrCall(request, 'us-east-1', 'DescribeCluster', {ClusterId: 'j-X'}), /Cluster id is not valid/);
});
