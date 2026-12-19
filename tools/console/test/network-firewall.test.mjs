import assert from 'node:assert/strict';
import {test} from 'node:test';
import {detailLoader, firewallDetail, firewallRows, nfAll, nfCall, nfPageLimit, nfRequest, policyRows, subnetMappings} from '../src/network-firewall.mjs';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output?.status) return {ok: false, status: output.status, text: async () => JSON.stringify(output.body)};
    return {ok: true, status: output === undefined ? 204 : 200, text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

const described = arn => ({UpdateToken: 'tok-' + arn, FirewallStatus: {Status: 'PROVISIONING', ConfigurationSyncStateSummary: 'PENDING'},
  Firewall: {FirewallArn: arn, FirewallName: arn.split('/').pop(), FirewallPolicyArn: 'p', VpcId: 'vpc-1', SubnetMappings: [{SubnetId: 'subnet-1'}],
    DeleteProtection: true, SubnetChangeProtection: false, FirewallPolicyChangeProtection: true}});

test('a request names the Network Firewall target, the Region and the service header', () => {
  const {path, options} = nfRequest('ListFirewalls', 'ap-northeast-1', {MaxResults: 5});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'NetworkFirewall_20201112.ListFirewalls');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.0');
  assert.equal(options.headers['X-Simulator-Service'], 'network-firewall');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(JSON.parse(options.body), {MaxResults: 5});
});

test('nfAll keeps the first page tokenless and sends each NextToken on the next page', async () => {
  const {request, calls} = answering({Firewalls: [{FirewallArn: 'a'}], NextToken: 't1'},
    {Firewalls: [{FirewallArn: 'b'}], NextToken: 't2'}, {Firewalls: [{FirewallArn: 'c'}]});
  const result = await nfAll(request, 'us-east-1', 'ListFirewalls', 'Firewalls', {}, undefined);
  assert.deepEqual(firewallRows(result.items).map(row => row.arn), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => JSON.parse(call.options.body)), [{}, {NextToken: 't1'}, {NextToken: 't2'}]);
});

test('a list that never stops sending tokens is reported as truncated', async () => {
  const outputs = Array.from({length: nfPageLimit}, (_, i) => ({Firewalls: [{FirewallArn: 'f' + i}], NextToken: 'n' + i}));
  const {request} = answering(...outputs);
  const result = await nfAll(request, 'us-east-1', 'ListFirewalls', 'Firewalls', {}, undefined);
  assert.equal(result.truncated, true);
  assert.equal(result.items.length, nfPageLimit);
});

test('nfCall treats an empty body as an empty output and throws the service message', async () => {
  const {request} = answering(undefined, {status: 400, body: {__type: 'InvalidOperationException', Message: 'protected'}});
  assert.deepEqual(await nfCall(request, 'us-east-1', 'DeleteFirewall', {}), {});
  await assert.rejects(nfCall(request, 'us-east-1', 'DeleteFirewall', {}), /protected/);
});

test('list rows and details refuse malformed responses', () => {
  assert.throws(() => firewallRows([{}]), /Invalid firewall/);
  assert.throws(() => policyRows([{Name: 'x'}]), /Invalid firewall policy/);
  assert.throws(() => firewallDetail({Firewall: {FirewallArn: 'a'}}), /Invalid DescribeFirewall/);
  const detail = firewallDetail(described('arn:x/fw'));
  assert.deepEqual([detail.subnets, detail.deleteProtection, detail.subnetProtection, detail.status, detail.token],
    [['subnet-1'], true, false, 'PROVISIONING', 'tok-arn:x/fw']);
});

test('subnet IDs are split and a repeated or empty list is refused', () => {
  assert.deepEqual(subnetMappings(' subnet-1, subnet-2\nsubnet-3 '), [{SubnetId: 'subnet-1'}, {SubnetId: 'subnet-2'}, {SubnetId: 'subnet-3'}]);
  assert.throws(() => subnetMappings('subnet-1 subnet-1'), /twice/);
  assert.throws(() => subnetMappings('  '), /at least one/);
});

test('the detail of a firewall selected earlier never replaces the current selection when it answers last', async () => {
  const resolvers = [];
  const request = (path, options) => new Promise(resolve => {
    const arn = JSON.parse(options.body).FirewallArn;
    resolvers.push({arn, signal: options.signal, answer: () => resolve({ok: true, status: 200, text: async () => JSON.stringify(described(arn))})});
  });
  const published = [], reported = [];
  const loader = detailLoader(request, 'us-east-1', {publish: value => published.push(value), report: value => reported.push(value)});
  const first = loader.load('arn:fw/one');
  const second = loader.load('arn:fw/two');
  assert.equal(resolvers[0].signal.aborted, true, 'selecting another firewall aborts the earlier load');
  resolvers[1].answer();
  await second;
  resolvers[0].answer();
  await first;
  const details = published.filter(Boolean);
  assert.deepEqual(details.map(d => d.arn), ['arn:fw/two']);
  assert.equal(published.at(-1).arn, 'arn:fw/two');
  assert.equal(loader.selected(), 'arn:fw/two');
});

test('a failed detail load for an older selection is not reported under the new one', async () => {
  const resolvers = [];
  const request = (path, options) => new Promise(resolve => {
    resolvers.push(body => resolve({ok: false, status: 400, text: async () => JSON.stringify(body)}));
  });
  const reported = [];
  const loader = detailLoader(request, 'us-east-1', {publish: () => {}, report: value => reported.push(value)});
  const first = loader.load('arn:fw/one');
  const second = loader.load('arn:fw/two');
  resolvers[1]({Message: 'two failed'});
  await second;
  resolvers[0]({Message: 'one failed'});
  await first;
  assert.deepEqual(reported.filter(Boolean), ['two failed']);
});

test('clearing the selection clears the detail without a request', async () => {
  const {request, calls} = answering();
  const published = [];
  const loader = detailLoader(request, 'us-east-1', {publish: value => published.push(value), report: () => {}});
  await loader.load('');
  assert.equal(calls.length, 0);
  assert.deepEqual(published, [null]);
});
