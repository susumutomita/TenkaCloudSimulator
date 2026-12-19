import assert from 'node:assert/strict';
import test from 'node:test';
import {embeddedConsoleCapabilities, embeddedConsoleRoute} from '../src/embedded-scope.mjs';
import {serviceFromHash, servicesForProvider, cloudWatchSections} from '../src/console-navigation.mjs';

test('embedded direct routes admit only panels that use its transport', () => {
  for (const hash of ['#/session-manager', '#/ssm-inventory', '#/cognito-idp', '#/terminal', '#/unknown']) {
    assert.equal(embeddedConsoleRoute(serviceFromHash(hash)), 'home', hash);
  }
  for (const [hash, view] of [['#/cloudwatch/logs', 'logs'], ['#/s3', 's3'], ['#/iam', 'iam'], ['#/lambda', 'lambda']]) {
    assert.equal(embeddedConsoleRoute(serviceFromHash(hash)), view);
  }
});

test('embedded home discovery projects only supported advertised services', () => {
  const capability = embeddedConsoleCapabilities({
    principal: 'scoped-participant',
    identitySelection: true,
    services: {logs: true, s3: true, lambda: true, iam: true, ssm: true, 'cognito-idp': true, cloudwatch: true},
  });
  assert.deepEqual(servicesForProvider('aws', capability).map(({id}) => id).sort(),
    ['cloudwatch', 'iam', 'lambda', 's3']);
  assert.deepEqual(cloudWatchSections(capability, 'ap-northeast-1', {}).map(({id}) => id), ['logs']);
  assert.equal(capability.identitySelection, undefined);
  assert.equal(capability.principal, 'scoped-participant');
});

test('a native handoff never becomes a general embedded session', () => {
  const consoleScope = {inventoryInstanceId: 'i-0123456789abcdef0', region: 'ap-northeast-1'};
  const capability = embeddedConsoleCapabilities({
    principal: 'scoped-participant', consoleScope,
    services: {logs:true, s3:true, ssm:{customInventory:{enabled:true, operations:['PutInventory', 'ListInventoryEntries']}}},
  });
  assert.equal(capability.consoleScope, consoleScope);
  assert.deepEqual(servicesForProvider('aws', capability), []);
});

test('embedded discovery cannot default to an operator for a missing principal', () => {
  assert.throws(() => embeddedConsoleCapabilities({services:{s3:true}}), /explicit authenticated/);
});
