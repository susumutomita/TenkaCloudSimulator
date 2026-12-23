import assert from 'node:assert/strict';
import test from 'node:test';
import {swAssetDetail, swAssetRows, swCall, swLatestLoader, swListAll, swModelRows, swParse, swPropertyRows, swRequest, swStatusType, swTime, swValueText}
  from '../src/sitewise-assets.mjs';

function respond(status, body, errorType) {
  return {ok: status >= 200 && status < 300, status, headers: {get: name => name === 'x-amzn-errortype' ? errorType || null : null},
    text: async () => body === undefined ? '' : JSON.stringify(body)};
}

const modelId = '11111111-1111-4111-8111-111111111111';
const assetId = '22222222-2222-4222-8222-222222222222';

test('requests are GETs that name the service and the Region', () => {
  const {path, options} = swRequest('ap-northeast-1', '/asset-models');
  assert.equal(path, '/asset-models');
  assert.equal(options.method, 'GET');
  assert.equal(options.headers['X-Simulator-Service'], 'iotsitewise');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
});

test('an empty body is an empty object and a non-object body is refused', () => {
  assert.deepEqual(swParse(''), {});
  assert.deepEqual(swParse(' '), {});
  assert.throws(() => swParse('[]'), /Unexpected/);
  assert.throws(() => swParse('null'), /Unexpected/);
});

test('failures carry the error type header and the message', async () => {
  const failing = async () => respond(404, {message: 'The asset was not found.'}, 'ResourceNotFoundException:http://internal');
  await assert.rejects(swCall(failing, 'us-east-1', '/assets/' + assetId), /^Error: ResourceNotFoundException: The asset was not found\.$/);
  await assert.rejects(swCall(async () => respond(500), 'us-east-1', '/x'), /HTTP 500/);
  assert.deepEqual(await swCall(async () => respond(200), 'us-east-1', '/x'), {});
});

test('lists follow every nextToken: the first request is tokenless and each token goes to the next request', async () => {
  const paths = [];
  const pages = [{assetSummaries: [{id: 'a'}], nextToken: 't 1'}, {assetSummaries: [{id: 'b'}], nextToken: 't2'}, {assetSummaries: [{id: 'c'}]}];
  const request = async path => {paths.push(path); return respond(200, pages[paths.length - 1]);};
  const items = await swListAll(request, 'us-east-1', '/assets?assetModelId=' + modelId, 'assetSummaries');
  assert.deepEqual(items.map(i => i.id), ['a', 'b', 'c']);
  assert.deepEqual(paths, ['/assets?assetModelId=' + modelId, '/assets?assetModelId=' + modelId + '&nextToken=t%201', '/assets?assetModelId=' + modelId + '&nextToken=t2']);
  const plain = [];
  await swListAll(async path => {plain.push(path); return respond(200, plain.length === 1 ? {assetModelSummaries: [], nextToken: 'x'} : {assetModelSummaries: []});},
    'us-east-1', '/asset-models', 'assetModelSummaries');
  assert.deepEqual(plain, ['/asset-models', '/asset-models?nextToken=x']);
  await assert.rejects(swListAll(async () => respond(200, {assetSummaries: [], nextToken: 'same'}), 'us-east-1', '/assets', 'assetSummaries'), /same nextToken/);
  await assert.rejects(swListAll(async () => respond(200, {assetSummaries: 'x'}), 'us-east-1', '/assets', 'assetSummaries'), /Invalid/);
});

test('rows, values and times are projected from the wire shapes', () => {
  assert.equal(swTime(1700000000.5), '2023-11-14T22:13:20.500Z');
  assert.equal(swTime('x'), '');
  assert.deepEqual(swModelRows([{id: modelId, name: 'Pump', status: {state: 'ACTIVE'}, creationDate: 1700000000}]),
    [{id: modelId, name: 'Pump', status: 'ACTIVE', created: '2023-11-14T22:13:20.000Z'}]);
  assert.deepEqual(swAssetRows([{id: assetId, name: 'P1', status: {state: 'CREATING'}}]), [{id: assetId, name: 'P1', status: 'CREATING', created: ''}]);
  assert.equal(swValueText({doubleValue: 1.5}), '1.5');
  assert.equal(swValueText({integerValue: 0}), '0');
  assert.equal(swValueText({booleanValue: false}), 'false');
  assert.equal(swValueText({stringValue: ''}), '');
  assert.equal(swValueText({nullValue: {valueType: 'D'}}), 'null (D)');
  assert.equal(swValueText(undefined), '');
  const rows = swPropertyRows({assetProperties: [{id: 'p1', name: 'flow', dataType: 'DOUBLE', unit: 'L'}, {id: 'p2', name: 'serial', dataType: 'STRING'}]},
    {p1: {value: {doubleValue: 2}, timestamp: {timeInSeconds: 1700000000, offsetInNanos: 250000000}, quality: 'UNCERTAIN'}});
  assert.deepEqual(rows, [{id: 'p1', name: 'flow', dataType: 'DOUBLE', unit: 'L', value: '2', quality: 'UNCERTAIN', time: '2023-11-14T22:13:20.250Z'},
    {id: 'p2', name: 'serial', dataType: 'STRING', unit: '', value: '', quality: '', time: ''}]);
  assert.equal(swStatusType('ACTIVE'), 'success');
  assert.equal(swStatusType('FAILED'), 'error');
  assert.equal(swStatusType('CREATING'), 'in-progress');
  assert.equal(swStatusType(''), 'pending');
});

test('an asset detail reads the asset and the current value of each property', async () => {
  const paths = [];
  const request = async path => {
    paths.push(path);
    if (path.startsWith('/assets/')) return respond(200, {assetId, assetProperties: [{id: 'p1', name: 'flow', dataType: 'DOUBLE'}, {id: 'p2', name: 'idle', dataType: 'BOOLEAN'}]});
    return respond(200, path.endsWith('p1') ? {propertyValue: {value: {doubleValue: 3}, timestamp: {timeInSeconds: 1700000000}}} : {});
  };
  const detail = await swAssetDetail(request, 'us-east-1', assetId);
  assert.deepEqual(detail.rows.map(r => [r.name, r.value, r.quality]), [['flow', '3', 'GOOD'], ['idle', '', '']]);
  assert.deepEqual(paths, ['/assets/' + assetId, '/properties/latest?assetId=' + assetId + '&propertyId=p1', '/properties/latest?assetId=' + assetId + '&propertyId=p2']);
  await assert.rejects(swAssetDetail(request, 'us-east-1', '../x'), /Invalid asset ID/);
});

test('a selection change drops the earlier selection even when its response resolves last', async () => {
  const loader = swLatestLoader();
  const applied = [], failed = [];
  let releaseFirst, firstSignal;
  const first = loader.run(signal => {firstSignal = signal; return new Promise(resolve => {releaseFirst = resolve;});}, v => applied.push(v), e => failed.push(e));
  const second = loader.run(async () => 'second asset', v => applied.push(v), e => failed.push(e));
  await second;
  assert.equal(firstSignal.aborted, true);
  releaseFirst('first asset');
  await first;
  assert.deepEqual(applied, ['second asset']);
  let rejectOld;
  const older = loader.run(() => new Promise((_, reject) => {rejectOld = reject;}), v => applied.push(v), e => failed.push(e));
  const newer = loader.run(async () => 'third asset', v => applied.push(v), e => failed.push(e));
  await newer;
  rejectOld(Error('stale'));
  await older;
  assert.deepEqual(applied, ['second asset', 'third asset']);
  assert.deepEqual(failed, []);
  await loader.run(async () => {throw Error('broken');}, v => applied.push(v), e => failed.push(e.message));
  assert.deepEqual(failed, ['broken']);
  // Clearing a section aborts its load and drops the late result.
  let releaseLate, lateSignal;
  const late = loader.run(signal => {lateSignal = signal; return new Promise(resolve => {releaseLate = resolve;});}, v => applied.push(v), e => failed.push(e));
  loader.abort();
  assert.equal(lateSignal.aborted, true);
  releaseLate('cleared');
  await late;
  assert.deepEqual(applied, ['second asset', 'third asset']);
});
