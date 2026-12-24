import assert from 'node:assert/strict';
import test from 'node:test';
import {memDBACLRows, memDBCall, memDBCanDelete, memDBClusterRows, memDBLatestLoader, memDBListAll, memDBParse, memDBRequest, memDBStatusType}
  from '../src/memorydb-clusters.mjs';

function respond(status, body) {
  return {ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : JSON.stringify(body)};
}

test('requests use the JSON 1.1 target, the Region and only the panel operations', () => {
  const {path, options} = memDBRequest('ap-northeast-1', 'DescribeClusters', {MaxResults: 5});
  assert.equal(path, '/');
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Amz-Target'], 'AmazonMemoryDB.DescribeClusters');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(JSON.parse(options.body), {MaxResults: 5});
  assert.throws(() => memDBRequest('us-east-1', 'CreateSnapshot'), /Unknown/);
});

test('an empty body parses to an empty object and a non-object body is refused', () => {
  assert.deepEqual(memDBParse(''), {});
  assert.deepEqual(memDBParse(' \n'), {});
  assert.throws(() => memDBParse('[]'), /Unexpected/);
  assert.throws(() => memDBParse('null'), /Unexpected/);
});

test('listing follows every NextToken: the first page is tokenless and each token goes to the next request', async () => {
  const sent = [];
  const pages = [{Clusters: [{Name: 'a'}], NextToken: 't1'}, {Clusters: [{Name: 'b'}], NextToken: 't2'}, {Clusters: [{Name: 'c'}]}];
  const request = async (path, options) => {sent.push(JSON.parse(options.body)); return respond(200, pages[sent.length - 1]);};
  const items = await memDBListAll(request, 'us-east-1', 'DescribeClusters', 'Clusters');
  assert.deepEqual(items.map(c => c.Name), ['a', 'b', 'c']);
  assert.deepEqual(sent, [{}, {NextToken: 't1'}, {NextToken: 't2'}]);
});

test('a repeated NextToken or a malformed page stops the listing with an error', async () => {
  const loop = async () => respond(200, {ACLs: [], NextToken: 'same'});
  await assert.rejects(memDBListAll(loop, 'us-east-1', 'DescribeACLs', 'ACLs'), /same NextToken/);
  const bad = async () => respond(200, {ACLs: 'x'});
  await assert.rejects(memDBListAll(bad, 'us-east-1', 'DescribeACLs', 'ACLs'), /Invalid/);
});

test('a failure carries the service error code and message', async () => {
  const failing = async () => respond(400, {__type: 'ClusterNotFoundFault', message: 'Cluster c was not found.'});
  await assert.rejects(memDBCall(failing, 'us-east-1', 'DeleteCluster', {ClusterName: 'c'}), /^Error: ClusterNotFoundFault: Cluster c was not found\.$/);
  const bare = async () => respond(500);
  await assert.rejects(memDBCall(bare, 'us-east-1', 'DescribeClusters', {}), /HTTP 500/);
  // A successful response with an empty body is an empty object.
  assert.deepEqual(await memDBCall(async () => respond(200), 'us-east-1', 'DescribeClusters', {}), {});
});

test('rows project clusters and ACLs as the API returns them', () => {
  const [row] = memDBClusterRows([{Name: 'orders', Status: 'creating', Engine: 'valkey', EngineVersion: '7.2', NodeType: 'db.t4g.small', NumberOfShards: 2, ACLName: 'open-access', TLSEnabled: true, ClusterEndpoint: {Address: '127.0.0.1', Port: 40001}}]);
  assert.deepEqual(row, {name: 'orders', status: 'creating', engine: 'valkey 7.2', nodeType: 'db.t4g.small', shards: 2, acl: 'open-access', tls: true, endpoint: '127.0.0.1:40001'});
  assert.deepEqual(memDBACLRows([{Name: 'open-access', Status: 'active', UserNames: ['default'], Clusters: ['a', 'b']}, {Name: 'x'}]),
    [{name: 'open-access', status: 'active', users: 'default', clusters: 'a, b'}, {name: 'x', status: '', users: '', clusters: ''}]);
  assert.equal(memDBStatusType('available'), 'success');
  assert.equal(memDBStatusType('active'), 'success');
  assert.equal(memDBStatusType('updating'), 'in-progress');
  assert.equal(memDBStatusType(''), 'pending');
  assert.equal(memDBCanDelete({name: 'a', status: 'creating'}), true);
  assert.equal(memDBCanDelete(undefined), false);
});

test('only the newest load of a section is applied even when an older one resolves last', async () => {
  const loader = memDBLatestLoader();
  const applied = [], failed = [];
  let releaseOld, oldSignal;
  const old = loader.run(signal => {oldSignal = signal; return new Promise(resolve => {releaseOld = resolve;});}, v => applied.push(v), e => failed.push(e));
  const fresh = loader.run(async () => 'new', v => applied.push(v), e => failed.push(e));
  await fresh;
  assert.equal(oldSignal.aborted, true);
  releaseOld('old');
  await old;
  assert.deepEqual(applied, ['new']);
  // An older failure arriving last is dropped as well.
  let rejectOld;
  const older = loader.run(() => new Promise((_, reject) => {rejectOld = reject;}), v => applied.push(v), e => failed.push(e));
  const newer = loader.run(async () => 'newer', v => applied.push(v), e => failed.push(e));
  await newer;
  rejectOld(Error('stale'));
  await older;
  assert.deepEqual(applied, ['new', 'newer']);
  assert.deepEqual(failed, []);
  // The newest failure is reported.
  await loader.run(async () => {throw Error('broken');}, v => applied.push(v), e => failed.push(e.message));
  assert.deepEqual(failed, ['broken']);
});
