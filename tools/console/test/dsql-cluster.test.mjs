import assert from 'node:assert/strict';
import {test} from 'node:test';
import {clusterFacts, dsqlPanelCall, dsqlPanelOperations, dsqlPanelRequest, readClusterPolicy} from '../src/dsql-cluster.mjs';

const id = 'abcdefghijklmnopqrstuvwx01';
const arn = 'arn:aws:dsql:us-east-1:000000000000:cluster/' + id;
const peer = 'arn:aws:dsql:ap-northeast-1:000000000000:cluster/zyxwvutsrqponmlkjihgfedc98';
const document = '{"Version":"2012-10-17","Statement":[]}';

// answering returns a request double that records each call and answers with
// the given outputs in order. An Error in the list is thrown like the console's
// request function throws a refused call.
function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output instanceof Error) throw output;
    return {text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

function refusal(code, message) {
  return Object.assign(Error(message), {code});
}

test('a policy save after a read sends the read version as expectedPolicyVersion', () => {
  const {path, options} = dsqlPanelRequest('PutClusterPolicy', id, 'us-east-1', {policy: document, version: '3'});
  assert.equal(path, '/cluster/' + id + '/policy');
  assert.equal(options.method, 'POST');
  assert.deepEqual(options.headers, {'X-Simulator-Service': 'dsql', 'X-Simulator-Region': 'us-east-1', 'Content-Type': 'application/json'});
  assert.deepEqual(JSON.parse(options.body), {policy: document, expectedPolicyVersion: '3'});
});

test('a policy save without a read version sends no expectedPolicyVersion member', () => {
  for (const version of ['', undefined]) {
    const {options} = dsqlPanelRequest('PutClusterPolicy', id, 'us-east-1', {policy: document, version});
    assert.deepEqual(JSON.parse(options.body), {policy: document});
  }
});

test('the lockout bypass member is sent only when it was chosen', () => {
  const chosen = dsqlPanelRequest('PutClusterPolicy', id, 'us-east-1', {policy: document, version: '1', bypass: true});
  assert.deepEqual(JSON.parse(chosen.options.body), {policy: document, expectedPolicyVersion: '1', bypassPolicyLockoutSafetyCheck: true});
  const left = dsqlPanelRequest('PutClusterPolicy', id, 'us-east-1', {policy: document, version: '1', bypass: false});
  assert.equal('bypassPolicyLockoutSafetyCheck' in JSON.parse(left.options.body), false);
});

test('a policy deletion carries the read version in the expected-policy-version query and no body', () => {
  const {path, options} = dsqlPanelRequest('DeleteClusterPolicy', id, 'us-west-2', {policy: 'ignored draft', version: '7', bypass: true});
  assert.equal(path, '/cluster/' + id + '/policy?expected-policy-version=7');
  assert.deepEqual(options, {method: 'DELETE', headers: {'X-Simulator-Service': 'dsql', 'X-Simulator-Region': 'us-west-2'}});
  assert.equal(dsqlPanelRequest('DeleteClusterPolicy', id, 'us-west-2', {}).path, '/cluster/' + id + '/policy');
});

test('the two reads are GET requests without a body', () => {
  const headers = {'X-Simulator-Service': 'dsql', 'X-Simulator-Region': 'eu-west-1'};
  assert.deepEqual(dsqlPanelRequest('GetCluster', id, 'eu-west-1'), {path: '/cluster/' + id, options: {method: 'GET', headers}});
  assert.deepEqual(dsqlPanelRequest('GetClusterPolicy', id, 'eu-west-1'), {path: '/cluster/' + id + '/policy', options: {method: 'GET', headers}});
});

test('an identifier that is not 26 lowercase alphanumerics, an empty policy and an unknown operation are refused before any request', async () => {
  for (const bad of ['', 'short', id.toUpperCase(), id + '/policy', '../' + id.slice(3)])
    assert.throws(() => dsqlPanelRequest('GetCluster', bad, 'us-east-1'), /Invalid Aurora DSQL cluster identifier/);
  for (const policy of ['', '   ', undefined])
    assert.throws(() => dsqlPanelRequest('PutClusterPolicy', id, 'us-east-1', {policy}), /Enter a policy document/);
  assert.throws(() => dsqlPanelRequest('UpdateCluster', id, 'us-east-1', {}), /Unknown Aurora DSQL panel operation/);
  const {request, calls} = answering({policyVersion: '1'});
  await assert.rejects(dsqlPanelCall(request, 'us-east-1', 'PutClusterPolicy', id, {policy: ''}), /Enter a policy document/);
  assert.equal(calls.length, 0);
  assert.deepEqual(dsqlPanelOperations, ['GetCluster', 'GetClusterPolicy', 'PutClusterPolicy', 'DeleteClusterPolicy']);
});

test('a peered cluster shows its witness Region and the peers other than itself with their Regions', () => {
  const facts = clusterFacts({identifier: id, arn, status: 'ACTIVE', deletionProtectionEnabled: true,
    encryptionDetails: {encryptionType: 'CUSTOMER_MANAGED_KMS_KEY', encryptionStatus: 'ENABLED', kmsKeyArn: 'arn:aws:kms:us-east-1:000000000000:key/k'},
    multiRegionProperties: {witnessRegion: 'us-west-2', clusters: [arn, peer]}}, id);
  assert.deepEqual(facts, {arn, status: 'ACTIVE', deletionProtection: true, encryptionType: 'CUSTOMER_MANAGED_KMS_KEY',
    encryptionStatus: 'ENABLED', kmsKeyArn: 'arn:aws:kms:us-east-1:000000000000:key/k', witnessRegion: 'us-west-2',
    peers: [{arn: peer, region: 'ap-northeast-1'}]});
});

test('a single-Region cluster without encryption details shows no peers, no witness and no key', () => {
  assert.deepEqual(clusterFacts({identifier: id, arn, status: 'CREATING', deletionProtectionEnabled: false}, id),
    {arn, status: 'CREATING', deletionProtection: false, encryptionType: '', encryptionStatus: '', kmsKeyArn: '', witnessRegion: '', peers: []});
});

test('a GetCluster output of another cluster or without a required member is rejected', async () => {
  const valid = {identifier: id, arn, status: 'ACTIVE', deletionProtectionEnabled: false};
  for (const output of [null, {}, {...valid, identifier: id.replace('a', 'b')}, {...valid, arn: ''}, {...valid, status: undefined},
    {...valid, deletionProtectionEnabled: 'false'}, {...valid, multiRegionProperties: {clusters: 'none'}},
    {...valid, multiRegionProperties: {clusters: [arn, 7]}}])
    assert.throws(() => clusterFacts(output, id), /Invalid Aurora DSQL cluster response/);
  const {request} = answering({...valid, identifier: 'zzzzzzzzzzzzzzzzzzzzzzzzzz'});
  await assert.rejects(dsqlPanelCall(request, 'us-east-1', 'GetCluster', id, {}), /Invalid Aurora DSQL cluster response/);
});

test('GetCluster returns the raw output for the page and the projected facts', async () => {
  const output = {identifier: id, arn, status: 'ACTIVE', deletionProtectionEnabled: false, tags: {team: 'a'}};
  const {request, calls} = answering(output);
  const signal = new AbortController().signal;
  const result = await dsqlPanelCall(request, 'us-east-1', 'GetCluster', id, {}, signal);
  assert.deepEqual(result.output, output);
  assert.equal(result.facts.status, 'ACTIVE');
  assert.equal(calls[0].options.signal, signal);
  assert.equal(calls[0].options.redirect, 'error');
});

test('a policy read returns the document with its version, and each change returns the version the service reports', async () => {
  const {request, calls} = answering({policy: document, policyVersion: '4'}, {policyVersion: '5'}, {policyVersion: '5'});
  assert.deepEqual(await dsqlPanelCall(request, 'us-east-1', 'GetClusterPolicy', id, {}), {policy: document, version: '4'});
  assert.deepEqual(await dsqlPanelCall(request, 'us-east-1', 'PutClusterPolicy', id, {policy: document, version: '4'}), {version: '5'});
  assert.deepEqual(await dsqlPanelCall(request, 'us-east-1', 'DeleteClusterPolicy', id, {version: '5'}), {version: '5'});
  assert.deepEqual(calls.map(call => call.options.method + ' ' + call.path), ['GET /cluster/' + id + '/policy',
    'POST /cluster/' + id + '/policy', 'DELETE /cluster/' + id + '/policy?expected-policy-version=5']);
});

test('a policy response without a version or without a document is rejected', async () => {
  for (const output of [undefined, {}, {policy: document}, {policy: document, policyVersion: 4}, {policyVersion: '4'}, {policy: '', policyVersion: '4'}])
    await assert.rejects(dsqlPanelCall(answering(output).request, 'us-east-1', 'GetClusterPolicy', id, {}), /Invalid Aurora DSQL policy response/);
  for (const operation of ['PutClusterPolicy', 'DeleteClusterPolicy'])
    await assert.rejects(dsqlPanelCall(answering({}).request, 'us-east-1', operation, id, {policy: document}), /Invalid Aurora DSQL policy response/);
});

test('ResourceNotFoundException from the policy read means no attached policy and keeps the service message', async () => {
  const missing = Object.assign(refusal('ResourceNotFoundException', '404: The cluster ' + id + ' has no resource-based policy.'), {resourceType: 'policy'});
  assert.deepEqual(await readClusterPolicy(answering(missing).request, 'us-east-1', id),
    {attached: false, policy: '', version: '', message: missing.message});
  assert.deepEqual(await readClusterPolicy(answering({policy: document, policyVersion: '2'}).request, 'us-east-1', id),
    {attached: true, policy: document, version: '2'});
});

test('a ResourceNotFoundException for the cluster itself is thrown and not read as an absent policy', async () => {
  for (const resourceType of ['cluster', undefined]) {
    const gone = Object.assign(refusal('ResourceNotFoundException', '404: The cluster ' + id + ' does not exist.'), {resourceType});
    await assert.rejects(readClusterPolicy(answering(gone).request, 'us-east-1', id), gone);
  }
});

test('a denied or failed policy read is thrown and never read as an absent policy', async () => {
  for (const failure of [refusal('AccessDeniedException', '403: denied'), refusal(undefined, '500: storage'), Error('offline')])
    await assert.rejects(readClusterPolicy(answering(failure).request, 'us-east-1', id), failure);
});
