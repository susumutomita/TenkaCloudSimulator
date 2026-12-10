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

// One table row per upcoming start time; a schedule with none keeps one row so
// the reader sees it was evaluated and nothing is due in the search horizon.
export function scheduleRows(view) {
  const rows = [];
  for (const schedule of view?.schedules || []) {
    const times = schedule.occurrences || [];
    if (!times.length) rows.push({key: schedule.index + ':none', name: schedule.name || '', kind: schedule.kind, at: ''});
    times.forEach((at, i) => rows.push({key: schedule.index + ':' + i, name: schedule.name || '', kind: schedule.kind, at}));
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
