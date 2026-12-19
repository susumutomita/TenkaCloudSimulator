import test from 'node:test';
import assert from 'node:assert/strict';
import {addableLocations, applicationRows, associable, call, capacityError, groupPath, listAll, loaded, locationBody, parseBody, select, tenancy} from '../src/gameliftstreams-groups.mjs';

const response = (status, body) => ({status, ok: status >= 200 && status < 300, text: async () => body});

test('requests carry the service and Region headers, empty bodies parse and refusals keep their message', async () => {
  assert.deepEqual(parseBody(''), {});
  const seen = [];
  const request = async (path, init) => { seen.push([path, init]); return response(400, '{"message":"Stream group sg-1 is EXPIRED"}'); };
  await assert.rejects(call(request, 'us-east-2', 'PATCH', groupPath('sg-1'), {Description: 'd'}), /EXPIRED/);
  assert.equal(seen[0][0], '/streamgroups/sg-1');
  assert.equal(seen[0][1].headers['X-Simulator-Service'], 'gameliftstreams');
  assert.equal(seen[0][1].headers['X-Simulator-Region'], 'us-east-2');
  assert.equal(seen[0][1].body, '{"Description":"d"}');
  const get = [];
  assert.deepEqual(await call(async (path, init) => { get.push(init); return response(204, ''); }, 'us-east-1', 'DELETE', groupPath('arn:aws:x/sg'), undefined), {});
  assert.equal(get[0].body, undefined);
  assert.equal(groupPath('arn:aws:x/sg', '/locations'), '/streamgroups/arn%3Aaws%3Ax%2Fsg/locations');
});

test('lists follow two tokens and stop a list that never ends', async () => {
  const pages = {'': {Items: [{n: 1}], NextToken: 't 1'}, 't 1': {Items: [{n: 2}], NextToken: 't2'}, t2: {Items: [{n: 3}]}};
  const sent = [];
  const request = async path => { const token = decodeURIComponent((path.split('NextToken=')[1] || '')); sent.push(path); return response(200, JSON.stringify(pages[token])); };
  assert.deepEqual((await listAll(request, 'us-east-1', '/streamgroups')).map(i => i.n), [1, 2, 3]);
  assert.deepEqual(sent, ['/streamgroups', '/streamgroups?NextToken=t%201', '/streamgroups?NextToken=t2']);
  await assert.rejects(listAll(async () => response(200, '{"Items":[],"NextToken":"x"}'), 'us-east-1', '/applications'), /did not end/);
});

test('capacities must be whole multiples of the stream class tenancy', () => {
  assert.equal(tenancy('gen4n_high'), 2);
  assert.equal(tenancy('gen5n_ultra'), 1);
  assert.equal(capacityError('gen4n_high', ''), null);
  assert.equal(capacityError('gen4n_high', '4'), null);
  assert.match(capacityError('gen4n_high', '3'), /multiple of 2/);
  assert.match(capacityError('gen4n_win2022', '1.5'), /whole number/);
  assert.deepEqual(locationBody('gen4n_high', {location: 'eu-west-1', alwaysOn: '2', onDemand: ''}).body, {LocationConfigurations: [{LocationName: 'eu-west-1', AlwaysOnCapacity: 2}]});
  assert.match(locationBody('gen4n_high', {location: 'eu-west-1', alwaysOn: '', onDemand: '1'}).error, /OnDemandCapacity/);
  assert.match(locationBody('gen4n_high', {location: 'mars-1'}).error, /streaming location/);
});

test('the add form offers only absent locations and associations only READY unlinked applications', () => {
  const group = {LocationStates: [{LocationName: 'us-east-1'}], AssociatedApplications: ['arn:a/a-1', 'arn:a/a-9'], DefaultApplication: {Arn: 'arn:a/a-1'}};
  assert.ok(!addableLocations(group).includes('us-east-1'));
  assert.equal(addableLocations(group).length, 11);
  const apps = [{Arn: 'arn:a/a-1', Id: 'a-1', Status: 'READY', Description: 'one'}, {Arn: 'arn:a/a-2', Id: 'a-2', Status: 'READY'}, {Arn: 'arn:a/a-3', Id: 'a-3', Status: 'ERROR'}];
  assert.deepEqual(associable(group, apps).map(a => a.Id), ['a-2']);
  assert.deepEqual(applicationRows(group, apps), [{arn: 'arn:a/a-1', id: 'a-1', description: 'one', isDefault: true}, {arn: 'arn:a/a-9', id: 'a-9', description: '', isDefault: false}]);
  assert.deepEqual(applicationRows(null, apps), []);
});

test('a late answer for an earlier selection is dropped', () => {
  assert.deepEqual(select(''), {id: '', status: 'none', detail: null, error: null});
  const state = select('sg-2');
  assert.equal(loaded(state, 'sg-1', {Id: 'sg-1'}, null), state);
  assert.equal(loaded(state, 'sg-2', {Id: 'sg-2'}, null).detail.Id, 'sg-2');
  assert.equal(loaded(state, 'sg-2', null, 'gone').error, 'gone');
});
