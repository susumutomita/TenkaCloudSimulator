import test from 'node:test';
import assert from 'node:assert/strict';
import { Lifecycle, ownedHistory } from '../platform/wp-lifecycle-report.mjs';

test('a run is complete only when every step passed and nothing was missing', () => {
  const run = new Lifecycle(['deploy', 'grade']);
  run.pass('deploy');
  assert.equal(run.result().complete, false);
  assert.deepEqual(run.result().steps.grade, { ok: false, reason: 'not reached' });
  run.pass('grade', { teams: 2 });
  assert.equal(run.result().complete, true);
  assert.throws(() => run.pass('other'));
  assert.throws(() => run.fail('other'));
});

test('a missing capability cannot be passed over', () => {
  const run = new Lifecycle(['deploy']);
  run.missing('deploy', 'template description', { bytes: 1105 });
  run.pass('deploy');
  assert.deepEqual(run.result(), {
    complete: false,
    missing: [{ step: 'deploy', capability: 'template description', evidence: { bytes: 1105 } }],
    steps: { deploy: { ok: false, reason: 'missing capability: template description' } },
  });
});

test('only the versions of the stack and one marker for each key are owned', () => {
  const created = [{ Key: 'log', VersionId: 'v1' }];
  assert.deepEqual(ownedHistory(created, { Versions: created, DeleteMarkers: [{ Key: 'log', VersionId: 'm1' }] }), {
    owned: [{ Key: 'log', VersionId: 'v1' }, { Key: 'log', VersionId: 'm1' }],
    unowned: [],
  });
  for (const listed of [
    { Versions: [...created, { Key: 'log', VersionId: 'v2' }] },
    { Versions: [...created, { Key: 'notes', VersionId: 'v1' }] },
    { Versions: created, DeleteMarkers: [{ Key: 'notes', VersionId: 'm1' }] },
    { Versions: created, DeleteMarkers: [{ Key: 'log', VersionId: 'm1' }, { Key: 'log', VersionId: 'm2' }] },
    { Versions: created, IsTruncated: true },
  ]) assert.equal(ownedHistory(created, listed).unowned.length, 1, JSON.stringify(listed));
});
