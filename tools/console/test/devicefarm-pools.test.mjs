import assert from 'node:assert/strict';
import {test} from 'node:test';
import fs from 'node:fs';
import vm from 'node:vm';
import {transformSync} from 'esbuild';
import * as df from '../src/devicefarm-pools.mjs';
import {dfAll, dfCall, dfErrorMessages, dfErrorState, dfKeep, dfLoadList, dfPageLimit, dfPoolInput, dfPoolsFor, dfRegion, dfRequest, poolRows, projectRows} from '../src/devicefarm-pools.mjs';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output?.status) return {ok: false, status: output.status, text: async () => JSON.stringify(output.body)};
    return {ok: true, status: 200, text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

test('a request names the Device Farm target, us-west-2 and the service header', () => {
  const {path, options} = dfRequest('ListDevicePools', {arn: 'p'});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'DeviceFarm_20150623.ListDevicePools');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Service'], 'devicefarm');
  assert.equal(options.headers['X-Simulator-Region'], 'us-west-2');
  assert.deepEqual(JSON.parse(options.body), {arn: 'p'});
});

test('dfAll keeps the first page tokenless and sends each nextToken on the next page', async () => {
  const {request, calls} = answering({devicePools: [{arn: 'a', rules: []}], nextToken: 't1'},
    {devicePools: [{arn: 'b', rules: []}], nextToken: 't2'}, {devicePools: [{arn: 'c', rules: []}]});
  const result = await dfAll(request, 'ListDevicePools', 'devicePools', {arn: 'p'});
  assert.deepEqual(result.items.map(item => item.arn), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => JSON.parse(call.options.body)), [{arn: 'p'}, {arn: 'p', nextToken: 't1'}, {arn: 'p', nextToken: 't2'}]);
});

test('a list that never stops sending tokens is reported as truncated', async () => {
  const {request, calls} = answering(...Array.from({length: dfPageLimit}, () => ({projects: [], nextToken: 'more'})));
  const result = await dfAll(request, 'ListProjects', 'projects', {});
  assert.equal(result.truncated, true);
  assert.equal(calls.length, dfPageLimit);
});

test('an empty body is an empty output, an error carries the service message, a bad list is refused', async () => {
  const {request} = answering(undefined, {status: 400, body: {__type: 'NotFoundException', message: 'pool was not found'}}, {projects: 'x'});
  assert.deepEqual(await dfCall(request, 'DeleteDevicePool', {arn: 'x'}), {});
  await assert.rejects(dfCall(request, 'DeleteDevicePool', {arn: 'x'}), /pool was not found/);
  await assert.rejects(dfAll(request, 'ListProjects', 'projects', {}), /Invalid AWS Device Farm ListProjects/);
});

test('rows show what the API returned and refuse other shapes', () => {
  assert.deepEqual(projectRows([{arn: 'p', name: 'app'}]), [{arn: 'p', name: 'app'}]);
  assert.deepEqual(poolRows([{arn: 'd', name: 'phones', type: 'PRIVATE', maxDevices: 3, rules: [{attribute: 'PLATFORM', operator: 'EQUALS', value: '"ANDROID"'}]}]),
    [{arn: 'd', name: 'phones', type: 'PRIVATE', description: '', maxDevices: 3, rules: ['PLATFORM EQUALS "ANDROID"']}]);
  assert.throws(() => projectRows([{}]), /Invalid project/);
  assert.throws(() => poolRows([{arn: 'd'}]), /Invalid device pool/);
});

test('a pool input carries one documented rule and an optional whole maximum', () => {
  assert.deepEqual(dfPoolInput('p', 'n', 'OS_VERSION', 'GREATER_THAN', '"12"', ''),
    {projectArn: 'p', name: 'n', rules: [{attribute: 'OS_VERSION', operator: 'GREATER_THAN', value: '"12"'}]});
  assert.equal(dfPoolInput('p', 'n', 'PLATFORM', 'EQUALS', 'x', ' 5 ').maxDevices, 5);
  assert.throws(() => dfPoolInput('', 'n', 'PLATFORM', 'EQUALS', 'x', ''), /Choose a project/);
  assert.throws(() => dfPoolInput('p', 'n', 'PLATFORM', 'CONTAINS', 'x', ''), /does not support/);
  assert.throws(() => dfPoolInput('p', 'n', 'PLATFORM', 'EQUALS', 'x', '2.5'), /whole number/);
});

test('each list keeps its own named error and only that list clears it', () => {
  let errors = dfErrorState({}, 'pools', 'pool list failed');
  errors = dfErrorState(errors, 'change', 'create failed');
  errors = dfErrorState(errors, 'projects', '');
  assert.deepEqual(dfErrorMessages(errors).map(item => [item.source, item.label[0], item.message]),
    [['pools', 'Device pools', 'pool list failed'], ['change', 'Change', 'create failed']]);
  errors = dfErrorState(errors, 'pools', '');
  assert.deepEqual(dfErrorMessages(errors).map(item => item.source), ['change']);
  assert.throws(() => dfErrorState(errors, 'other', 'x'), /Unknown error source/);
});

test('lists read their own operation and parent; a failure is reported under that list only', async () => {
  const calls = [];
  const request = async (path, options) => {
    const name = options.headers['X-Amz-Target'].split('.')[1];
    calls.push([name, options.headers['X-Simulator-Region'], JSON.parse(options.body)]);
    if (name === 'ListDevicePools') return {ok: false, status: 400, text: async () => JSON.stringify({message: 'pools failed'})};
    return {ok: true, status: 200, text: async () => JSON.stringify({projects: [{arn: 'p', name: 'app'}]})};
  };
  let errors = {change: 'kept'};
  const published = {};
  for (const [source, parent] of [['projects', ''], ['pools', 'p']])
    await dfLoadList(request, source, parent, undefined, {report: (from, message) => { errors = dfErrorState(errors, from, message); },
      publish: found => { published[source] = found; }});
  assert.deepEqual(calls, [['ListProjects', 'us-west-2', {}], ['ListDevicePools', 'us-west-2', {arn: 'p'}]]);
  assert.deepEqual(published, {projects: {parent: '', rows: [{arn: 'p', name: 'app'}], truncated: false}});
  assert.deepEqual(dfErrorMessages(errors).map(item => [item.source, item.message]), [['pools', 'pools failed'], ['change', 'kept']]);
  await assert.rejects(dfLoadList(request, 'other', '', undefined, {report() {}, publish() {}}), /Unknown list/);
});

test('a late pool answer for an earlier project is never shown under the current one', async () => {
  let release;
  const slow = new Promise(resolve => { release = resolve; });
  const request = async (path, options) => {
    const input = JSON.parse(options.body);
    if (input.arn === 'first') await slow;
    return {ok: true, status: 200, text: async () => JSON.stringify({devicePools: [{arn: input.arn + '-pool', rules: []}]})};
  };
  let shown = null;
  const reports = [];
  const sink = {report: (source, message) => reports.push([source, message]), publish: found => { shown = found; }};
  const first = new AbortController();
  const late = dfLoadList(request, 'pools', 'first', first.signal, sink);
  // The selection changes to "second" while "first" is loading: the effect
  // cleanup aborts the first read, then the second read publishes.
  first.abort();
  await dfLoadList(request, 'pools', 'second', new AbortController().signal, sink);
  release();
  await late;
  assert.deepEqual(shown.rows.map(row => row.arn), ['second-pool']);
  assert.equal(dfPoolsFor(shown, 'second'), shown);
  // Even an answer that was not aborted is shown only under its own project.
  assert.equal(dfPoolsFor({parent: 'first', rows: []}, 'second'), null);
  assert.equal(dfPoolsFor(null, 'second'), null);
  assert.deepEqual(reports, [['pools', ''], ['pools', '']]);
});

test('a pool list without a chosen project reads nothing; the chosen ARN is kept while listed', async () => {
  const {request, calls} = answering();
  const reports = [];
  await dfLoadList(request, 'pools', '', undefined, {report: (s, m) => reports.push([s, m]), publish: () => assert.fail('nothing')});
  assert.deepEqual(calls, []);
  assert.deepEqual(reports, [['pools', '']]);
  assert.equal(dfKeep([{arn: 'a'}, {arn: 'b'}], 'b'), 'b');
  assert.equal(dfKeep([{arn: 'a'}], 'gone'), 'a');
  assert.equal(dfKeep([], 'gone'), '');
});

test('the generic catalog requests for Device Farm go to us-west-2 whatever Region is selected', () => {
  assert.equal(dfRegion, 'us-west-2');
  const source = fs.readFileSync(new URL('../src/catalog.jsx', import.meta.url), 'utf8');
  const compiled = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const view = {exports: {}};
  vm.runInNewContext(compiled, {module: view, exports: view.exports, console, URLSearchParams,
    require: id => id === './devicefarm-pools.mjs' ? df : id === './i18n.jsx' ? {useLocale: () => ({t: en => en})} : {}});
  const service = {model: 'devicefarm', protocol: 'json', jsonVersion: '1.1', targetPrefix: 'DeviceFarm_20150623', inputShapes: {}};
  const {options} = view.exports.buildCatalogRequest(service, {name: 'ListProjects', members: []}, {}, 'ap-northeast-1');
  assert.equal(options.headers['X-Simulator-Region'], 'us-west-2');
  const other = view.exports.buildCatalogRequest({...service, model: 'shield'}, {name: 'ListProtections', members: []}, {}, 'ap-northeast-1');
  assert.equal(other.options.headers['X-Simulator-Region'], 'ap-northeast-1');
});
