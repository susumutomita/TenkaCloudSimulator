// The verdict of wp-lifecycle.ts, apart from what it drives. It fails closed: a
// step that nobody reported counts as a failure, and so does a step that passed
// while a capability it depends on was replaced or absent.

export class Lifecycle {
  #steps = new Map();
  #missing = [];

  /** @param {readonly string[]} required every step of a complete run */
  constructor(required) {
    for (const step of required) this.#steps.set(step, undefined);
  }

  pass(step, detail = {}) {
    if (!this.#steps.has(step)) throw new Error(`unknown step ${step}`);
    if (this.#steps.get(step)?.ok !== false) this.#steps.set(step, { ok: true, ...detail });
  }

  fail(step, reason) {
    if (!this.#steps.has(step)) throw new Error(`unknown step ${step}`);
    this.#steps.set(step, { ok: false, reason });
  }

  /** Names what the original problem needs and does not get. The step fails. */
  missing(step, capability, evidence) {
    this.fail(step, `missing capability: ${capability}`);
    this.#missing.push({ step, capability, evidence });
  }

  result() {
    const steps = Object.fromEntries([...this.#steps].map(([name, value]) => [name, value ?? { ok: false, reason: 'not reached' }]));
    return { complete: Object.values(steps).every(step => step.ok), missing: this.#missing, steps };
  }
}

/**
 * Splits the history of a bucket into what the stack made and what it did not.
 * Owned are the versions that existed when the stack was complete, and one delete
 * marker for each of their keys, which the stack's own cleanup leaves. An owner
 * who cannot name every entry must not empty the bucket.
 */
export function ownedHistory(created, listed) {
  const versions = new Set(created.map(entry => `${entry.Key}\0${entry.VersionId}`));
  const markers = new Set(created.map(entry => entry.Key));
  const owned = [], unowned = [];
  for (const entry of listed.Versions ?? [])
    (versions.has(`${entry.Key}\0${entry.VersionId}`) ? owned : unowned).push({ Key: entry.Key, VersionId: entry.VersionId });
  for (const entry of listed.DeleteMarkers ?? [])
    (markers.delete(entry.Key) ? owned : unowned).push({ Key: entry.Key, VersionId: entry.VersionId });
  if (listed.IsTruncated) unowned.push({ Key: '(more entries than one page)' });
  return { owned, unowned };
}
