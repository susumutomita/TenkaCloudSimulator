// Pure helpers for the Data Lifecycle Manager schedule panel.
export const POLICY_ID = /^policy-[0-9a-f]{17}$/;
export const MAX_COUNT = 24;

export function validPolicyId(value) {
  return POLICY_ID.test(String(value || '').trim());
}

export function clampCount(value) {
  const n = Math.trunc(Number(value));
  return Number.isFinite(n) ? Math.min(MAX_COUNT, Math.max(1, n)) : 5;
}

export function evaluationPath(region, policy, count) {
  return '/_simulator/v1/dlm/schedules?region=' + encodeURIComponent(region) +
    '&policy=' + encodeURIComponent(String(policy).trim()) + '&count=' + clampCount(count);
}

// One table row per upcoming start time. A schedule whose bounded search ended
// before the requested count gets a final row naming the bound, so a short list
// is never mistaken for a complete one; a schedule with none keeps one row.
export function scheduleRows(view) {
  const rows = [];
  for (const schedule of view?.schedules || []) {
    const base = {name: schedule.name || '', kind: schedule.kind, window: schedule.windowMinutes || 0};
    const times = schedule.occurrences || [];
    times.forEach((at, i) => rows.push({...base, key: schedule.index + ':' + i, at, end: ''}));
    if (!times.length) rows.push({...base, key: schedule.index + ':none', at: '', end: ''});
    else if (schedule.horizonReached) rows.push({...base, key: schedule.index + ':end', at: '', end: view.searchedUntil || ''});
  }
  return rows;
}

// The state line states why a policy lists no run instead of leaving it blank.
export function stateNote(view) {
  if (!view) return 'none';
  if (view.unsupported) return 'unsupported';
  if (view.state !== 'ENABLED') return 'disabled';
  return view.schedules?.length ? 'enabled' : 'empty';
}
