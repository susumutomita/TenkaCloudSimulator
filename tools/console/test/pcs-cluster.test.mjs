import assert from 'node:assert/strict';
import {test} from 'node:test';
import {clusterFacts, listAll, loadCluster, pcsMaxPages, pcsPanelOperations, pcsPanelRequest, pcsSizeLimits, saveScaleDown, saveGroupMaximum, groupCapacity} from '../src/pcs-cluster.mjs';

const id = 'pcs_abc123def4';
const cluster = (extra = {}) => ({cluster: {id, name: 'hpc', arn: 'arn:aws:pcs:us-east-1:000000000000:cluster/' + id, status: 'ACTIVE', size: 'SMALL',
  scheduler: {type: 'SLURM', version: '24.11'}, networking: {subnetIds: ['subnet-1']},
  slurmConfiguration: {scaleDownIdleTimeInSeconds: 600, accounting: {mode: 'NONE'}, slurmCustomSettings: [{parameterName: 'Prolog', parameterValue: '/x'}]}, ...extra}});

// answering returns a request double that records each call and answers with
// the given outputs in order; an Error in the list is thrown.
function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, target: options.headers['X-Amz-Target'], body: JSON.parse(options.body)});
    const output = outputs.shift();
    if (output instanceof Error) throw output;
    return {text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

test('a request is a JSON 1.0 call to the PCS target with the Region header', () => {
  const {path, options} = pcsPanelRequest('GetCluster', 'us-west-2', {clusterIdentifier: id});
  assert.equal(path, '/');
  assert.equal(options.method, 'POST');
  assert.deepEqual(options.headers, {'Content-Type': 'application/x-amz-json-1.0', 'X-Simulator-Region': 'us-west-2', 'X-Amz-Target': 'AWSParallelComputingService.GetCluster'});
  assert.deepEqual(JSON.parse(options.body), {clusterIdentifier: id});
});

test('an unknown operation or a cluster identifier that is not a PCS ID is refused before any request', () => {
  assert.throws(() => pcsPanelRequest('RegisterComputeNodeGroupInstance', 'us-east-1', {clusterIdentifier: id}), /Unknown PCS panel operation/);
  for (const bad of ['', 'hpc', 'pcs_', 'pcs_a/b', undefined]) assert.throws(() => pcsPanelRequest('GetCluster', 'us-east-1', {clusterIdentifier: bad}), /Invalid PCS cluster identifier/);
  assert.deepEqual(pcsPanelOperations.includes('RegisterComputeNodeGroupInstance'), false);
});

test('the documented size limits are SMALL 32 and 256, MEDIUM 512 and 8192, LARGE 2048 and 16384', () => {
  assert.deepEqual(pcsSizeLimits, {SMALL: {nodes: 32, jobs: 256}, MEDIUM: {nodes: 512, jobs: 8192}, LARGE: {nodes: 2048, jobs: 16384}});
});

test('cluster facts project the status, size limits and Slurm configuration of the requested cluster', () => {
  const facts = clusterFacts(cluster(), id);
  assert.equal(facts.status, 'ACTIVE');
  assert.equal(facts.scheduler, 'SLURM 24.11');
  assert.deepEqual(facts.limits, {nodes: 32, jobs: 256});
  assert.equal(facts.scaleDown, 600);
  assert.equal(facts.accounting, 'NONE');
  assert.equal(facts.slurmRest, '');
  assert.deepEqual(facts.settings, [{parameterName: 'Prolog', parameterValue: '/x'}]);
  assert.deepEqual(clusterFacts(cluster({endpoints: [{type: 'SLURMRESTD', port: '4566', privateIpAddress: '127.0.0.1'}]}), id).endpoints, ['SLURMRESTD 127.0.0.1:4566']);
});

test('a response for another cluster, an unknown size or an auth key is refused', () => {
  assert.throws(() => clusterFacts(cluster(), 'pcs_other'), /Invalid PCS cluster response/);
  assert.throws(() => clusterFacts(cluster({size: 'HUGE'}), id), /Invalid PCS cluster response/);
  assert.throws(() => clusterFacts(cluster({slurmConfiguration: {authKey: {secretArn: 'x', secretVersion: '1'}}}), id), /Invalid PCS cluster response/);
  assert.throws(() => clusterFacts({}, id), /Invalid PCS cluster response/);
});

test('a list follows nextToken to the end and says it is not truncated', async () => {
  const {request, calls} = answering({queues: [{id: 'pcs_q1', name: 'a', status: 'ACTIVE'}], nextToken: 't1'}, {queues: [{id: 'pcs_q2', name: 'b', status: 'CREATING'}]});
  const result = await listAll(request, 'us-east-1', 'ListQueues', 'queues', id);
  assert.deepEqual(result.items.map(item => item.id), ['pcs_q1', 'pcs_q2']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => call.body.nextToken), [undefined, 't1']);
});

test('a list that still has a token after the page limit is reported as truncated', async () => {
  const pages = Array.from({length: pcsMaxPages}, (_, i) => ({queues: [{id: 'pcs_q' + i, name: 'q' + i, status: 'ACTIVE'}], nextToken: 't' + i}));
  const {request, calls} = answering(...pages);
  const result = await listAll(request, 'us-east-1', 'ListQueues', 'queues', id);
  assert.equal(result.truncated, true);
  assert.equal(result.items.length, pcsMaxPages);
  assert.equal(calls.length, pcsMaxPages);
});

test('a list response without the list member is refused', async () => {
  await assert.rejects(listAll(answering({}).request, 'us-east-1', 'ListQueues', 'queues', id), /Invalid PCS list response/);
});

const group = (gid, max, extra = {}) => ({computeNodeGroup: {id: gid, name: 'nodes', clusterId: id, status: 'ACTIVE',
  scalingConfiguration: {minInstanceCount: 0, maxInstanceCount: max}, ...extra}});

test('the group editor respects other groups and refuses invalid or repeated groups', async () => {
  const load = (first, second, secondId = 'pcs_g2') => loadCluster(answering(cluster(),
    {computeNodeGroups: [{id: 'pcs_g1'}, {id: secondId}]}, {queues: []}, first, second).request, 'us-east-1', id);
  const loaded = await load(group('pcs_g1', 4), group('pcs_g2', 7));
  assert.equal(loaded.total, 11);
  assert.equal(groupCapacity(loaded, loaded.groups.items[0]), 25);
  for (const second of [group('pcs_other', 1), group('pcs_g2', -1), group('pcs_g2', 1, {clusterId: 'pcs_other'})])
    await assert.rejects(load(group('pcs_g1', 4), second), /Invalid PCS compute node group response/);
  await assert.rejects(load(group('pcs_g1', 4), group('pcs_g1', 4), 'pcs_g1'), /Duplicate/);
});

test('a resize checks the latest limits, writes only scaling and verifies a fresh group read', async () => {
  const original = {id: 'pcs_g1', min: 0, max: 7, status: 'ACTIVE'};
  const before = group(original.id, 7);
  const after = group(original.id, 0);
  const save = (request, signal) => saveGroupMaximum(request, 'us-east-1', id, original, 0, signal);
  const {request, calls} = answering(before, after, after);
  await save(request);
  assert.deepEqual(calls.map(call => call.target.split('.')[1]), ['GetComputeNodeGroup', 'UpdateComputeNodeGroup', 'GetComputeNodeGroup']);
  assert.deepEqual(calls[1].body, {clusterIdentifier: id, computeNodeGroupIdentifier: original.id,
    scalingConfiguration: {minInstanceCount: 0, maxInstanceCount: 0}});
  const stale = answering(group(original.id, 3));
  await assert.rejects(save(stale.request), /changed/);
  assert.equal(stale.calls.length, 1);
  await assert.rejects(save(answering(before, Error('Access denied')).request), /Access denied/);
  await assert.rejects(save(answering(before, after, before).request), /Could not confirm/);
  const controller = new AbortController();
  const interrupted = answering(before);
  await assert.rejects(save(async (...args) => {
    controller.abort();
    return interrupted.request(...args);
  }, controller.signal), {name: 'AbortError'});
  assert.equal(interrupted.calls.length, 1);
});

test('loading a cluster reads it, lists groups and queues and totals the scaling; a truncated group list shows no total', async () => {
  const {request, calls} = answering(cluster(), {computeNodeGroups: [{id: 'pcs_g1', name: 'g', status: 'ACTIVE'}]}, {queues: []},
    group('pcs_g1', 5));
  const loaded = await loadCluster(request, 'us-east-1', id);
  assert.equal(loaded.total, 5);
  assert.deepEqual(calls.map(call => call.target.split('.')[1]), ['GetCluster', 'ListComputeNodeGroups', 'ListQueues', 'GetComputeNodeGroup']);
  const pages = Array.from({length: pcsMaxPages}, () => ({computeNodeGroups: [], nextToken: 't'}));
  const truncated = await loadCluster(answering(cluster(), ...pages, {queues: []}).request, 'us-east-1', id);
  assert.equal(truncated.groups.truncated, true);
  assert.equal(truncated.total, null);
});

test('saving the scale-down time sends only that member and checks the returned value', async () => {
  const {request, calls} = answering(cluster({slurmConfiguration: {scaleDownIdleTimeInSeconds: 90}}));
  const facts = await saveScaleDown(request, 'us-east-1', id, 90);
  assert.equal(facts.scaleDown, 90);
  assert.deepEqual(calls[0].body, {clusterIdentifier: id, slurmConfiguration: {scaleDownIdleTimeInSeconds: 90}});
  await assert.rejects(saveScaleDown(answering(cluster()).request, 'us-east-1', id, 90), /different scale-down time/);
  for (const bad of [0, 1.5, 10000001, NaN]) await assert.rejects(saveScaleDown(answering().request, 'us-east-1', id, bad), /whole number of seconds/);
});

test('a refused call is thrown to the panel with its message', async () => {
  const refusal = Object.assign(Error('The cluster is CREATING'), {code: 'ConflictException'});
  await assert.rejects(saveScaleDown(answering(refusal).request, 'us-east-1', id, 90), /CREATING/);
});
