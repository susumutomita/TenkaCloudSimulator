import assert from 'node:assert/strict';
import {test} from 'node:test';
import fs from 'node:fs';
import {mtAssetPath, mtErrorMessages, mtErrorState, mtInitialize, mtKeep, mtList, mtLocalPath, mtPageLimit, mtPlay, mtRows, mtSessionManifest} from '../src/mediatailor-playback.mjs';

const hls = '/_simulator/providers/aws/v1/master/abc/vod/';
const session = '/_simulator/providers/aws/v1/session/abc/vod/';
const item = {Name: 'vod', PlaybackConfigurationArn: 'arn:aws:mediatailor:us-east-1:000000000000:playbackConfiguration/vod',
  VideoContentSourceUrl: 'https://media.s3.us-east-1.amazonaws.com/vod/', HlsConfiguration: {ManifestEndpointPrefix: hls}, SessionInitializationEndpointPrefix: session};

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output?.status) return {ok: false, status: output.status, text: async () => output.body === undefined ? '' : JSON.stringify(output.body)};
    return {ok: true, status: 200, text: async () => typeof output === 'string' ? output : JSON.stringify(output)};
  };
  return {request, calls};
}

test('the list follows NextToken with the mediatailor routing headers', async () => {
  const {request, calls} = answering({Items: [item], NextToken: 't 1'}, {Items: [{...item, Name: 'b', PlaybackConfigurationArn: 'arn:b'}]});
  const found = await mtList(request, 'ap-northeast-1');
  assert.deepEqual(found.rows.map(row => row.name), ['vod', 'b']);
  assert.equal(found.truncated, false);
  assert.deepEqual(calls.map(call => call.path), ['/playbackConfigurations?MaxResults=100', '/playbackConfigurations?MaxResults=100&NextToken=t+1']);
  assert.equal(calls[0].options.headers['X-Simulator-Service'], 'mediatailor');
  assert.equal(calls[0].options.headers['X-Simulator-Region'], 'ap-northeast-1');
});

test('a list that never stops sending tokens is truncated, and bad responses are refused', async () => {
  const pages = Array.from({length: mtPageLimit}, () => ({Items: [], NextToken: 'more'}));
  const {request} = answering(...pages);
  assert.equal((await mtList(request, 'us-east-1')).truncated, true);
  await assert.rejects(mtList(answering({status: 403, body: {Message: 'denied'}}).request, 'us-east-1'), /denied/);
  await assert.rejects(mtList(answering({status: 500}).request, 'us-east-1'), /HTTP 500/);
  await assert.rejects(mtList(answering({Items: 'x'}).request, 'us-east-1'), /Items is missing/);
  assert.throws(() => mtRows([{Name: 'x'}]), /Invalid playback configuration/);
  assert.deepEqual(mtRows([{Name: 'x', PlaybackConfigurationArn: 'a'}]), [{name: 'x', arn: 'a', origin: '', hls: '', session: ''}]);
});

test('playback uses the returned prefixes and only local ones', async () => {
  const {request, calls} = answering('#EXTM3U\n', {manifestUrl: '/m', trackingUrl: '/t'});
  const row = mtRows([item])[0];
  assert.equal(await mtPlay(request, 'us-east-1', row, 'hd/index 1.m3u8'), '#EXTM3U\n');
  assert.deepEqual(await mtInitialize(request, 'us-east-1', row, 'index.m3u8'), {manifestUrl: '/m', trackingUrl: '/t'});
  assert.equal(calls[0].path, '/v1/master/abc/vod/hd/index%201.m3u8');
  assert.equal(calls[0].options.method, 'GET');
  assert.equal(calls[0].options.redirect, 'follow');
  assert.equal(calls[1].path, '/v1/session/abc/vod/index.m3u8');
  assert.equal(calls[1].options.method, 'POST');
  assert.deepEqual(JSON.parse(calls[1].options.body), {reportingMode: 'client'});
  assert.throws(() => mtLocalPath('https://example.com/v1/master/'), /no local playback endpoint/);
  assert.throws(() => mtLocalPath(undefined), /no local playback endpoint/);
  for (const bad of ['', 'index.mpd', '/index.m3u8', 'a/../b.m3u8', 'a//b.m3u8']) assert.throws(() => mtAssetPath(bad), /relative HLS manifest/, bad);
  await assert.rejects(mtPlay(answering({status: 502, body: {message: 'origin missing'}}).request, 'us-east-1', row, 'index.m3u8'), /origin missing/);
  await assert.rejects(mtPlay(answering({status: 404}).request, 'us-east-1', row, 'index.m3u8'), /HTTP 404/);
  await assert.rejects(mtInitialize(answering({status: 400, body: {message: 'bad'}}).request, 'us-east-1', row, 'index.m3u8'), /bad/);
  await assert.rejects(mtInitialize(answering({status: 500}).request, 'us-east-1', row, 'index.m3u8'), /HTTP 500/);
  await assert.rejects(mtInitialize(answering({}).request, 'us-east-1', row, 'index.m3u8'), /manifestUrl is missing/);
  assert.deepEqual(await mtInitialize(answering({manifestUrl: '/m'}).request, 'us-east-1', row, 'index.m3u8'), {manifestUrl: '/m', trackingUrl: ''});
});

test('each source keeps its own error and the selection survives a reload', () => {
  let errors = mtErrorState({}, 'playback', 'origin missing');
  errors = mtErrorState(errors, 'configurations', 'denied');
  assert.deepEqual(mtErrorMessages(errors).map(item => [item.source, item.label[0], item.message]),
    [['configurations', 'Playback configurations', 'denied'], ['playback', 'Playback', 'origin missing']]);
  errors = mtErrorState(errors, 'configurations', '');
  assert.deepEqual(mtErrorMessages(errors).map(item => item.source), ['playback']);
  assert.throws(() => mtErrorState(errors, 'other', 'x'), /Unknown error source/);
  assert.equal(mtKeep([{name: 'a'}, {name: 'b'}], 'b'), 'b');
  assert.equal(mtKeep([{name: 'a'}], 'gone'), 'a');
  assert.equal(mtKeep([], 'gone'), '');
});

test('a list read and a playback request are cancelled when the selection changes or the panel closes', async () => {
  const controller = new AbortController();
  const request = async (path, options) => { assert.equal(options.signal, controller.signal); controller.abort(); return {ok: true, status: 200, text: async () => '{"Items":[]}'}; };
  await mtList(request, 'us-east-1', controller.signal);
  const source = fs.readFileSync(new URL('../src/mediatailor-playback.jsx', import.meta.url), 'utf8');
  assert.match(source, /return \(\) => controller\.abort\(\);/);
  assert.match(source, /useEffect\(\(\) => \{ pending\.current\?\.abort\(\); pending\.current = null;[^]*\}, \[chosen\]\);/);
  assert.match(source, /if \(!controller\.signal\.aborted\) setOutput/);
  assert.match(source, /if \(!controller\.signal\.aborted\) report\('playback'/);
  const catalog = fs.readFileSync(new URL('../src/catalog.jsx', import.meta.url), 'utf8');
  assert.match(catalog, /service\.model==='mediatailor' && mtOperations\.every\(op=>service\.operations\.includes\(op\)\) && <MediaTailorPlayback key=\{region\}/);
});

test('a media playlist asset follows only the redirect to its local session manifest', async () => {
  const row = mtRows([item])[0];
  const origin = 'http://127.0.0.1:8080';
  const manifest = origin + '/_simulator/providers/aws/v1/manifest/abc/vod/0123/0.m3u8';
  const redirected = url => async () => ({ok: true, status: 200, redirected: true, url, text: async () => '#EXTM3U\n#EXTINF:10,\nonly.ts\n'});
  assert.equal(await mtPlay(redirected(manifest), 'us-east-1', row, 'single.m3u8', undefined, origin), '#EXTM3U\n#EXTINF:10,\nonly.ts\n');
  for (const elsewhere of ['https://example.com/_simulator/providers/aws/v1/manifest/abc/vod/0123/0.m3u8', origin + '/_simulator/login', origin + '/v1/manifest/abc/vod/0123/0.m3u8']) {
    await assert.rejects(mtPlay(redirected(elsewhere), 'us-east-1', row, 'single.m3u8', undefined, origin), /away from a local session manifest/, elsewhere);
  }
  assert.equal(mtSessionManifest(manifest, origin), true);
  assert.equal(mtSessionManifest('http://[', origin), false);
});

