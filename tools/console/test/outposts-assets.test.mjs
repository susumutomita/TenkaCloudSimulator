import test from 'node:test';
import assert from 'node:assert/strict';
import {INVENTORY, OutpostsInventoryView, inventoryList, inventoryPath, readableError, validOutpostId} from '../src/outposts-assets.mjs';

const first = 'op-0123456789abcdef0';
const second = 'op-fedcba98765432100';
const arn = 'arn:aws:outposts:us-east-1:000000000000:outpost/' + first;

function reply(status, body) {
  return {ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body)};
}

test('an Outpost is named by its op- identifier or its ARN, as the model pattern says', () => {
  assert.ok(validOutpostId(first));
  assert.ok(validOutpostId(arn));
  assert.ok(validOutpostId('  ' + first + ' '));
  for (const bad of ['', 'op-123', 'op-0123456789abcdef', 'op-0123456789ABCDEF0', 'os-0123456789abcdef0', 'arn:aws:outposts:us-east-1:000000000000:site/' + first, first + 'x']) {
    assert.equal(validOutpostId(bad), false, bad);
  }
});

test('the request path escapes an ARN and carries a NextToken only when one is given', () => {
  assert.equal(inventoryPath(first, 'assets'), '/outposts/' + first + '/assets');
  assert.equal(inventoryPath(arn, 'assetInstances', '3##ab c'), '/outposts/' + encodeURIComponent(arn) + '/assetInstances?NextToken=3%23%23ab%20c');
});

test('a list follows every NextToken: the first page has none, each later page carries the one before it', async () => {
  const seen = [];
  const pages = [{Assets: [{AssetId: 'a1'}], NextToken: '1##x'}, {Assets: [{AssetId: 'a2'}], NextToken: '2##y'}, {Assets: [{AssetId: 'a3'}]}];
  const request = async (path, options) => {
    seen.push(path);
    assert.equal(options.method, 'GET');
    assert.equal(options.headers['X-Simulator-Service'], 'outposts');
    assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
    return reply(200, pages[seen.length - 1]);
  };
  const items = await inventoryList(request, 'ap-northeast-1', first, INVENTORY[0]);
  assert.deepEqual(items.map(item => item.AssetId), ['a1', 'a2', 'a3']);
  assert.deepEqual(seen, ['/outposts/' + first + '/assets', '/outposts/' + first + '/assets?NextToken=1%23%23x', '/outposts/' + first + '/assets?NextToken=2%23%23y']);
});

test('an error reply, an unreadable body and a reply without the list member are reported', async () => {
  await assert.rejects(inventoryList(async () => reply(404, {Message: 'The outpost op-0 does not exist.'}), 'us-east-1', first, INVENTORY[0]), /does not exist/);
  await assert.rejects(inventoryList(async () => reply(502, '<html>proxy</html>'), 'us-east-1', first, INVENTORY[0]), /HTTP 502/);
  await assert.rejects(inventoryList(async () => reply(200, '<html>proxy</html>'), 'us-east-1', first, INVENTORY[0]), /HTTP 200/);
  await assert.rejects(inventoryList(async () => reply(200), 'us-east-1', first, INVENTORY[1]), /Unexpected ListAssetInstances response/);
});

test('the view shows both empty lists the simulator returns for a stored Outpost', async () => {
  const calls = [];
  const view = new OutpostsInventoryView(async path => { calls.push(path); return reply(200, path.endsWith('/assets') ? {Assets: []} : {AssetInstances: []}); }, 'us-east-1');
  await view.load(first);
  assert.deepEqual(view.state.Assets, []);
  assert.deepEqual(view.state.AssetInstances, []);
  assert.equal(view.state.AssetsError, null);
  assert.equal(view.state.loading, false);
  assert.deepEqual(calls.sort(), ['/outposts/' + first + '/assetInstances', '/outposts/' + first + '/assets']);
});

test('each list keeps its own error: a refused ListAssetInstances does not hide the assets', async () => {
  const view = new OutpostsInventoryView(async path => path.endsWith('/assets') ? reply(200, {Assets: [{AssetId: 'a1'}]}) : reply(403, {Message: 'denied'}), 'us-east-1');
  await view.load(first);
  assert.deepEqual(view.state.Assets, [{AssetId: 'a1'}]);
  assert.equal(view.state.AssetsError, null);
  assert.equal(view.state.AssetInstances, null, 'a failed list shows no table');
  assert.equal(view.state.AssetInstancesError, 'denied');
});

test('an error thrown by the console request helper is shown with its status and the service message', async () => {
  const thrown = Error('404: {"Message":"The outpost op-00000000000000000 does not exist."}');
  assert.equal(readableError(thrown), '404: The outpost op-00000000000000000 does not exist.');
  assert.equal(readableError(Error('403: {"message":"denied"}')), '403: denied');
  assert.equal(readableError(Error('HTTP 502')), 'HTTP 502');
  assert.equal(readableError(Error('500: {not json}')), '500: {not json}');
  const view = new OutpostsInventoryView(async () => { throw thrown; }, 'us-east-1');
  await view.load(first);
  assert.equal(view.state.AssetsError, '404: The outpost op-00000000000000000 does not exist.');
  assert.equal(view.state.Assets, null);
  assert.equal(view.state.AssetInstances, null);
});

test('loading another Outpost aborts the first and drops its answer when it resolves last', async () => {
  const pending = {};
  const signals = {};
  const request = (path, options) => new Promise(resolve => {
    const owner = path.includes(first) ? first : second;
    signals[owner] = options.signal;
    (pending[owner] ??= []).push(() => resolve(reply(200, path.endsWith('/assets') ? {Assets: [{AssetId: owner}]} : {AssetInstances: [{InstanceId: 'i-' + owner.slice(3)}]})));
  });
  const view = new OutpostsInventoryView(request, 'us-east-1');
  const one = view.load(first);
  const two = view.load(second);
  assert.equal(signals[first].aborted, true);
  assert.equal(view.state.outpost, second);
  pending[second].forEach(release => release());
  await two;
  pending[first].forEach(release => release());
  await one;
  assert.deepEqual(view.state.Assets, [{AssetId: second}]);
  assert.deepEqual(view.state.AssetInstances, [{InstanceId: 'i-' + second.slice(3)}]);
  assert.equal(view.state.loading, false);
});

test('an error of the earlier Outpost that arrives late is dropped as well', async () => {
  const failFirst = [];
  const request = path => path.includes(first)
    ? new Promise((_, reject) => { failFirst.push(reject); })
    : Promise.resolve(reply(200, path.endsWith('/assets') ? {Assets: []} : {AssetInstances: []}));
  const view = new OutpostsInventoryView(request, 'us-east-1');
  const one = view.load(first);
  await view.load(second);
  failFirst.forEach(reject => reject(Error('late failure')));
  await one;
  assert.equal(view.state.AssetsError, null);
  assert.equal(view.state.AssetInstancesError, null);
  assert.deepEqual(view.state.Assets, []);
});

test('an identifier that is not an Outpost clears the lists and sends nothing; dispose stops notifications', async () => {
  let sent = 0;
  const notes = [];
  const view = new OutpostsInventoryView(async () => { sent++; return reply(200, {Assets: [{AssetId: 'a'}], AssetInstances: []}); }, 'us-east-1', state => notes.push(state));
  await view.load(first);
  assert.equal(sent, 2);
  await view.load('os-0123456789abcdef0');
  assert.equal(sent, 2);
  assert.equal(view.state.Assets, null);
  view.dispose();
  const count = notes.length;
  await view.load(first);
  assert.equal(notes.length, count);
});
