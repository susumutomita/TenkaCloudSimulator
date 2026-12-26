import test from 'node:test';
import assert from 'node:assert/strict';
import {unlistedParents} from '../src/catalog-input.mjs';

test('the predefined namespaces are offered as parents for AWS Supply Chain alone', () => {
  assert.deepEqual(unlistedParents({model: 'supplychain'}, {kind: 'namespace'}).map(parent => parent.name), ['asc', 'default']);
  assert.deepEqual(unlistedParents({model: 'supplychain'}, {kind: 'instance'}), []);
  assert.deepEqual(unlistedParents({model: 'eks'}, {kind: 'namespace'}), []);
  assert.deepEqual(unlistedParents(undefined, undefined), []);
});
