import test from 'node:test';
import assert from 'node:assert/strict';
import {activationKeyFrom, activationPath, batches, bytesOfGiB, collect, errorText, freeDisks, gatewayRows, mountCommand, operationRequest, parseBody,
  selectionGuard, sizeGiB, stateType, validBarcode, validTarget} from '../src/storagegateway.mjs';

test('an empty or 204 body is an empty object and anything else must be a JSON object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"GatewayARN":"a"}'), {GatewayARN: 'a'});
  for (const bad of ['[]', 'null', '7']) assert.throws(() => parseBody(bad), /Unexpected Storage Gateway response/, bad);
});

test('errors carry the message and the ErrorCode of InvalidGatewayRequestException', () => {
  assert.equal(errorText(400, {message: 'shut down', error: {errorCode: 'GatewayNotConnected'}}), 'shut down (GatewayNotConnected)');
  assert.equal(errorText(403, {Message: 'denied'}), 'denied');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('requests use the JSON 1.1 target of the 2013-06-30 API and the console Region', () => {
  const {path, options} = operationRequest('ListGateways', 'ap-northeast-1', {Limit: 2});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'StorageGateway_20130630.ListGateways');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(options.body, '{"Limit":2}');
  assert.equal(operationRequest('ListGateways', 'us-east-1').options.body, '{}');
});

test('the mount command needs the port of the share and a path that a shell takes as it is', () => {
  const ports = [{protocol: 'redis', resource: 'share', port: 1, address: '127.0.0.1'}, {protocol: 'nfs', resource: 'share', port: 2049, address: '127.0.0.1'}];
  assert.equal(mountCommand({FileShareARN: 'share', Path: '/b-0f'}, ports),
    'sudo mount -t nfs -o vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2049,nolock,hard 127.0.0.1:/b-0f /mnt/share');
  assert.equal(mountCommand({FileShareARN: 'other', Path: '/b-0f'}, ports), '');
  for (const Path of ['/a b', '/a;b', '/$(a)', '/a/b', '', undefined]) assert.equal(mountCommand({FileShareARN: 'share', Path}, ports), '', Path);
});

test('the activation key is read from the URL the appliance redirected to', () => {
  assert.equal(activationPath('us-east-1'), '/_simulator/v1/storagegateway/activation?activationRegion=us-east-1');
  assert.equal(activationKeyFrom('http://127.0.0.1:8080/_simulator/console/?activationKey=AB12C-DE34F-GH56I-JK78L-MN90O&activationRegion=us-east-1#/storagegateway'), 'AB12C-DE34F-GH56I-JK78L-MN90O');
  assert.equal(activationKeyFrom('/_simulator/console/'), '');
  assert.equal(activationKeyFrom('http://['), '');
});

test('collect sends no marker first, follows Marker, and NextMarker for ListFileShares, through every page', async () => {
  const seen = [];
  const pages = {'': {Gateways: [{GatewayARN: 'a'}], Marker: 'm1'}, m1: {Gateways: [{GatewayARN: 'b'}], Marker: 'm2'}, m2: {Gateways: [{GatewayARN: 'c'}]}};
  const call = async (operation, input) => {seen.push([operation, input]); return pages[input.Marker || ''];};
  assert.deepEqual((await collect(call, 'ListGateways', {}, 'Gateways')).map(g => g.GatewayARN), ['a', 'b', 'c']);
  assert.deepEqual(seen, [['ListGateways', {}], ['ListGateways', {Marker: 'm1'}], ['ListGateways', {Marker: 'm2'}]]);
  const shares = {'': {FileShareInfoList: [{FileShareARN: 's1'}], NextMarker: 'n1'}, n1: {Marker: 'n1', FileShareInfoList: [{FileShareARN: 's2'}]}};
  const sent = [];
  assert.deepEqual((await collect(async (op, input) => {sent.push(input); return shares[input.Marker || ''];}, 'ListFileShares', {GatewayARN: 'g'}, 'FileShareInfoList')).length, 2);
  assert.deepEqual(sent, [{GatewayARN: 'g'}, {GatewayARN: 'g', Marker: 'n1'}]);
  // An empty 204-like body ends the list.
  assert.deepEqual(await collect(async () => ({}), 'ListTapes', {}, 'TapeInfos'), []);
});

test('collect refuses a repeated marker and an endless list', async () => {
  await assert.rejects(collect(async () => ({Gateways: [], Marker: 'same'}), 'ListGateways', {}, 'Gateways'), /repeated/);
  let n = 0;
  await assert.rejects(collect(async () => ({Gateways: [], Marker: 'p' + n++}), 'ListGateways', {}, 'Gateways'), /more than 40 pages/);
});

test('sizes, barcodes and target names follow the documented bounds and model patterns', () => {
  assert.deepEqual(['99', '100', '15360', '15361', '1.5', 'x', ''].map(v => bytesOfGiB(v, 100, 15360)),
    [NaN, 100 * 1024 ** 3, 15360 * 1024 ** 3, NaN, NaN, NaN, NaN]);
  assert.equal(sizeGiB(161061273600), 150);
  assert.equal(sizeGiB(undefined), '');
  for (const ok of ['ABCDE', 'TAPE0001', 'A1B2C3D4E5F6G7H8']) assert.equal(validBarcode(ok), true, ok);
  for (const bad of ['ABCD', 'abcde', 'A1B2C3D4E5F6G7H8I', 'AB-CD']) assert.equal(validBarcode(bad), false, bad);
  for (const ok of ['data', 'a.b-c;d']) assert.equal(validTarget(ok), true, ok);
  for (const bad of ['', 'Data', 'a b']) assert.equal(validTarget(bad), false, bad);
});

test('rows, disks and states show what the service returned', () => {
  assert.deepEqual(gatewayRows([{GatewayARN: 'a', GatewayId: 'sgw-1', GatewayName: 'n', GatewayType: 'VTL'}, {GatewayARN: 'b'}]),
    [{arn: 'a', id: 'sgw-1', name: 'n', type: 'VTL'}, {arn: 'b', id: undefined, name: '', type: ''}]);
  assert.deepEqual(freeDisks([{DiskId: 'd1', DiskAllocationType: 'CACHE_STORAGE'}, {DiskId: 'd2'}]), ['d2']);
  assert.deepEqual(['RUNNING', 'SHUTDOWN', 'AVAILABLE', 'X', ''].map(stateType), ['success', 'stopped', 'success', 'info', 'pending']);
  assert.deepEqual(batches([1, 2, 3], 2), [[1, 2], [3]]);
});

test('a detail response for an earlier selection that resolves last is dropped', async () => {
  const guard = selectionGuard();
  const shown = [];
  let releaseFirst;
  const first = new Promise(resolve => {releaseFirst = resolve;});
  const load = async (arn, response) => {
    const ticket = guard.begin();
    const body = await response;
    if (guard.current(ticket)) shown.push(arn + ':' + body);
  };
  const a = load('gateway-a', first);
  const b = load('gateway-b', Promise.resolve('b-detail'));
  await b;
  releaseFirst('a-detail');
  await a;
  assert.deepEqual(shown, ['gateway-b:b-detail']);
  // Clearing the selection (a new ticket without a load) also drops the pending one.
  let release;
  const pending = load('gateway-c', new Promise(resolve => {release = resolve;}));
  guard.begin();
  release('c-detail');
  await pending;
  assert.deepEqual(shown, ['gateway-b:b-detail']);
});
