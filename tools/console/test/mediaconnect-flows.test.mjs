import assert from 'node:assert/strict';
import {test} from 'node:test';
import {flowDetail, flowRows, latestSelection, mcAllFlows, mcCall, mcPageLimit, mcPort, mcRequest, toggledStatus} from '../src/mediaconnect-flows.mjs';

const flow = 'arn:aws:mediaconnect:us-east-1:000000000000:flow:abc123def456:game';
const source = 'arn:aws:mediaconnect:us-east-1:000000000000:source:s1:primary';
const output = 'arn:aws:mediaconnect:us-east-1:000000000000:output:o1:out-a';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const next = outputs.shift();
    if (next instanceof Error) throw next;
    return {text: async () => next === undefined ? '' : JSON.stringify(next)};
  };
  return {request, calls};
}

test('requests use the official methods, paths and bodies', () => {
  const list = mcRequest('ListFlows', 'ap-northeast-1', {nextToken: 't 1'});
  assert.equal(list.path, '/v1/flows?nextToken=t%201');
  assert.equal(list.method, 'GET');
  assert.equal(list.headers['X-Simulator-Service'], 'mediaconnect');
  assert.equal(list.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(mcRequest('ListFlows', 'us-east-1', {}).path, '/v1/flows');
  const created = mcRequest('CreateFlow', 'us-east-1', {name: 'game', source: {name: 'primary', protocol: 'rtp'}});
  assert.equal(created.method, 'POST');
  assert.equal(created.path, '/v1/flows');
  assert.deepEqual(JSON.parse(created.body), {name: 'game', source: {name: 'primary', protocol: 'rtp'}});
  assert.equal(created.headers['Content-Type'], 'application/json');
  assert.equal(mcRequest('DescribeFlow', 'us-east-1', {flowArn: flow}).path, '/v1/flows/' + encodeURIComponent(flow));
  assert.equal(mcRequest('DeleteFlow', 'us-east-1', {flowArn: flow}).method, 'DELETE');
  const added = mcRequest('AddFlowOutputs', 'us-east-1', {flowArn: flow, outputs: [{name: 'o'}]});
  assert.equal(added.path, '/v1/flows/' + encodeURIComponent(flow) + '/outputs');
  assert.deepEqual(JSON.parse(added.body), {outputs: [{name: 'o'}]});
  const updated = mcRequest('UpdateFlowOutput', 'us-east-1', {flowArn: flow, outputArn: output, outputStatus: 'DISABLED'});
  assert.equal(updated.method, 'PUT');
  assert.equal(updated.path, '/v1/flows/' + encodeURIComponent(flow) + '/outputs/' + encodeURIComponent(output));
  assert.deepEqual(JSON.parse(updated.body), {outputStatus: 'DISABLED'});
  assert.equal(mcRequest('RemoveFlowOutput', 'us-east-1', {flowArn: flow, outputArn: output}).method, 'DELETE');
  for (const [operation, verb] of [['StartFlow', 'start'], ['StopFlow', 'stop']]) {
    const switched = mcRequest(operation, 'us-east-1', {flowArn: flow});
    assert.deepEqual([switched.method, switched.path], ['POST', '/v1/flows/' + verb + '/' + encodeURIComponent(flow)]);
  }
  assert.throws(() => mcRequest('CreateBridge', 'us-east-1', {}), /Unsupported/);
});

test('an empty response body reads as an empty output', async () => {
  const {request} = answering(undefined);
  assert.deepEqual(await mcCall(request, 'us-east-1', 'RemoveFlowOutput', {flowArn: flow, outputArn: output}), {});
});

test('the flow list follows nextToken and reports truncation after the page limit', async () => {
  const summary = {flowArn: flow, name: 'game', status: 'STANDBY', availabilityZone: 'us-east-1a'};
  const {request, calls} = answering({flows: [summary], nextToken: 'n1'}, {flows: [summary]});
  const found = await mcAllFlows(request, 'us-east-1');
  assert.equal(found.items.length, 2);
  assert.equal(found.truncated, false);
  assert.equal(calls[1].path, '/v1/flows?nextToken=n1');
  const endless = answering(...Array.from({length: mcPageLimit}, () => ({flows: [], nextToken: 'again'})));
  assert.equal((await mcAllFlows(endless.request, 'us-east-1')).truncated, true);
  await assert.rejects(mcAllFlows(answering({}).request, 'us-east-1'), /Invalid/);
  await assert.rejects(mcAllFlows(answering(new Error('offline')).request, 'us-east-1'), /offline/);
});

test('rows and details keep only checked fields', () => {
  assert.deepEqual(flowRows([{flowArn: flow, name: 'game', status: 'STANDBY', availabilityZone: 'us-east-1a'}]),
    [{arn: flow, name: 'game', status: 'STANDBY', zone: 'us-east-1a'}]);
  assert.throws(() => flowRows([{flowArn: 'arn:aws:iot:us-east-1:000000000000:thing/x', name: 'x', status: 'STANDBY'}]), /Invalid/);
  const detail = flowDetail({flow: {flowArn: flow, name: 'game', status: 'STANDBY', availabilityZone: 'us-east-1a', flowSize: 'MEDIUM',
    maintenance: {maintenanceDay: 'Tuesday', maintenanceStartHour: '03:00'},
    sources: [{sourceArn: source, name: 'primary', ingestPort: 5000, whitelistCidr: '10.0.0.0/16', transport: {protocol: 'rtp'}}],
    outputs: [{outputArn: output, name: 'out-a', destination: '198.51.100.10', port: 5004, outputStatus: 'ENABLED', transport: {protocol: 'rtp'}},
      {outputArn: output.replace('o1', 'o2'), name: 'listener', port: 7000, outputStatus: 'DISABLED', transport: {protocol: 'srt-listener'}}]}});
  assert.equal(detail.maintenance, 'Tuesday 03:00');
  assert.deepEqual(detail.sources, [{arn: source, name: 'primary', protocol: 'rtp', port: '5000', allowed: '10.0.0.0/16'}]);
  assert.equal(detail.outputs[0].destination, '198.51.100.10:5004');
  assert.equal(detail.outputs[1].destination, '7000');
  assert.equal(detail.outputs[1].status, 'DISABLED');
  const bare = flowDetail({flow: {flowArn: flow, name: 'game', status: 'STANDBY'}});
  assert.deepEqual([bare.zone, bare.size, bare.maintenance, bare.sources, bare.outputs], ['-', '-', '-', [], []]);
  assert.deepEqual(bare.errors, []);
  assert.deepEqual(flowDetail({flow: {flowArn: flow, name: 'game', status: 'ERROR'}, messages: {errors: ['No transport.']}}).errors, ['No transport.']);
  assert.throws(() => flowDetail({}), /Invalid/);
  assert.throws(() => flowDetail({flow: {flowArn: flow, name: 'g', status: 'STANDBY', sources: [{sourceArn: output, name: 'x'}]}}), /source/);
  assert.throws(() => flowDetail({flow: {flowArn: flow, name: 'g', status: 'STANDBY', outputs: [{outputArn: source, name: 'x'}]}}), /output/);
});

test('output status toggles and ports are checked before sending', () => {
  assert.equal(toggledStatus('ENABLED'), 'DISABLED');
  assert.equal(toggledStatus('DISABLED'), 'ENABLED');
  assert.equal(mcPort(''), undefined);
  assert.equal(mcPort('1'), 1);
  assert.equal(mcPort('65535'), 65535);
  for (const bad of ['0', '65536', '5.5', '-1', 'x']) assert.throws(() => mcPort(bad), /port/);
});

test('only the latest selection is current and earlier loads are aborted', () => {
  const selection = latestSelection();
  const first = selection.begin('a');
  const second = selection.begin('b');
  assert.equal(first.controller.signal.aborted, true);
  assert.equal(selection.current(first), false);
  assert.equal(selection.current(second), true);
  selection.clear();
  assert.equal(selection.current(second), false);
});
