import assert from 'node:assert/strict';
import test from 'node:test';
import {listStatuses, listVersions, nsmOperations, nsmPanel} from '../src/network-security-manager.mjs';

const answers = replies => {
  const calls = [];
  return {calls, request: async (path, init) => {
    calls.push([init.method, path, init.headers['X-Simulator-Region']]);
    const {status = 200, body} = replies[calls.length - 1];
    return {ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)};
  }};
};

test('the panel shows for its service only when every read is bound', () => {
  assert.equal(nsmOperations.length, 11);
  assert.ok(nsmOperations.includes('ListPolicies') && nsmOperations.includes('ListPolicySnapshots'));
  assert.equal(nsmPanel({model: 'network-security-manager', operations: nsmOperations}), true);
  assert.equal(nsmPanel({model: 'network-security-manager', operations: nsmOperations.slice(1)}), false);
  assert.equal(nsmPanel({model: 'fms', operations: nsmOperations}), false);
});

test('statuses follow the tokens and say what differs and why it stays', async () => {
  const {request, calls} = answers([
    {body: {nextToken: 'a+b', resourceSynchronizationStatuses: [{resourceArn: 'one', synchronizationStatus: 'OUT_OF_SYNC',
      outOfSyncReasons: {reasons: {WAF: {invalidFirewall: {incorrectSingleValueConfigurations: [{configurationName: 'DefaultAction', actualValue: '{"Allow":{}}', expectedValue: '{"Block":{}}'}]}}}}}]}},
    {body: {resourceSynchronizationStatuses: [{resourceArn: 'two', synchronizationStatus: 'OUT_OF_SYNC', outOfSyncReasons: {reasons: {WAF: {missingFirewall: 'AWS::WAFv2::WebACL'}}},
      remediationIssues: {issues: {WAF: {issueType: 'WEB_ACL_REFUSED', message: 'Full.'}}}}, {resourceArn: 'three', synchronizationStatus: 'IN_SYNC'}]}}]);
  assert.deepEqual(await listStatuses(request, 'eu-west-1'), [
    {resource: 'one', status: 'OUT_OF_SYNC', reasons: ['DefaultAction: {"Allow":{}} → {"Block":{}}'], issue: ''},
    {resource: 'two', status: 'OUT_OF_SYNC', reasons: ['AWS::WAFv2::WebACL'], issue: 'WEB_ACL_REFUSED: Full.'},
    {resource: 'three', status: 'IN_SYNC', reasons: [], issue: ''}]);
  assert.deepEqual(calls, [['GET', '/aggregate-sync-statuses', 'eu-west-1'], ['GET', '/aggregate-sync-statuses?nextToken=a%2Bb', 'eu-west-1']]);
});

test('versions are read under the encoded ARN, and a refusal keeps its message', async () => {
  const {request, calls} = answers([{body: {snapshots: [{policyArn: 'arn:p/x:1', version: '1', updatedAt: '2026-12-25T00:00:00Z'}]}},
    {status: 403, body: {message: 'Not allowed.'}}, {status: 502, body: '<html>'}]);
  assert.deepEqual(await listVersions(request, 'us-east-1', 'policy', 'arn:p/x'), [{arn: 'arn:p/x:1', version: '1', created: '2026-12-25T00:00:00Z'}]);
  assert.equal(calls[0][1], '/policies/arn%3Ap%2Fx/snapshots');
  await assert.rejects(listVersions(request, 'us-east-1', 'policy', 'x'), /Not allowed/);
  await assert.rejects(listVersions(request, 'us-east-1', 'policy', 'x'), /HTTP 502/);
});
