import test from 'node:test';
import assert from 'node:assert/strict';
import {PAGE, acceptComputes, acceptList, acceptLocations, buildBody, call, computeBody, computeRequest, emptyFleetView, emptyPages,
  fleetBody, locationNames, pageInput, parseBody, rejectFleet, storeToken, switchFleet, when} from '../src/gamelift-hosting.mjs';

const role = 'arn:aws:iam::000000000000:role/gamelift-build';

test('buildBody builds CreateBuild from a local S3 location and refuses what the simulator refuses', () => {
  assert.deepEqual(buildBody({name: ' arena ', version: '1.0', bucket: 'builds', key: 'arena.zip', role, os: 'WINDOWS_2022'}).body,
    {Name: 'arena', Version: '1.0', OperatingSystem: 'WINDOWS_2022', StorageLocation: {Bucket: 'builds', Key: 'arena.zip', RoleArn: role}});
  assert.equal(buildBody({name: 'a', bucket: 'b', key: 'k', role}).body.OperatingSystem, 'AMAZON_LINUX_2023');
  assert.equal(buildBody({name: 'a', bucket: 'b', key: 'k', role}).body.Version, undefined);
  for (const bad of [{name: ''}, {name: 'a\u0000'}, {bucket: 'game.builds'}, {bucket: ''}, {key: ''}, {role: 'arn:aws:iam::000000000000:user/x'}, {os: 'DOS'}]) {
    assert.ok(buildBody({name: 'a', bucket: 'b', key: 'k', role, ...bad}).error, JSON.stringify(bad));
  }
});

test('fleetBody creates an Anywhere fleet on distinct custom locations', () => {
  assert.deepEqual(fleetBody({name: 'lab', locations: 'custom-a, custom-b,custom-a', cost: '0.25'}).body,
    {Name: 'lab', ComputeType: 'ANYWHERE', Locations: [{Location: 'custom-a'}, {Location: 'custom-b'}], AnywhereConfiguration: {Cost: '0.25'}});
  assert.equal(fleetBody({name: 'lab', locations: 'custom-a'}).body.AnywhereConfiguration, undefined);
  const eleven = Array.from({length: 11}, (_, i) => 'custom-l' + i).join(',');
  for (const bad of [{name: ''}, {locations: ''}, {locations: 'us-east-1'}, {locations: eleven}, {cost: 'cheap'}, {name: 'x\n'}]) {
    assert.ok(fleetBody({name: 'lab', locations: 'custom-a', ...bad}).error, JSON.stringify(bad));
  }
});

test('computeBody needs a fleet, a name, an IP address and a location', () => {
  assert.deepEqual(computeBody('fleet-1', {name: 'box-1', ip: '192.0.2.10', location: 'custom-a'}).body,
    {FleetId: 'fleet-1', ComputeName: 'box-1', IpAddress: '192.0.2.10', Location: 'custom-a'});
  assert.ok(computeBody('', {name: 'box-1', ip: '1.2.3.4', location: 'custom-a'}).error);
  for (const bad of [{name: 'a b'}, {ip: 'host.example'}, {location: ''}]) {
    assert.ok(computeBody('fleet-1', {name: 'box-1', ip: '1.2.3.4', location: 'custom-a', ...bad}).error, JSON.stringify(bad));
  }
});

test('parseBody treats an empty body, such as a 204, as an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"FleetId":"fleet-1"}'), {FleetId: 'fleet-1'});
});

const fake = replies => {
  const seen = [], headers = [];
  const request = async (path, options) => {
    seen.push(JSON.parse(options.body));
    headers.push(options.headers);
    const [status, body] = replies.shift();
    return {ok: status < 300, status, text: async () => body};
  };
  return {request, seen, headers};
};

test('call sends the JSON 1.1 target, service and Region and reports the API message', async () => {
  const {request, headers} = fake([[200, ''], [400, '{"__type":"InvalidRequestException","Message":"Location custom-x is not a location of fleet"}']]);
  assert.deepEqual(await call(request, 'ap-northeast-1', 'DeleteFleet', {FleetId: 'fleet-1'}), {});
  assert.equal(headers[0]['X-Amz-Target'], 'GameLift.DeleteFleet');
  assert.equal(headers[0]['X-Simulator-Service'], 'gamelift');
  assert.equal(headers[0]['X-Simulator-Region'], 'ap-northeast-1');
  await assert.rejects(call(request, 'us-east-1', 'RegisterCompute', {}), /not a location of fleet/);
});

test('list pages keep the first page tokenless and follow NextToken twice', async () => {
  const {request, seen} = fake([[200, '{"Builds":[{"BuildId":"build-1"}],"NextToken":"t1"}'], [200, '{"Builds":[{"BuildId":"build-2"}],"NextToken":"t2"}'],
    [200, '{"Builds":[{"BuildId":"build-3"}]}'], [200, '{"Builds":[{"BuildId":"build-2"}],"NextToken":"t2"}']]);
  let pages = emptyPages;
  for (const index of [0, 1, 2, 1]) {
    const body = await call(request, 'us-east-1', 'ListBuilds', pageInput({}, pages, index));
    pages = acceptList(pages, index, body.Builds, body.NextToken);
  }
  assert.deepEqual(seen, [{Limit: PAGE}, {Limit: PAGE, NextToken: 't1'}, {Limit: PAGE, NextToken: 't2'}, {Limit: PAGE, NextToken: 't1'}]);
  assert.equal(pages.page, 1);
  assert.deepEqual(pages.tokens, [undefined, 't1', 't2']);
  assert.deepEqual(storeToken([undefined, 'a', 'b'], 0, undefined), [undefined]);
});

test('a compute page requested for one fleet is dropped after another fleet is selected, even when it resolves last', () => {
  let view = switchFleet(emptyFleetView, 'fleet-a');
  const first = computeRequest(view, 0);
  view = acceptComputes(view, first, [{ComputeName: 'a1'}], 'ta');
  const nextOfA = computeRequest(view, 1);
  assert.equal(nextOfA.input.NextToken, 'ta');
  view = switchFleet(view, 'fleet-b');
  assert.deepEqual(view.computes, emptyPages);
  assert.deepEqual(view.locations, []);
  const second = computeRequest(view, 0);
  assert.deepEqual(second.input, {FleetId: 'fleet-b', Limit: PAGE});
  view = acceptComputes(view, second, [{ComputeName: 'b1'}], undefined);
  view = acceptLocations(view, second, ['custom-b']);
  // fleet A's responses resolve after fleet B's.
  view = acceptComputes(view, nextOfA, [{ComputeName: 'a2'}], undefined);
  view = acceptLocations(view, first, ['custom-a']);
  view = rejectFleet(view, nextOfA, 'fleet A failed');
  assert.deepEqual(view.computes.items, [{ComputeName: 'b1'}]);
  assert.deepEqual(view.locations, ['custom-b']);
  assert.equal(view.error, '');
  assert.equal(view.fleet, 'fleet-b');
  // Selecting the same fleet again also starts a new epoch.
  const again = switchFleet(view, 'fleet-b');
  assert.equal(acceptComputes(again, second, [{ComputeName: 'old'}], undefined), again);
  assert.equal(rejectFleet(view, second, 'boom').error, 'boom');
});

test('locationNames and when read the wire shapes', () => {
  assert.deepEqual(locationNames({LocationAttributes: [{LocationState: {Location: 'custom-a', Status: 'ACTIVE'}}, {}]}), ['custom-a']);
  assert.deepEqual(locationNames({}), []);
  assert.equal(when(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(when('2026'), '');
});
