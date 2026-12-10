import assert from 'node:assert/strict';
import {test} from 'node:test';
import {acceleratorRows, gaAll, gaCall, gaEndpointIds, gaPageLimit, gaPortRanges, gaRequest, groupRows, listenerRows} from '../src/global-accelerator.mjs';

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

test('a request names the Global Accelerator target, the Region and the service header', () => {
  const {path, options} = gaRequest('ListListeners', 'us-west-2', {AcceleratorArn: 'a'});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'GlobalAccelerator_V20180706.ListListeners');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Service'], 'globalaccelerator');
  assert.equal(options.headers['X-Simulator-Region'], 'us-west-2');
  assert.deepEqual(JSON.parse(options.body), {AcceleratorArn: 'a'});
});

test('gaAll keeps the first page tokenless and sends each NextToken on the next page', async () => {
  const {request, calls} = answering({Listeners: [{ListenerArn: 'a'}], NextToken: 't1'},
    {Listeners: [{ListenerArn: 'b'}], NextToken: 't2'}, {Listeners: [{ListenerArn: 'c'}]});
  const result = await gaAll(request, 'us-east-1', 'ListListeners', 'Listeners', {AcceleratorArn: 'x'}, undefined);
  assert.deepEqual(result.items.map(item => item.ListenerArn), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => JSON.parse(call.options.body)),
    [{AcceleratorArn: 'x'}, {AcceleratorArn: 'x', NextToken: 't1'}, {AcceleratorArn: 'x', NextToken: 't2'}]);
});

test('a list that never stops sending tokens is reported as truncated', async () => {
  const pages = Array.from({length: gaPageLimit}, () => ({EndpointGroups: [], NextToken: 'more'}));
  const {request, calls} = answering(...pages);
  const result = await gaAll(request, 'us-east-1', 'ListEndpointGroups', 'EndpointGroups', {}, undefined);
  assert.equal(result.truncated, true);
  assert.equal(calls.length, gaPageLimit);
});

test('an empty 204 body is an empty output and an error carries the service message', async () => {
  const {request} = answering(undefined, {status: 400, body: {__type: 'AssociatedEndpointGroupFoundException', message: 'still has endpoint groups'}});
  assert.deepEqual(await gaCall(request, 'us-east-1', 'DeleteEndpointGroup', {EndpointGroupArn: 'g'}), {});
  await assert.rejects(gaCall(request, 'us-east-1', 'DeleteListener', {ListenerArn: 'l'}), /still has endpoint groups/);
});

test('a list response without its member is refused', async () => {
  const {request} = answering({Accelerators: 'x'});
  await assert.rejects(gaAll(request, 'us-east-1', 'ListAccelerators', 'Accelerators', {}), /Invalid AWS Global Accelerator ListAccelerators/);
});

test('port ranges parse single ports and ranges and refuse malformed entries', () => {
  assert.deepEqual(gaPortRanges('80, 443 8000-8010'), [{FromPort: 80, ToPort: 80}, {FromPort: 443, ToPort: 443}, {FromPort: 8000, ToPort: 8010}]);
  for (const bad of ['', '0', '65536', '90-80', 'http', '1-2-3', Array.from({length: 11}, (_, i) => i + 1).join(',')]) {
    assert.throws(() => gaPortRanges(bad), undefined, bad);
  }
});

test('endpoint IDs are split, bounded to ten and refused when repeated', () => {
  assert.deepEqual(gaEndpointIds('i-01234567, eipalloc-01234567'), [{EndpointId: 'i-01234567'}, {EndpointId: 'eipalloc-01234567'}]);
  assert.deepEqual(gaEndpointIds(''), []);
  assert.throws(() => gaEndpointIds('i-01234567 i-01234567'), /twice/);
  assert.throws(() => gaEndpointIds(Array.from({length: 11}, (_, i) => 'i-0000000' + i).join(' ')), /at most 10/);
});

test('rows show what the API returned and refuse other shapes', () => {
  assert.deepEqual(acceleratorRows([{AcceleratorArn: 'a', Name: 'edge', Status: 'DEPLOYED', Enabled: false}]),
    [{arn: 'a', name: 'edge', status: 'DEPLOYED', enabled: false}]);
  assert.deepEqual(listenerRows([{ListenerArn: 'l', Protocol: 'UDP', ClientAffinity: 'NONE', PortRanges: [{FromPort: 80, ToPort: 80}, {FromPort: 1, ToPort: 9}]}]),
    [{arn: 'l', protocol: 'UDP', affinity: 'NONE', ports: '80, 1-9'}]);
  assert.deepEqual(groupRows([{EndpointGroupArn: 'g', EndpointGroupRegion: 'us-east-1', TrafficDialPercentage: 100, HealthCheckProtocol: 'TCP', HealthCheckPort: 80,
    EndpointDescriptions: [{EndpointId: 'i-01234567', Weight: 128, HealthState: 'INITIAL'}]}]),
    [{arn: 'g', region: 'us-east-1', dial: 100, health: 'TCP:80', endpoints: [{id: 'i-01234567', weight: 128, state: 'INITIAL'}]}]);
  assert.throws(() => acceleratorRows([{}]), /Invalid accelerator/);
  assert.throws(() => listenerRows([{ListenerArn: 'l'}]), /Invalid listener/);
  assert.throws(() => groupRows([{EndpointGroupArn: 'g'}]), /Invalid endpoint group/);
});
