import test from 'node:test';
import assert from 'node:assert/strict';
import {batchFailures, canWrite, collectPages, errorText, eventRows, eventsPath, failureAnswer, fenceRows, geometryInput, geometryText, linkableCollections,
  pageBody, parseBody, placeRows, positionRows, sectionResult, selectResource} from '../src/location-tracking.mjs';

test('an empty 200 body is an empty object and errors read the Message member', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"Errors":[]}'), {Errors: []});
  assert.equal(errorText(404, {Message: 'Tracker t does not exist.'}), 'Tracker t does not exist.');
  assert.equal(errorText(500, {}), 'HTTP 500');
  assert.deepEqual(failureAnswer(Error('403: IAM evaluation: explicit-deny')), {status: 403, ok: false, body: {Message: 'IAM evaluation: explicit-deny'}});
  assert.throws(() => failureAnswer(Error('network down')), /network down/);
});

test('list pages are followed through two tokens: the first request is tokenless and each token goes to the next', async () => {
  const pages = {undefined: {Entries: [{DeviceId: 'a'}], NextToken: 't1'}, t1: {Entries: [{DeviceId: 'b'}], NextToken: 't2'}, t2: {Entries: [{DeviceId: 'c'}]}};
  const asked = [];
  const items = await collectPages(async token => { asked.push(token); return pages[token]; }, 'Entries');
  assert.deepEqual(items.map(e => e.DeviceId), ['a', 'b', 'c']);
  assert.deepEqual(asked, [undefined, 't1', 't2']);
  assert.equal(pageBody(undefined), '{}');
  assert.equal(pageBody('t1', {MaxResults: 2}), '{"MaxResults":2,"NextToken":"t1"}');
  await assert.rejects(collectPages(async () => ({Entries: [], NextToken: 'x'}), 'Entries'), /repeated/);
  assert.deepEqual(await collectPages(async () => ({ConsumerArns: ['arn:1']}), 'ConsumerArns'), ['arn:1']);
});

test('the geometry form builds a closed polygon ring or a circle and refuses incomplete input', () => {
  assert.deepEqual(geometryInput({kind: 'polygon', ring: '[[0,0],[1,0],[1,1],[0,0]]'}), {Polygon: [[[0, 0], [1, 0], [1, 1], [0, 0]]]});
  assert.deepEqual(geometryInput({kind: 'circle', lon: '139.7', lat: '35.6', radius: '250'}), {Circle: {Center: [139.7, 35.6], Radius: 250}});
  assert.throws(() => geometryInput({kind: 'polygon', ring: '[[0,0],'}), /must be JSON/);
  assert.throws(() => geometryInput({kind: 'polygon', ring: '[[0,"a"]]'}), /pairs/);
  assert.throws(() => geometryInput({kind: 'circle', lon: '', lat: '1', radius: '2'}), /radius/);
  assert.throws(() => geometryInput({kind: 'circle', lon: 'x', lat: '1', radius: '2'}), /radius/);
});

test('geofences, positions and events become table rows', () => {
  assert.deepEqual(fenceRows([{GeofenceId: 'dock', Geometry: {Polygon: [[[0, 0], [1, 0], [1, 1], [0, 0]]]}, Status: 'ACTIVE', UpdateTime: '2026-11-06T12:00:00.123Z', GeofenceProperties: {type: 'dock'}}]),
    [{key: 'dock', id: 'dock', geometry: 'Polygon (4 vertices)', status: 'ACTIVE', updated: '2026-11-06T12:00:00.123Z', properties: 'type=dock'}]);
  assert.deepEqual(placeRows([{Place: {Label: 'Paris', Geometry: {Point: [2.35, 48.85]}}, Relevance: 0.5}, {Place: {Label: 'Paris', Geometry: {Point: [-95.55, 33.66]}}}]),
    [{key: '0', label: 'Paris', position: '2.35, 48.85', relevance: '0.5'}, {key: '1', label: 'Paris', position: '-95.55, 33.66', relevance: '-'}]);
  assert.equal(geometryText({Circle: {Center: [1, 2], Radius: 5}}), 'Circle 1, 2 r=5 m');
  assert.equal(geometryText({MultiPolygon: [[], []]}), 'MultiPolygon (2 polygons)');
  assert.deepEqual(positionRows([{DeviceId: 'car', Position: [139.7, 35.6], SampleTime: 's', Accuracy: {Horizontal: 3.5}}, {DeviceId: 'bike', Position: [1, 2], SampleTime: 't'}]),
    [{key: 'car', device: 'car', position: '139.7, 35.6', sample: 's', accuracy: '3.5 m'}, {key: 'bike', device: 'bike', position: '1, 2', sample: 't', accuracy: ''}]);
  assert.equal(eventsPath('us-east-1'), '/_simulator/v1/location/us-east-1/events');
  const event = {id: 'e1', time: '2026-11-06T12:00:00Z', 'detail-type': 'Location Geofence Event', detail: {EventType: 'ENTER', DeviceId: 'car', GeofenceId: 'dock', Position: [0.5, 0.5]}};
  assert.deepEqual(eventRows({events: [event]}), [{key: 'e1', time: '2026-11-06T12:00:00Z', type: 'ENTER', kind: 'Location Geofence Event', device: 'car', geofence: 'dock', position: '0.5, 0.5'}]);
  assert.throws(() => eventRows({}), /Invalid event list/);
});

test('refused batch entries are reported, not hidden', () => {
  assert.deepEqual(batchFailures({Errors: [{DeviceId: 'car', Error: {Code: 'ValidationError', Message: 'out of range'}}]}, 'DeviceId'), ['car: ValidationError out of range']);
  assert.deepEqual(batchFailures({Errors: []}, 'GeofenceId'), []);
  assert.deepEqual(batchFailures({}, 'GeofenceId'), []);
});

test('a late answer for the previously selected resource is dropped and its data is never usable', () => {
  let state = selectResource('old');
  assert.equal(canWrite(state), false);
  state = selectResource('new');
  // The old collection's list resolves after the selection changed.
  state = sectionResult(state, 'old', [{key: 'x'}], null);
  assert.deepEqual(state, selectResource('new'));
  assert.equal(canWrite(state), false);
  state = sectionResult(state, 'new', [{key: 'y'}], null);
  assert.deepEqual(state.items, [{key: 'y'}]);
  assert.equal(canWrite(state), true);
  // A later failure of the old selection does not replace the new one's rows.
  assert.deepEqual(sectionResult(state, 'old', [], 'denied'), state);
  const failed = sectionResult(state, 'new', [], 'IAM evaluation: explicit-deny');
  assert.equal(failed.error, 'IAM evaluation: explicit-deny');
  assert.deepEqual(failed.items, []);
  assert.equal(canWrite(failed), false);
  assert.equal(canWrite(selectResource('')), false);
});

test('only collections not yet linked to the tracker can be linked', () => {
  const collections = [{CollectionName: 'a'}, {CollectionName: 'b'}];
  assert.deepEqual(linkableCollections(collections, [{arn: 'arn:aws:geo:us-east-1:000000000000:geofence-collection/a'}]), ['b']);
  assert.deepEqual(linkableCollections(collections, []), ['a', 'b']);
});
