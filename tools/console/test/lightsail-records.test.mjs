import test from 'node:test';
import assert from 'node:assert/strict';
import {addressRows, collect, defaultZone, diskInput, diskRows, errorText, instanceInput, instanceRows, parseBody, validName, validSize} from '../src/lightsail-records.mjs';

test('an empty or 204 body is an empty object and anything else must be a JSON object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
  for (const bad of ['[]', 'null', '3']) assert.throws(() => parseBody(bad), /Unexpected Lightsail response/, bad);
  assert.equal(errorText(400, {message: 'no'}), 'no');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('names and sizes follow the model pattern and the documented disk bounds', () => {
  for (const ok of ['ab', 'my-disk', 'a_b-c', ' data1 ']) assert.equal(validName(ok), true, ok);
  for (const bad of ['', 'a', '-ab', 'ab-', 'a b', 'a.b']) assert.equal(validName(bad), false, bad);
  assert.deepEqual([7, 8, 16000, 16001, 8.5, 'x', ''].map(validSize), [false, true, true, false, false, false, false]);
  assert.deepEqual(diskInput(' d1 ', ' us-east-1a ', '32'), {diskName: 'd1', availabilityZone: 'us-east-1a', sizeInGb: 32});
  assert.equal(defaultZone('ap-northeast-1'), 'ap-northeast-1a');
});

test('collect sends no token first, follows each returned token and returns every page', async () => {
  const seen = [];
  const pages = {'': {disks: [{name: 'a'}], nextPageToken: 't1'}, t1: {disks: [{name: 'b'}], nextPageToken: 't2'}, t2: {disks: [{name: 'c'}]}};
  const call = async (operation, input) => {seen.push([operation, input]); return pages[input.pageToken || ''];};
  assert.deepEqual((await collect(call, 'GetDisks', 'disks')).map(d => d.name), ['a', 'b', 'c']);
  assert.deepEqual(seen, [['GetDisks', {}], ['GetDisks', {pageToken: 't1'}], ['GetDisks', {pageToken: 't2'}]]);
  assert.deepEqual(await collect(async () => ({}), 'GetDisks', 'disks'), []);
});

test('collect stops with an error when a token repeats or the list never ends', async () => {
  await assert.rejects(collect(async () => ({disks: [], nextPageToken: 'same'}), 'GetDisks', 'disks'), /repeated/);
  let n = 0;
  await assert.rejects(collect(async () => ({disks: [], nextPageToken: 'p' + n++}), 'GetDisks', 'disks'), /more than 40 pages/);
});

test('rows show the stored members and never invent an attachment or a state', () => {
  assert.deepEqual(diskRows([{name: 'd', sizeInGb: 8, location: {availabilityZone: 'us-east-1a'}, state: 'in-use', isAttached: true, attachedTo: 'web'}, {name: 'e'}]),
    [{name: 'd', size: 8, zone: 'us-east-1a', state: 'in-use', attached: 'web'}, {name: 'e', size: undefined, zone: '', state: '', attached: ''}]);
  assert.deepEqual(addressRows([{name: 'i', ipAddress: '203.0.113.1', isAttached: false}]), [{name: 'i', address: '203.0.113.1', attached: ''}]);
  assert.deepEqual(instanceRows([{name: 'web', state: {code: 0, name: 'pending'}, blueprintName: 'Node.js', bundleId: 'nano_3_0', location: {availabilityZone: 'us-east-1a'}}, {name: 'x'}]),
    [{name: 'web', state: 'pending', blueprint: 'Node.js', bundle: 'nano_3_0', zone: 'us-east-1a', address: ''}, {name: 'x', state: '', blueprint: '', bundle: '', zone: '', address: ''}]);
  assert.deepEqual(instanceInput(' web ', ' us-east-1a ', 'nodejs', 'nano_3_0'),
    {instanceNames: ['web'], availabilityZone: 'us-east-1a', blueprintId: 'nodejs', bundleId: 'nano_3_0'});
});
