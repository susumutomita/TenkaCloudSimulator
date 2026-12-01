import assert from 'node:assert/strict';
import {test} from 'node:test';
import {KEY_VAULT, keyVaultInScope, keyVaultMatches, savedKeyVaultNetwork} from '../src/azure-arm-key-vault-network.mjs';

const subscription = '00000000-0000-4000-8000-000000000001';
const vault = (group, name, sub = subscription) => ({
  type: KEY_VAULT, name, id: `/subscriptions/${sub}/resourceGroups/${group}/providers/${KEY_VAULT}/${name}`,
});

test('projects only saved Key Vault public access and firewall declarations', () => {
  const properties = {
    publicNetworkAccess: 'SecuredByPerimeter',
    networkAcls: {defaultAction: 'Deny', bypass: 'AzureServices',
      ipRules: [{value: '192.0.2.0/24'}], virtualNetworkRules: [{id: '/unused'}]},
    enableSoftDelete: true, enableRbacAuthorization: false,
  };
  const snapshot = structuredClone(properties);
  assert.deepEqual(savedKeyVaultNetwork({properties}), {
    publicNetworkAccess: 'SecuredByPerimeter', defaultAction: 'Deny', bypass: 'AzureServices',
  });
  assert.deepEqual(properties, snapshot);
  assert.deepEqual(savedKeyVaultNetwork({properties: {publicNetworkAccess: 'Disabled', networkAcls: {bypass: 'None'}}}),
    {publicNetworkAccess: 'Disabled', bypass: 'None'});
});

test('keeps omitted, explicit empty, and provider-preserved modes distinct', () => {
  for (const properties of [{}, {networkAcls: {}}, {networkAcls: {ipRules: []}}]) {
    assert.deepEqual(savedKeyVaultNetwork({properties}), {});
  }
  assert.deepEqual(savedKeyVaultNetwork({properties: {publicNetworkAccess: '', networkAcls: {defaultAction: 'Allow'}}}),
    {publicNetworkAccess: '', defaultAction: 'Allow'});
  assert.deepEqual(savedKeyVaultNetwork({properties: {publicNetworkAccess: 'dIsAbLeD'}}),
    {publicNetworkAccess: 'dIsAbLeD'});
});

test('rejects malformed network fields rather than reporting stored defaults', () => {
  for (const properties of [null, [], 'data', {publicNetworkAccess: false}, {networkAcls: null}, {networkAcls: []},
    {networkAcls: {defaultAction: 0}}, {networkAcls: {bypass: {value: 'None'}}}]) {
    assert.equal(savedKeyVaultNetwork({properties}), null);
  }
  assert.equal(savedKeyVaultNetwork({}), null);
});

test('only admits the selected canonical vault in the active subscription and group', () => {
  const selected = vault('Security-East', 'Store-One'), other = vault('Security-West', 'Store-Two');
  assert.equal(keyVaultInScope(selected, subscription, ''), true);
  assert.equal(keyVaultInScope(selected, subscription, 'Security-East'), true);
  assert.equal(keyVaultMatches(selected, selected, subscription, 'Security-East'), true);
  for (const item of [vault('Security-East', 'Bad', 'another'), {...selected, name: 'Store-Other'},
    {...selected, id: selected.id + '/nested'}, {...selected, type: 'Microsoft.KeyVault/managedHSMs'}]) {
    assert.equal(keyVaultInScope(item, subscription, ''), false);
  }
  assert.equal(keyVaultInScope(selected, subscription, 'Security-West'), false);
  assert.equal(keyVaultMatches(other, selected, subscription, ''), false);
  assert.equal(keyVaultMatches({...selected, type: 'Microsoft.KeyVault/managedHSMs'}, selected, subscription, ''), false);
  assert.equal(keyVaultMatches({...selected, name: 'Store-B'}, selected, subscription, ''), false);
});
