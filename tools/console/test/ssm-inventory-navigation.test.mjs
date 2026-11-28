import test from 'node:test';
import assert from 'node:assert/strict';
import {serviceAvailable, serviceFromHash, servicesForProvider} from '../src/console-navigation.mjs';

test('a managed inventory handoff exposes its own route with both native operations', () => {
  const scope = {inventoryInstanceId: 'i-00000000000000001', region: 'us-east-1'};
  const inventory = {enabled: true, operations: ['PutInventory', 'ListInventoryEntries']};
  const capabilities = (consoleScope, customInventory = inventory) => ({
    consoleScope, services: {ssm: {customInventory}, ec2: {console: true, operations: ['DescribeInstances', 'DescribeVpcs']}},
  });
  assert.equal(serviceFromHash('#/ssm-inventory?region=us-east-1'), 'ssm-inventory');
  assert.deepEqual(servicesForProvider('aws', capabilities(scope)).map(s => s.id), ['ssm-inventory']);
  for (const other of [undefined, {parameterName: '/owned'}, {instanceId: scope.inventoryInstanceId},
    {inventoryInstanceId: 'wrong'}, {...scope, instanceId: scope.inventoryInstanceId}]) {
    assert.equal(serviceAvailable('ssm-inventory', capabilities(other)), false);
  }
  for (const disabled of [{enabled: false, operations: inventory.operations},
    {enabled: true, operations: ['PutInventory']}, {enabled: true, operations: 'PutInventory,ListInventoryEntries'}]) {
    assert.equal(serviceAvailable('ssm-inventory', capabilities(scope, disabled)), false);
  }
});
