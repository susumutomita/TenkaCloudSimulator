import assert from 'node:assert/strict';
import {test} from 'node:test';
import {clusterFacts, eksPanelCall, eksPanelOperations, eksPanelRequest, latest, pageTokens, scopeText} from '../src/eks-clusters.mjs';

const principal = 'arn:aws:iam::000000000000:role/team/admin';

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

function deferred() {
  let resolve, reject;
  const promise = new Promise((ok, fail) => {resolve = ok; reject = fail;});
  return {promise, resolve, reject};
}

test('every request is a GET with the service and Region headers and escaped path segments', () => {
  const headers = {'X-Simulator-Service': 'eks', 'X-Simulator-Region': 'ap-northeast-1'};
  assert.deepEqual(eksPanelRequest('ListClusters', 'ap-northeast-1'), {path: '/clusters', options: {method: 'GET', headers}});
  assert.equal(eksPanelRequest('DescribeCluster', 'ap-northeast-1', {cluster: 'demo'}).path, '/clusters/demo');
  assert.equal(eksPanelRequest('DescribeNodegroup', 'ap-northeast-1', {cluster: 'demo', nodegroup: 'ng_1'}).path, '/clusters/demo/node-groups/ng_1');
  assert.equal(eksPanelRequest('DescribeAccessEntry', 'ap-northeast-1', {cluster: 'demo', principal}).path,
    '/clusters/demo/access-entries/arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fteam%2Fadmin');
  assert.equal(eksPanelRequest('ListAssociatedAccessPolicies', 'us-east-1', {cluster: 'demo', principal, nextToken: 'a+b'}).path,
    '/clusters/demo/access-entries/arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fteam%2Fadmin/access-policies?nextToken=a%2Bb');
  assert.equal(eksPanelRequest('ListNodegroups', 'us-east-1', {cluster: 'demo', nextToken: '', maxResults: 5}).path, '/clusters/demo/node-groups?maxResults=5');
  assert.deepEqual(eksPanelOperations, ['ListClusters', 'DescribeCluster', 'ListNodegroups', 'DescribeNodegroup',
    'ListAccessEntries', 'DescribeAccessEntry', 'ListAssociatedAccessPolicies']);
});

test('invalid names, a missing principal and unknown operations are refused before any request', async () => {
  for (const cluster of ['', '-a', 'a/b', '../x', 'a'.repeat(101)])
    assert.throws(() => eksPanelRequest('DescribeCluster', 'us-east-1', {cluster}), /Invalid Amazon EKS cluster name/);
  assert.throws(() => eksPanelRequest('DescribeAccessEntry', 'us-east-1', {cluster: 'demo'}), /Enter the principal ARN/);
  assert.throws(() => eksPanelRequest('DeleteCluster', 'us-east-1', {cluster: 'demo'}), /Unknown Amazon EKS panel operation/);
  const {request, calls} = answering({});
  await assert.rejects(eksPanelCall(request, 'us-east-1', 'DescribeNodegroup', {cluster: 'demo'}), /Enter the node group name/);
  assert.equal(calls.length, 0);
});

test('list outputs return their items and token; an empty body is an empty list', async () => {
  const {request, calls} = answering({clusters: ['a', 'b'], nextToken: 't1'}, undefined, {accessEntries: [principal]});
  assert.deepEqual(await eksPanelCall(request, 'us-east-1', 'ListClusters', {}), {items: ['a', 'b'], nextToken: 't1'});
  assert.deepEqual(await eksPanelCall(request, 'us-east-1', 'ListNodegroups', {cluster: 'demo'}), {items: [], nextToken: ''});
  assert.deepEqual(await eksPanelCall(request, 'us-east-1', 'ListAccessEntries', {cluster: 'demo'}), {items: [principal], nextToken: ''});
  assert.equal(calls[0].options.redirect, 'error');
  const bad = answering({clusters: 'a'}, {clusters: [], nextToken: ''});
  await assert.rejects(eksPanelCall(bad.request, 'us-east-1', 'ListClusters', {}), /Invalid Amazon EKS list response/);
  await assert.rejects(eksPanelCall(bad.request, 'us-east-1', 'ListClusters', {}), /Invalid Amazon EKS list response/);
});

test('describe outputs return the described object and refusals pass through', async () => {
  const refusal = Object.assign(Error('No cluster found for name: gone.'), {code: 'ResourceNotFoundException'});
  const {request} = answering({cluster: {name: 'demo', status: 'ACTIVE'}}, {}, refusal);
  assert.deepEqual(await eksPanelCall(request, 'us-east-1', 'DescribeCluster', {cluster: 'demo'}), {name: 'demo', status: 'ACTIVE'});
  await assert.rejects(eksPanelCall(request, 'us-east-1', 'DescribeCluster', {cluster: 'demo'}), /Invalid Amazon EKS DescribeCluster response/);
  await assert.rejects(eksPanelCall(request, 'us-east-1', 'DescribeCluster', {cluster: 'gone'}), error => error === refusal);
});

test('paging keeps page one tokenless and stores each returned token for the next page', async () => {
  const {request, calls} = answering({clusters: ['a'], nextToken: 'p2'}, {clusters: ['b'], nextToken: 'p3'}, {clusters: ['c']});
  let tokens = [''];
  for (const index of [0, 1, 2]) {
    const page = await eksPanelCall(request, 'us-east-1', 'ListClusters', {nextToken: tokens[index]});
    tokens = pageTokens(tokens, index, page.nextToken);
  }
  assert.deepEqual(calls.map(c => c.path), ['/clusters', '/clusters?nextToken=p2', '/clusters?nextToken=p3']);
  assert.deepEqual(tokens, ['', 'p2', 'p3']);
  // Going back to page one and reading it again drops the later tokens.
  assert.deepEqual(pageTokens(tokens, 0, 'p2'), ['', 'p2']);
  assert.deepEqual(pageTokens(tokens, 1, ''), ['', 'p2']);
});

test('a slow answer for an earlier selection is dropped and its request aborted', async () => {
  const loader = latest();
  const first = deferred(), second = deferred();
  const shown = [], failures = [];
  let firstSignal;
  const one = loader.start('cluster-a', signal => {firstSignal = signal; return first.promise;}, value => shown.push(value), error => failures.push(error));
  const two = loader.start('cluster-b', () => second.promise, value => shown.push(value), error => failures.push(error));
  assert.equal(loader.key, 'cluster-b');
  second.resolve('b');
  await two;
  first.resolve('a');
  await one;
  assert.deepEqual(shown, ['b']);
  assert.equal(firstSignal.aborted, true);
  const late = loader.start('cluster-c', () => Promise.reject(Error('failed')), value => shown.push(value), error => failures.push(error.message));
  loader.stop();
  await late;
  assert.deepEqual(failures, []);
  assert.equal(loader.key, undefined);
});

test('an error for the current selection is reported, one for an old selection is not', async () => {
  const loader = latest();
  const old = deferred();
  const failures = [];
  const one = loader.start('a', () => old.promise, () => {}, error => failures.push('a:' + error.message));
  const two = loader.start('b', () => Promise.reject(Error('denied')), () => {}, error => failures.push('b:' + error.message));
  await two;
  old.reject(Error('late'));
  await one;
  assert.deepEqual(failures, ['b:denied']);
});

test('cluster facts and scopes are rendered from the read values only', () => {
  const facts = clusterFacts({name: 'demo', arn: 'arn', status: 'CREATING', version: '1.36', roleArn: 'r', createdAt: 1797154215.123, endpoint: 'http://127.0.0.1:8080/_eks/us-east-1/demo',
    accessConfig: {authenticationMode: 'API'}, resourcesVpcConfig: {endpointPublicAccess: true, endpointPrivateAccess: true, subnetIds: ['s1', 's2']}});
  assert.deepEqual(facts, {name: 'demo', arn: 'arn', status: 'CREATING', version: '1.36', mode: 'API', roleArn: 'r',
    endpoint: 'public, private', apiServer: 'http://127.0.0.1:8080/_eks/us-east-1/demo', subnets: ['s1', 's2'], createdAt: '2026-12-13T09:30:15.123Z'});
  assert.equal(clusterFacts({}).createdAt, '');
  assert.equal(clusterFacts({}).apiServer, '');
  assert.equal(scopeText({type: 'namespace', namespaces: ['dev-*', 'prod']}), 'namespace: dev-*, prod');
  assert.equal(scopeText({type: 'cluster', namespaces: []}), 'cluster');
});
