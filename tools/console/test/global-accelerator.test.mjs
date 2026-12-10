import assert from 'node:assert/strict';
import {test} from 'node:test';
import fs from 'node:fs';
import vm from 'node:vm';
import {transformSync} from 'esbuild';
import * as ga from '../src/global-accelerator.mjs';
import {acceleratorRows, gaAll, gaCall, gaEndpointIds, gaErrorMessages, gaErrorState, gaKeep, gaLoadList, gaPageLimit, gaPortRanges, gaRegion, gaRequest, groupRows, listenerRows} from '../src/global-accelerator.mjs';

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

test('each list keeps its own named error and only that list clears it', () => {
  let errors = gaErrorState({}, 'listeners', 'listener list failed');
  errors = gaErrorState(errors, 'groups', 'group list failed');
  errors = gaErrorState(errors, 'accelerators', '');
  assert.deepEqual(gaErrorMessages(errors).map(item => [item.source, item.label[0], item.message]),
    [['listeners', 'Listeners', 'listener list failed'], ['groups', 'Endpoint groups', 'group list failed']]);
  errors = gaErrorState(errors, 'listeners', '');
  assert.deepEqual(gaErrorMessages(errors).map(item => item.source), ['groups']);
  assert.throws(() => gaErrorState(errors, 'other', 'x'), /Unknown error source/);
});

// failing answers every list read in us-west-2 and fails only the named operation.
function failing(operation) {
  const calls = [];
  const lists = {
    ListAccelerators: {Accelerators: [{AcceleratorArn: 'acc', Name: 'one'}]},
    ListListeners: {Listeners: [{ListenerArn: 'lis', PortRanges: [{FromPort: 80, ToPort: 80}]}]},
    ListEndpointGroups: {EndpointGroups: [{EndpointGroupArn: 'grp', EndpointGroupRegion: 'us-east-1', EndpointDescriptions: []}]},
  };
  const request = async (path, options) => {
    const name = options.headers['X-Amz-Target'].split('.')[1];
    calls.push({name, region: options.headers['X-Simulator-Region'], input: JSON.parse(options.body)});
    if (name === operation) return {ok: false, status: 400, text: async () => JSON.stringify({message: name + ' failed'})};
    return {ok: true, status: 200, text: async () => JSON.stringify(lists[name])};
  };
  return {request, calls};
}

test('each list is read with its own operation and parent, and its failure is reported under that list only', async () => {
  const sources = {accelerators: ['ListAccelerators', '', {}], listeners: ['ListListeners', 'acc', {AcceleratorArn: 'acc'}],
    groups: ['ListEndpointGroups', 'lis', {ListenerArn: 'lis'}]};
  for (const [broken, [operation]] of Object.entries(sources)) {
    const {request, calls} = failing(operation);
    let errors = {accelerators: 'old', listeners: 'old', groups: 'old', change: 'kept'};
    const published = {};
    for (const [source, [, parent]] of Object.entries(sources))
      await gaLoadList(request, source, parent, undefined, {report: (from, message) => { errors = gaErrorState(errors, from, message); },
        publish: found => { published[source] = found.rows.map(row => row.arn); }});
    assert.deepEqual(calls.map(call => [call.name, call.region, call.input]), Object.values(sources).map(([name, , input]) => [name, 'us-west-2', input]));
    assert.deepEqual(gaErrorMessages(errors).map(item => [item.source, item.label[0], item.message]),
      [[broken, {accelerators: 'Accelerators', listeners: 'Listeners', groups: 'Endpoint groups'}[broken], operation + ' failed'], ['change', 'Change', 'kept']]);
    const rows = {accelerators: ['acc'], listeners: ['lis'], groups: ['grp']};
    delete rows[broken];
    assert.deepEqual(published, rows);
  }
});

test('a list whose parent is not chosen reads nothing and clears its error; an aborted read reports nothing', async () => {
  const {request, calls} = failing('ListListeners');
  const reports = [];
  const sink = {report: (source, message) => reports.push([source, message]), publish: () => assert.fail('nothing to publish')};
  await gaLoadList(request, 'listeners', '', undefined, sink);
  await gaLoadList(request, 'groups', '', undefined, sink);
  assert.deepEqual(calls, []);
  assert.deepEqual(reports, [['listeners', ''], ['groups', '']]);
  const controller = new AbortController();
  const read = gaLoadList(request, 'listeners', 'acc', controller.signal, sink);
  controller.abort();
  await read;
  assert.deepEqual(reports, [['listeners', ''], ['groups', ''], ['listeners', '']]);
  await assert.rejects(gaLoadList(request, 'other', '', undefined, sink), /Unknown list/);
  assert.equal(gaKeep([{arn: 'a'}, {arn: 'b'}], 'b'), 'b');
  assert.equal(gaKeep([{arn: 'a'}, {arn: 'b'}], 'gone'), 'a');
  assert.equal(gaKeep([], 'gone'), '');
});

test('the panel and the generic catalog requests go to us-west-2 whatever Region is selected', async () => {
  assert.equal(gaRegion, 'us-west-2');
  const {request, calls} = answering({Accelerators: []});
  await gaAll(request, gaRegion, 'ListAccelerators', 'Accelerators', {}, undefined);
  assert.equal(calls[0].options.headers['X-Simulator-Region'], 'us-west-2');
  const source = fs.readFileSync(new URL('../src/catalog.jsx', import.meta.url), 'utf8');
  const compiled = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const view = {exports: {}};
  vm.runInNewContext(compiled, {module: view, exports: view.exports, console, URLSearchParams,
    require: id => id === './global-accelerator.mjs' ? ga : id === './i18n.jsx' ? {useLocale: () => ({t: en => en})} : {}});
  const service = {model: 'globalaccelerator', protocol: 'json', jsonVersion: '1.1', targetPrefix: 'GlobalAccelerator_V20180706', inputShapes: {}};
  const {options} = view.exports.buildCatalogRequest(service, {name: 'ListAccelerators', members: []}, {}, 'ap-northeast-1');
  assert.equal(options.headers['X-Simulator-Region'], 'us-west-2');
  const other = view.exports.buildCatalogRequest({...service, model: 'shield'}, {name: 'ListProtections', members: []}, {}, 'ap-northeast-1');
  assert.equal(other.options.headers['X-Simulator-Region'], 'ap-northeast-1');
});
