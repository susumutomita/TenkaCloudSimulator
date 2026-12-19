import assert from 'node:assert/strict';
import {test} from 'node:test';
import {odbAll, odbCall, odbDeleteInput, odbErrorMessages, odbErrorState, odbLoadList, odbPageLimit, odbRequest, odbRows, odbShown} from '../src/odb-clusters.mjs';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output?.status) return {ok: false, status: output.status, text: async () => JSON.stringify(output.body)};
    return {ok: true, status: 200, text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

test('a request names the Odb target, the Region and the service header', () => {
  const {path, options} = odbRequest('ListCloudVmClusters', 'ap-northeast-1', {nextToken: 't'});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'Odb.ListCloudVmClusters');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.0');
  assert.equal(options.headers['X-Simulator-Service'], 'odb');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(JSON.parse(options.body), {nextToken: 't'});
});

test('odbAll keeps the first page tokenless and sends each nextToken on the next page', async () => {
  const {request, calls} = answering({cloudVmClusters: [{cloudVmClusterId: 'a'}], nextToken: 't1'},
    {cloudVmClusters: [{cloudVmClusterId: 'b'}], nextToken: 't2'}, {cloudVmClusters: [{cloudVmClusterId: 'c'}]});
  const result = await odbAll(request, 'us-east-1', 'ListCloudVmClusters', 'cloudVmClusters');
  assert.deepEqual(result.items.map(item => item.cloudVmClusterId), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => JSON.parse(call.options.body)), [{}, {nextToken: 't1'}, {nextToken: 't2'}]);
});

test('a list that never stops sending tokens is reported as truncated', async () => {
  const {request, calls} = answering(...Array.from({length: odbPageLimit}, () => ({cloudAutonomousVmClusters: [], nextToken: 'more'})));
  const result = await odbAll(request, 'us-east-1', 'ListCloudAutonomousVmClusters', 'cloudAutonomousVmClusters');
  assert.equal(result.truncated, true);
  assert.equal(calls.length, odbPageLimit);
});

test('an empty body is an empty output, an error carries the message, a bad list is refused', async () => {
  const {request} = answering(undefined, {status: 400, body: {__type: 'ResourceNotFoundException', message: 'cluster does not exist'}}, {cloudVmClusters: 'x'});
  assert.deepEqual(await odbCall(request, 'us-east-1', 'DeleteCloudVmCluster', {cloudVmClusterId: 'vmc_1'}), {});
  await assert.rejects(odbCall(request, 'us-east-1', 'DeleteCloudVmCluster', {cloudVmClusterId: 'vmc_1'}), /cluster does not exist/);
  await assert.rejects(odbAll(request, 'us-east-1', 'ListCloudVmClusters', 'cloudVmClusters'), /Invalid Oracle Database@AWS ListCloudVmClusters/);
});

test('rows show the status and reason the API returned and refuse other shapes', () => {
  assert.deepEqual(odbRows('vm', [{cloudVmClusterId: 'vmc_1', displayName: 'vm', status: 'FAILED', statusReason: 'Not provisioned', cloudExadataInfrastructureId: 'exa_1', odbNetworkId: 'odbnet_1'}]),
    [{id: 'vmc_1', name: 'vm', status: 'FAILED', reason: 'Not provisioned', infrastructure: 'exa_1', network: 'odbnet_1'}]);
  assert.deepEqual(odbRows('autonomous', [{cloudAutonomousVmClusterId: 'avmc_1'}]), [{id: 'avmc_1', name: '', status: '', reason: '', infrastructure: '', network: ''}]);
  assert.throws(() => odbRows('vm', [{cloudAutonomousVmClusterId: 'avmc_1'}]), /Invalid cluster/);
  assert.throws(() => odbRows('other', []), /Unknown list/);
});

test('a delete names the cluster by its documented ID member', () => {
  assert.deepEqual(odbDeleteInput('vm', 'vmc_1'), {operation: 'DeleteCloudVmCluster', input: {cloudVmClusterId: 'vmc_1'}});
  assert.deepEqual(odbDeleteInput('autonomous', 'avmc_1'), {operation: 'DeleteCloudAutonomousVmCluster', input: {cloudAutonomousVmClusterId: 'avmc_1'}});
  assert.throws(() => odbDeleteInput('vm', ''), /Choose a cluster/);
});

test('each list keeps its own error and only that list clears it', async () => {
  const calls = [];
  const request = async (path, options) => {
    const name = options.headers['X-Amz-Target'].split('.')[1];
    calls.push(name);
    if (name === 'ListCloudAutonomousVmClusters') return {ok: false, status: 400, text: async () => JSON.stringify({message: 'autonomous failed'})};
    return {ok: true, status: 200, text: async () => JSON.stringify({cloudVmClusters: [{cloudVmClusterId: 'vmc_1'}]})};
  };
  let errors = {change: 'kept', vm: 'old'};
  const published = {};
  for (const source of ['vm', 'autonomous'])
    await odbLoadList(request, 'us-east-1', source, undefined, {report: (from, message) => { errors = odbErrorState(errors, from, message); },
      publish: found => { published[source] = found; }});
  assert.deepEqual(calls, ['ListCloudVmClusters', 'ListCloudAutonomousVmClusters']);
  assert.deepEqual(Object.keys(published), ['vm']);
  assert.deepEqual(odbErrorMessages(errors).map(item => [item.source, item.label[0], item.message]),
    [['autonomous', 'Autonomous VM clusters', 'autonomous failed'], ['change', 'Change', 'kept']]);
  assert.throws(() => odbErrorState(errors, 'other', 'x'), /Unknown error source/);
  await assert.rejects(odbLoadList(request, 'us-east-1', 'other', undefined, {report() {}, publish() {}}), /Unknown list/);
});

test('a late answer for an earlier Region is never shown under the current one', async () => {
  let release;
  const slow = new Promise(resolve => { release = resolve; });
  const request = async (path, options) => {
    const region = options.headers['X-Simulator-Region'];
    if (region === 'us-east-1') await slow;
    return {ok: true, status: 200, text: async () => JSON.stringify({cloudVmClusters: [{cloudVmClusterId: 'vmc_' + region}]})};
  };
  let shown = null;
  const sink = {report() {}, publish: found => { shown = found; }};
  const first = new AbortController();
  const late = odbLoadList(request, 'us-east-1', 'vm', first.signal, sink);
  first.abort();
  await odbLoadList(request, 'eu-west-1', 'vm', new AbortController().signal, sink);
  release();
  await late;
  assert.deepEqual(shown.rows.map(row => row.id), ['vmc_eu-west-1']);
  assert.equal(odbShown(shown, 'eu-west-1'), shown);
  assert.equal(odbShown({region: 'us-east-1', rows: []}, 'eu-west-1'), null);
  assert.equal(odbShown(undefined, 'eu-west-1'), null);
});
