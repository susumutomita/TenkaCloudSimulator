import assert from 'node:assert/strict';
import test from 'node:test';
import {ivsCall, ivsChannelRows, ivsCreateInput, ivsKeyRows, ivsMask, ivsPages, ivsRequest, ivsStreamState, latest} from '../src/ivs-channels.mjs';

const channel = n => 'arn:aws:ivs:us-east-1:000000000000:channel/abcdEFGH' + String(n).padStart(4, '0');
const key = n => 'arn:aws:ivs:us-east-1:000000000000:stream-key/keyKEY' + String(n).padStart(6, '0');
const fake = answer => {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, body: JSON.parse(options.body), headers: options.headers});
    const page = answer(path, calls.length);
    return {ok: page.ok !== false, status: page.status || 200, headers: {get: name => (page.headers || {})[name.toLowerCase()]},
      text: async () => page.text ?? JSON.stringify(page.body)};
  };
  return {request, calls};
};

test('requests post to /<Operation> with the routing header and refuse other operations', () => {
  const {path, options} = ivsRequest('us-east-1', 'ListChannels', {});
  assert.equal(path, '/ListChannels');
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Simulator-Service'], 'ivs');
  assert.equal(options.headers['X-Simulator-Region'], 'us-east-1');
  assert.throws(() => ivsRequest('us-east-1', 'ImportPlaybackKeyPair', {}), /Unknown/);
});

test('a 204 delete is an empty answer; an error keeps its status and code', async () => {
  const ok = fake(() => ({status: 204, text: ''}));
  assert.deepEqual(await ivsCall(ok.request, 'us-east-1', 'DeleteChannel', {arn: channel(1)}), {});
  const bad = fake(() => ({ok: false, status: 409, headers: {'x-amzn-errortype': 'ConflictException:http://internal'}, body: {message: 'A channel references this resource.'}}));
  await assert.rejects(ivsCall(bad.request, 'us-east-1', 'DeleteChannel', {}), e => e.status === 409 && e.code === 'ConflictException' && /references/.test(e.message));
});

test('lists follow nextToken from a tokenless first page, twice, and detect repeats and truncation', async () => {
  const pages = [{channels: [{arn: channel(1)}], nextToken: 'a'}, {channels: [{arn: channel(2)}], nextToken: 'b'}, {channels: [{arn: channel(3)}]}];
  const {request, calls} = fake((_, n) => ({body: pages[n - 1]}));
  const result = await ivsPages(request, 'us-east-1', 'ListChannels', {}, 'channels');
  assert.equal(result.items.length, 3);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(c => c.body.nextToken), [undefined, 'a', 'b']);
  const loop = fake(() => ({body: {channels: [], nextToken: 'same'}}));
  await assert.rejects(ivsPages(loop.request, 'us-east-1', 'ListChannels', {}, 'channels'), /Repeated/);
  let i = 0;
  const endless = fake(() => ({body: {channels: [], nextToken: 't' + i++}}));
  assert.equal((await ivsPages(endless.request, 'us-east-1', 'ListChannels', {}, 'channels', undefined, 3)).truncated, true);
  const broken = fake(() => ({body: {}}));
  await assert.rejects(ivsPages(broken.request, 'us-east-1', 'ListStreamKeys', {}, 'streamKeys'), /Invalid streamKeys/);
});

test('rows validate ARNs; stream key values are masked', () => {
  assert.deepEqual(ivsChannelRows([{arn: channel(1), name: 'live', type: 'STANDARD', latencyMode: 'LOW', authorized: true,
    recordingConfigurationArn: 'arn:aws:ivs:us-east-1:000000000000:recording-configuration/rec1'}]),
    [{arn: channel(1), id: 'abcdEFGH0001', name: 'live', type: 'STANDARD', latency: 'LOW', authorized: true, recording: 'rec1'}]);
  assert.throws(() => ivsChannelRows([{arn: 'x'}]), /Invalid channel/);
  assert.equal(ivsKeyRows([{arn: key(1)}])[0].id, 'keyKEY000001');
  assert.throws(() => ivsKeyRows([{arn: channel(1)}]), /Invalid stream key/);
  assert.equal(ivsMask('sk_us-east-1_abcdef'), 'sk_us-ea' + '•'.repeat(11));
  assert.equal(ivsMask('short'), '•••••');
  assert.equal(ivsMask(undefined), '');
});

test('create input keeps a valid name, a known type and the latency mode', () => {
  assert.deepEqual(ivsCreateInput({name: ' live-1 ', type: 'ADVANCED_SD', latency: 'NORMAL', authorized: true}), {name: 'live-1', type: 'ADVANCED_SD', latencyMode: 'NORMAL', authorized: true});
  assert.deepEqual(ivsCreateInput({name: '', type: 'STANDARD'}), {type: 'STANDARD', latencyMode: 'LOW', authorized: false});
  assert.throws(() => ivsCreateInput({name: 'has space', type: 'STANDARD'}), /Channel names/);
  assert.throws(() => ivsCreateInput({name: 'a', type: 'PREMIUM'}), /Unknown channel type/);
});

test('ChannelNotBroadcasting reads as offline; other failures surface', async () => {
  const offline = fake(() => ({ok: false, status: 404, headers: {'x-amzn-errortype': 'ChannelNotBroadcasting'}, body: {message: 'The stream is offline.'}}));
  assert.equal(await ivsStreamState(offline.request, 'us-east-1', channel(1)), 'OFFLINE');
  const missing = fake(() => ({ok: false, status: 404, headers: {'x-amzn-errortype': 'ResourceNotFoundException'}, body: {message: 'missing'}}));
  await assert.rejects(ivsStreamState(missing.request, 'us-east-1', channel(1)), /missing/);
  const live = fake(() => ({body: {stream: {}}}));
  assert.equal(await ivsStreamState(live.request, 'us-east-1', channel(1)), 'LIVE');
});

test('only the newest detail load applies when an older one resolves last', async () => {
  const gate = latest();
  let releaseFirst;
  const slow = new Promise(resolve => {releaseFirst = resolve;});
  const shown = [];
  const loadInto = async (ticket, result) => {const value = await result; if (gate.current(ticket)) shown.push(value);};
  const first = loadInto(gate.begin(), slow);
  await loadInto(gate.begin(), Promise.resolve('channel-2'));
  releaseFirst('channel-1');
  await first;
  assert.deepEqual(shown, ['channel-2']);
});
