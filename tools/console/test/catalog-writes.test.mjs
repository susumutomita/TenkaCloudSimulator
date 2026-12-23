import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync, readdirSync} from 'node:fs';
import {changesState} from '../src/catalog-writes.mjs';

// Every operation of the embedded API reference, with the request it is sent as.
const reference = new URL('../../../internal/server/apidocs/catalog/', import.meta.url);
const served = readdirSync(reference).filter(name => name !== 'index.json').flatMap(name => {
  const service = name.replace(/\.json$/, ''), document = JSON.parse(readFileSync(new URL(name, reference)));
  return Object.entries(document.paths).flatMap(([path, methods]) => Object.entries(methods).filter(([, operation]) => operation.operationId).map(([method, operation]) => ({
    service, method: method.toUpperCase(), path, name: operation.operationId.slice(operation.operationId.startsWith(service) ? service.length : 0),
  })));
});
const sent = ({method, path, name}) => {
  const [route, action] = path.split('#');
  if (action?.startsWith('Action=')) return [route, {method, body: new URLSearchParams({Action: name, Version: '2010-05-15'})}];
  if (action) return [route, {method, headers: {'X-Amz-Target': 'Service_20200101.' + name}, body: '{}'}];
  // A name that the user chose may itself begin like a read.
  return [route.replace(/\{[^}]+\}/g, 'get-value'), {method, headers: {'Content-Type': 'application/json'}, body: '{}'}];
};
const reads = /^(Batch)?(Get|List|Describe|Search|Query|Validate|Verify)([A-Z]|$)/;

test('no served write is taken for a read', () => {
  assert.ok(served.length > 2000, String(served.length));
  const missed = served.filter(operation => !reads.test(operation.name) && operation.method !== 'GET' && !changesState(...sent(operation)));
  assert.deepEqual(missed.map(({service, name, path}) => service + ' ' + name + ' ' + path), []);
});

test('a read that names itself does not hold the picker', () => {
  const held = served.filter(operation => reads.test(operation.name) && changesState(...sent(operation)));
  // The path of these REST reads does not say that they read.
  const unclear = held.filter(({method, path}) => method !== 'POST' || path.includes('#'));
  assert.deepEqual(unclear.map(({service, name, method}) => [method, service, name].join(' ')).sort(),
    ['PUT tnb ValidateSolFunctionPackageContent', 'PUT tnb ValidateSolNetworkPackageContent']);
  assert.ok(held.length < 60, String(held.length));
  assert.equal(held.filter(({service}) => service === 'clouddirectory').length, 0);
  assert.equal(changesState('/list-flows', {method: 'POST', body: '{}'}), false);
  assert.equal(changesState('/v1/connections?maxResults=5'), false);
  assert.equal(changesState('http://127.0.0.1:4566/getMedia', {method: 'POST', body: '{}'}), false);
  assert.equal(changesState('http://127.0.0.1:4566/putMedia', {method: 'POST', body: new Uint8Array(4)}), true);
});

test('a name that the user chose does not make a write a read', () => {
  for (const path of ['/target-policies/GetShadowPolicy', '/things/list-1', '/things/list-1/jobs/get', '/v1/brokers/b-1/users/listener'])
    assert.equal(changesState(path, {method: 'POST', body: '{}'}), true, path);
});

test('names that only begin like a read are writes', () => {
  for (const name of ['CheckoutLicense', 'CheckInLicense', 'TestWirelessDevice', 'GettingStarted'])
    assert.equal(changesState('/', {method: 'POST', headers: {'x-amz-target': 'Service.' + name}}), true, name);
});
