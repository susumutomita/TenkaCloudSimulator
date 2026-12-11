import assert from 'node:assert/strict';
import {test} from 'node:test';
import {createSelector, fmsAll, fmsCall, fmsPageLimit, fmsRequest, loadAdministrator, loadPolicyDetail, newPolicy, policyRows, writablePolicy} from '../src/firewall-manager.mjs';

const account = '000000000000';
const alb = 'arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/web/50dc6c495c0c9188';

// answering replies to each call in order: an Error is thrown, undefined is an
// empty body, anything else is sent as JSON.
function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({operation: options.headers['X-Amz-Target'].split('.')[1], input: JSON.parse(options.body)});
    const output = outputs.shift();
    if (output instanceof Error) throw output;
    return {text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

function refusal(code) {
  return Object.assign(Error('400: ' + code), {code});
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return {promise, resolve, reject};
}

test('a request names the Firewall Manager target, the Region and the service header', () => {
  const {path, options} = fmsRequest('ListPolicies', 'ap-northeast-1', {MaxResults: 5});
  assert.equal(path, '/');
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Amz-Target'], 'AWSFMS_20180101.ListPolicies');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Service'], 'fms');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(JSON.parse(options.body), {MaxResults: 5});
});

test('an operation without output is read from an empty object and from an empty body', async () => {
  const {request} = answering({}, undefined);
  assert.deepEqual(await fmsCall(request, 'us-east-1', 'DeletePolicy', {PolicyId: 'p'}), {});
  assert.deepEqual(await fmsCall(request, 'us-east-1', 'AssociateAdminAccount', {AdminAccount: account}), {});
});

test('fmsAll follows every NextToken, keeps the first page tokenless and sends each token on the next call', async () => {
  const {request, calls} = answering({PolicyList: [{PolicyId: 'a'}], NextToken: 't1'}, {PolicyList: [{PolicyId: 'b'}], NextToken: 't2'}, {PolicyList: [{PolicyId: 'c'}]});
  const result = await fmsAll(request, 'us-east-1', 'ListPolicies', 'PolicyList', {}, undefined);
  assert.deepEqual(result.items.map(item => item.PolicyId), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => call.input), [{}, {NextToken: 't1'}, {NextToken: 't2'}]);
});

test('a list that never stops sending tokens is reported as truncated, and one without its member is refused', async () => {
  const pages = Array.from({length: fmsPageLimit}, () => ({PolicyList: [{PolicyId: 'p'}], NextToken: 'more'}));
  const endless = answering(...pages);
  const result = await fmsAll(endless.request, 'us-east-1', 'ListPolicies', 'PolicyList', {}, undefined);
  assert.equal(result.truncated, true);
  assert.equal(endless.calls.length, fmsPageLimit);
  await assert.rejects(fmsAll(answering({}).request, 'us-east-1', 'ListPolicies', 'PolicyList', {}, undefined), /Invalid AWS Firewall Manager ListPolicies response/);
});

test('the administrator is null only for ResourceNotFoundException', async () => {
  assert.deepEqual(await loadAdministrator(answering({AdminAccount: account, RoleStatus: 'READY'}).request, 'us-east-1'), {account, status: 'READY'});
  assert.equal(await loadAdministrator(answering(refusal('ResourceNotFoundException')).request, 'us-east-1'), null);
  await assert.rejects(loadAdministrator(answering(refusal('AccessDeniedException')).request, 'us-east-1'), /AccessDeniedException/);
  await assert.rejects(loadAdministrator(answering({}).request, 'us-east-1'), /Invalid AWS Firewall Manager GetAdminAccount response/);
});

test('policy rows keep what ListPolicies returned and refuse malformed summaries', () => {
  assert.deepEqual(policyRows([{PolicyId: 'p1', PolicyName: 'edge', SecurityServiceType: 'SHIELD_ADVANCED', ResourceType: 'AWS::CloudFront::Distribution', RemediationEnabled: true, PolicyStatus: 'ACTIVE'}]),
    [{id: 'p1', name: 'edge', type: 'SHIELD_ADVANCED', resourceType: 'AWS::CloudFront::Distribution', remediation: true, status: 'ACTIVE'}]);
  assert.throws(() => policyRows([{PolicyId: 'p1', PolicyName: 'edge'}]), /Invalid AWS Firewall Manager policy summary/);
  assert.throws(() => policyRows([null]), /Invalid AWS Firewall Manager policy summary/);
});

test('a new policy is a Shield Advanced policy of a supported resource type with a name', () => {
  assert.deepEqual(newPolicy('  edge ', 'AWS::CloudFront::Distribution', 1), {PolicyName: 'edge', SecurityServicePolicyData: {Type: 'SHIELD_ADVANCED'},
    ResourceType: 'AWS::CloudFront::Distribution', ExcludeResourceTags: false, RemediationEnabled: true});
  assert.throws(() => newPolicy('   ', 'AWS::CloudFront::Distribution', false), /Enter a policy name/);
  assert.throws(() => newPolicy('edge', 'AWS::EC2::EIP', false), /Choose a resource type/);
});

const stored = {PolicyId: 'p1', PolicyName: 'edge', PolicyUpdateToken: '1:abc', RemediationEnabled: false};

test('the detail of an in-scope policy joins the policy, its status and its violators', async () => {
  const {request, calls} = answering({Policy: stored, PolicyArn: 'arn'},
    {PolicyComplianceStatusList: [{MemberAccount: account, LastUpdated: 1793966400.123, EvaluationResults: [{ComplianceStatus: 'NON_COMPLIANT', ViolatorCount: 101, EvaluationLimitExceeded: true}]}]},
    {PolicyComplianceDetail: {Violators: [{ResourceId: alb, ResourceType: 'AWS::ElasticLoadBalancingV2::LoadBalancer', ViolationReason: 'RESOURCE_MISSING_SHIELD_PROTECTION'}],
      EvaluationLimitExceeded: true, IssueInfoMap: {AWSSHIELD_ADVANCED: 'The account has no active Shield Advanced subscription.'}}});
  const detail = await loadPolicyDetail(request, 'us-east-1', 'p1', account);
  assert.deepEqual(calls, [{operation: 'GetPolicy', input: {PolicyId: 'p1'}}, {operation: 'ListComplianceStatus', input: {PolicyId: 'p1'}},
    {operation: 'GetComplianceDetail', input: {PolicyId: 'p1', MemberAccount: account}}]);
  assert.deepEqual(detail, {policy: stored, inScope: true, compliance: 'NON_COMPLIANT', violatorCount: 101, limitExceeded: true, updated: '2026-11-06T12:00:00.123Z',
    issues: [{service: 'AWSSHIELD_ADVANCED', message: 'The account has no active Shield Advanced subscription.'}],
    violators: [{id: alb, type: 'AWS::ElasticLoadBalancingV2::LoadBalancer', reason: 'RESOURCE_MISSING_SHIELD_PROTECTION'}]});
});

test('an account outside the policy scope has no compliance detail and none is requested', async () => {
  const {request, calls} = answering({Policy: stored}, {PolicyComplianceStatusList: []});
  assert.deepEqual(await loadPolicyDetail(request, 'us-east-1', 'p1', account), {policy: stored, inScope: false, violators: [], issues: []});
  assert.equal(calls.length, 2);
});

test('malformed detail responses are refused', async () => {
  await assert.rejects(loadPolicyDetail(answering({Policy: {...stored, PolicyId: 'other'}}).request, 'us-east-1', 'p1', account), /Invalid AWS Firewall Manager GetPolicy response/);
  await assert.rejects(loadPolicyDetail(answering({Policy: stored}, {PolicyComplianceStatusList: [{MemberAccount: account, EvaluationResults: []}]}).request, 'us-east-1', 'p1', account),
    /Invalid AWS Firewall Manager compliance status/);
  const status = {PolicyComplianceStatusList: [{MemberAccount: account, EvaluationResults: [{ComplianceStatus: 'COMPLIANT', ViolatorCount: 0}]}]};
  await assert.rejects(loadPolicyDetail(answering({Policy: stored}, status, {}).request, 'us-east-1', 'p1', account), /Invalid AWS Firewall Manager GetComplianceDetail response/);
  await assert.rejects(loadPolicyDetail(answering({Policy: stored}, status, {PolicyComplianceDetail: {Violators: [{}]}}).request, 'us-east-1', 'p1', account), /Invalid AWS Firewall Manager violator/);
});

test('selecting another policy clears the detail at once and drops the earlier answer when it resolves last', async () => {
  const loads = {a: deferred(), b: deferred()}, signals = {}, shown = [];
  const selector = createSelector((id, signal) => { signals[id] = signal; return loads[id].promise; }, view => shown.push(view));
  const first = selector.select('a');
  const second = selector.select('b');
  assert.deepEqual(shown, [{id: 'a', detail: null, error: '', loading: true}, {id: 'b', detail: null, error: '', loading: true}]);
  assert.equal(signals.a.aborted, true);
  assert.equal(signals.b.aborted, false);
  loads.b.resolve({policy: {PolicyId: 'b'}});
  await second;
  loads.a.resolve({policy: {PolicyId: 'a'}});
  await first;
  assert.deepEqual(shown.at(-1), {id: 'b', detail: {policy: {PolicyId: 'b'}}, error: '', loading: false});
  assert.equal(shown.length, 3);
});

test('a failure of the earlier selection that arrives last does not replace the current detail', async () => {
  const loads = {a: deferred(), b: deferred()}, shown = [];
  const selector = createSelector(id => loads[id].promise, view => shown.push(view));
  const first = selector.select('a');
  const second = selector.select('b');
  loads.b.resolve({policy: {PolicyId: 'b'}});
  await second;
  loads.a.reject(Error('403: denied'));
  await first;
  assert.deepEqual(shown.at(-1), {id: 'b', detail: {policy: {PolicyId: 'b'}}, error: '', loading: false});
});

test('a failed load is shown for its own selection, and clearing the selection aborts and empties the view', async () => {
  const loads = {a: deferred(), b: deferred()}, signals = {}, shown = [];
  const selector = createSelector((id, signal) => { signals[id] = signal; return loads[id].promise; }, view => shown.push(view));
  const first = selector.select('a');
  loads.a.reject(Error('500: store'));
  await first;
  assert.deepEqual(shown.at(-1), {id: 'a', detail: null, error: '500: store', loading: false});
  const second = selector.select('b');
  await selector.select('');
  assert.equal(signals.b.aborted, true);
  loads.b.resolve({policy: {PolicyId: 'b'}});
  await second;
  assert.deepEqual(shown.at(-1), {id: '', detail: null, error: '', loading: false});
  selector.select('a');
  selector.stop();
  assert.equal(signals.a.aborted, true);
});

test('a write uses only the loaded policy of exactly the selected ID', () => {
  assert.equal(writablePolicy({id: 'b', detail: {policy: {PolicyId: 'a'}}}), null);
  assert.equal(writablePolicy({id: 'b', detail: null}), null);
  assert.equal(writablePolicy({id: '', detail: {policy: {PolicyId: ''}}}), null);
  assert.deepEqual(writablePolicy({id: 'b', detail: {policy: {PolicyId: 'b', PolicyUpdateToken: '1:x'}}}), {PolicyId: 'b', PolicyUpdateToken: '1:x'});
});
