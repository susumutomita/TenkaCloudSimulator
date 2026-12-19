import test from 'node:test';
import assert from 'node:assert/strict';
import {PAGE, acceptFor, acceptPage, call, configurationBody, emptyPages, endpointBody, packageType, pagePath, parseBody, switchFilter} from '../src/mediapackage-origins.mjs';

test('endpointBody builds an HLS CreateOriginEndpoint and refuses unusable IDs', () => {
  assert.deepEqual(endpointBody({id: ' web ', channel: 'live', segment: '6', description: ' site '}).body,
    {id: 'web', channelId: 'live', hlsPackage: {segmentDurationSeconds: 6}, description: 'site'});
  assert.deepEqual(endpointBody({id: 'web', channel: 'live'}).body, {id: 'web', channelId: 'live', hlsPackage: {}});
  for (const bad of [{id: ''}, {id: 'a/b'}, {channel: ''}, {id: 'a\u0000'}, {segment: '1.5'}, {segment: '0'}, {description: 'x\n'}]) {
    assert.ok(endpointBody({id: 'web', channel: 'live', ...bad}).error, JSON.stringify(bad));
  }
});

test('configurationBody builds an HLS packaging configuration with a default manifest name', () => {
  assert.deepEqual(configurationBody({id: 'hls', group: 'library'}).body,
    {id: 'hls', packagingGroupId: 'library', hlsPackage: {hlsManifests: [{manifestName: 'index'}]}});
  assert.equal(configurationBody({id: 'hls', group: 'library', manifest: 'main'}).body.hlsPackage.hlsManifests[0].manifestName, 'main');
  for (const bad of [{id: ''}, {group: 'a/b'}, {manifest: 'x/y'}]) {
    assert.ok(configurationBody({id: 'hls', group: 'library', ...bad}).error, JSON.stringify(bad));
  }
});

test('parseBody treats the empty 202 of a delete as an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"id":"web"}'), {id: 'web'});
});

test('call routes by service and Region, sends JSON only with a body and reports the API message', async () => {
  const seen = [];
  const replies = [[202, ''], [422, '{"message":"Origin endpoint web already exists."}']];
  const request = async (path, options) => {
    seen.push([path, options]);
    const [status, body] = replies.shift();
    return {ok: status < 300, status, text: async () => body};
  };
  assert.deepEqual(await call(request, 'mediapackage', 'ap-northeast-1', 'DELETE', '/origin_endpoints/web'), {});
  assert.equal(seen[0][1].headers['X-Simulator-Service'], 'mediapackage');
  assert.equal(seen[0][1].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(seen[0][1].body, undefined);
  await assert.rejects(call(request, 'mediapackage', 'us-east-1', 'POST', '/origin_endpoints', {id: 'web'}), /already exists/);
  assert.equal(seen[1][1].headers['Content-Type'], 'application/json');
});

test('pages keep the first request tokenless and follow nextToken twice', () => {
  let pages = emptyPages;
  const paths = [];
  const replies = [['t1'], ['t2'], [undefined], ['t2']];
  for (const index of [0, 1, 2, 1]) {
    paths.push(pagePath('/origin_endpoints', {channelId: 'live'}, pages, index));
    pages = acceptPage(pages, index, [], replies.shift()[0]);
  }
  assert.deepEqual(paths, [
    '/origin_endpoints?maxResults=' + PAGE + '&channelId=live',
    '/origin_endpoints?maxResults=' + PAGE + '&channelId=live&nextToken=t1',
    '/origin_endpoints?maxResults=' + PAGE + '&channelId=live&nextToken=t2',
    '/origin_endpoints?maxResults=' + PAGE + '&channelId=live&nextToken=t1']);
  assert.deepEqual(pages.tokens, [undefined, 't1', 't2']);
  assert.equal(pagePath('/packaging_configurations', {packagingGroupId: ''}, emptyPages, 0), '/packaging_configurations?maxResults=' + PAGE);
});

test('a page for an earlier filter is dropped when it resolves after the filter changed', () => {
  let view = switchFilter({epoch: 0}, 'live');
  const first = view.epoch;
  view = switchFilter(view, 'other');
  assert.deepEqual(view.pages, emptyPages);
  view = acceptFor(view, view.epoch, 0, [{id: 'other-1'}], undefined);
  view = acceptFor(view, first, 0, [{id: 'live-1'}], 'tok');
  assert.deepEqual(view.pages.items, [{id: 'other-1'}]);
  assert.deepEqual(view.pages.tokens, [undefined]);
  assert.equal(view.filter, 'other');
});

test('packageType names the stored package', () => {
  assert.equal(packageType({dashPackage: {}}), 'dashPackage');
  assert.equal(packageType({}), '');
});
