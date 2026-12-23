import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {test} from 'node:test';
import {fileURLToPath} from 'node:url';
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

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders, runs an effect again when its dependencies
// change and turns elements into plain trees, so clicks run the panel's own
// handlers. Every request is held until the test answers or fails it. It is
// not a browser test.
async function panel() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    pending.push({operation: init.headers['X-Amz-Target'].split('.')[1], input: JSON.parse(init.body),
      answer(body) { resolve({text: async () => JSON.stringify(body)}); }, fail(error) { reject(error); }});
    init.signal?.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
  });
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/firewall-manager.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/firewall-manager.mjs');
  const slots = [], queued = [];
  let slot = 0;
  const same = (a, b) => a && b && a.length === b.length && a.every((value, at) => Object.is(value, b[at]));
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat()}}),
    Fragment: 'fragment',
    useState(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], next => { slots[at] = typeof next === 'function' ? next(slots[at]) : next; }];
    },
    useRef(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = {current: initial};
      return slots[at];
    },
    useMemo(make, deps) {
      const at = slot++;
      if (!(at in slots) || !same(slots[at].deps, deps)) slots[at] = {deps, value: make()};
      return slots[at].value;
    },
    useEffect(effect, deps) {
      const at = slot++;
      if (at in slots && same(slots[at].deps, deps)) return;
      const previous = slots[at];
      slots[at] = {deps, cleanup: null};
      queued.push(() => { previous?.cleanup?.(); slots[at].cleanup = effect() || null; });
    },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './firewall-manager.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; const tree = module.exports.default({region: 'us-east-1', account, request}); queued.splice(0).forEach(run => run()); return tree; };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'empty', 'actions']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const label = node => node.props.children.filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 10; i++) { await new Promise(resolve => setTimeout(resolve, 0)); render(); } };
  const take = operation => {
    const at = pending.findIndex(entry => entry.operation === operation);
    assert.notEqual(at, -1, 'no pending ' + operation);
    return pending.splice(at, 1)[0];
  };
  await settle();
  return {
    pending,
    async answer(operation, body) { take(operation).answer(body); await settle(); },
    async fail(operation, error) { take(operation).fail(error); await settle(); },
    async select(id) { find(render(), node => node.type === 'table' && node.props.rowName)[0].props.onSelectionChange({detail: {selectedItems: [{id}]}}); await settle(); },
    async refresh() { find(render(), node => node.type === 'button' && label(node) === 'Refresh')[0].props.onClick(); await settle(); },
    selectedPolicy() {
      const item = find(render(), node => node.type === 'key-value-pairs').flatMap(node => node.props.items).find(entry => entry.label === 'Selected policy');
      return item ? item.value : null;
    },
    buttons: () => find(render(), node => node.type === 'button').map(label),
    alerts: () => find(render(), node => node.type === 'alert').map(node => node.props.header || ''),
  };
}

const summary = {PolicyId: 'p1', PolicyName: 'edge', SecurityServiceType: 'SHIELD_ADVANCED', ResourceType: 'AWS::CloudFront::Distribution', RemediationEnabled: false};

async function panelShowingPolicy() {
  const ui = await panel();
  await ui.answer('GetAdminAccount', {AdminAccount: account, RoleStatus: 'READY'});
  await ui.answer('ListPolicies', {PolicyList: [summary]});
  await ui.select('p1');
  await ui.answer('GetPolicy', {Policy: stored});
  await ui.answer('ListComplianceStatus', {PolicyComplianceStatusList: []});
  assert.equal(ui.selectedPolicy(), 'edge');
  assert.ok(ui.buttons().includes('Delete policy'));
  return ui;
}

test('a refresh whose policy list fails clears the detail of the policy selected before it', async () => {
  const ui = await panelShowingPolicy();
  await ui.refresh();
  await ui.answer('GetAdminAccount', {AdminAccount: account, RoleStatus: 'READY'});
  await ui.fail('ListPolicies', refusal('InternalErrorException'));
  assert.deepEqual(ui.alerts(), ['The policies could not be listed']);
  assert.equal(ui.selectedPolicy(), null);
  assert.ok(!ui.buttons().includes('Delete policy'));
  // The next successful list does not bring the old selection back.
  await ui.refresh();
  await ui.answer('GetAdminAccount', {AdminAccount: account, RoleStatus: 'READY'});
  await ui.answer('ListPolicies', {PolicyList: [summary]});
  assert.equal(ui.selectedPolicy(), null);
  assert.deepEqual(ui.pending, []);
});

test('a refresh whose administrator read fails clears the detail of the policy selected before it', async () => {
  const ui = await panelShowingPolicy();
  await ui.refresh();
  await ui.fail('GetAdminAccount', refusal('AccessDeniedException'));
  assert.deepEqual(ui.alerts(), ['The administrator could not be read']);
  assert.equal(ui.selectedPolicy(), null);
  assert.ok(!ui.buttons().includes('Delete policy'));
});
