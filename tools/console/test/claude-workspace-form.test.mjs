import assert from 'node:assert/strict';
import test from 'node:test';
import {isDefault, workspaceChanges} from '../src/claude-workspace-form.mjs';

test('workspace edits distinguish the regional default, unchanged tags, removals and empty values', () => {
  const original = {name:'Default', created_at:'2026-01-01T00:00:00Z', tags:{Team:'one', Owner:'someone'}};
  assert.equal(isDefault(original), false);
  assert.deepEqual(workspaceChanges(original, 'new', [['Team','one'], ['Project','']]).body,
    {name:'new', tags:{Owner:null, Project:''}});
  const builtin = {...original, created_at:'1970-01-01T00:00:00Z'};
  assert.equal(isDefault(builtin), true);
  assert.deepEqual(workspaceChanges(builtin, 'new', Object.entries(original.tags)).body, {});
  assert.deepEqual(workspaceChanges({name:' '}, ' ', [['Team','one']]).body, {tags:{Team:'one'}});
  const special = workspaceChanges(null, 'Default', [['__proto__','value']]).body;
  assert.equal(Object.hasOwn(special.tags, '__proto__'), true);
  assert.equal(special.tags.__proto__, 'value');
});

test('workspace form respects character, byte and tag limits before submitting', () => {
  const change = (tags, name='demo') => workspaceChanges(null, name, tags);
  assert.equal(change([], '  ').error, 'name');
  assert.equal(change([], '🌎'.repeat(255)).error, undefined);
  assert.equal(change([], '🌎'.repeat(256)).error, 'name');
  assert.deepEqual(change([['x', ''], ['anthropic-x', '']]), {error:'key', index:1, column:0});
  assert.deepEqual(change([['x', 'a'.repeat(257)]]), {error:'value', index:0, column:1});
  assert.equal(change([['Team','one'], ['TEAM','two']]).error, 'duplicate');
  const tags = Array.from({length:51}, (_, i) => [String(i), '']);
  assert.equal(change(tags).error, 'size');
  assert.equal(change(tags.slice(0,50)).error, undefined);
  assert.equal(change(tags.slice(0,8).map(([k]) => [k,'🌎'.repeat(256)])).error, 'size');
});
