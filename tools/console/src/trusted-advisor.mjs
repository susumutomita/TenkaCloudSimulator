// Pure helpers of the Trusted Advisor panel. What it shows is either the
// operator-supplied synthetic data or the simulator's own evaluation of a few
// published checks; the simulator stores only lifecycle stages and exclusions.

export const SERVICE = 'trustedadvisor';
// The ID prefix of evaluated recommendations and the metadata entry that names
// the origin of a check or resource. The operator's file can use neither.
const EVALUATED = 'simulator-evaluated-';
const PROVENANCE = 'simulatorProvenance';
// The service keeps one global state; us-east-1 is one of its endpoint Regions.
export const REGION = 'us-east-1';

// A success may carry an empty body (UpdateRecommendationLifecycle).
export function parseBody(text) {
  return text && text.trim() ? JSON.parse(text) : {};
}

// tokens[i] is the token that fetches page i; page 0 is fetched without one.
export function storeNextToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export function hasNext(tokens, index) {
  return typeof tokens[index + 1] === 'string' && tokens[index + 1] !== '';
}

// listPath builds the GET path of a page: the first page has no token.
export function listPath(base, tokens, index, maxResults, filters = {}) {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(filters)) if (value) params.set(key, value);
  params.set('maxResults', String(maxResults));
  if (index > 0) params.set('nextToken', tokens[index]);
  return base + '?' + params.toString();
}

export function recommendationPath(arn, suffix = '') {
  return '/v1/recommendations/' + encodeURIComponent(arn) + suffix;
}

// The lifecycle changes the service accepts, from the console actions of the
// Trusted Advisor Priority user guide.
const TRANSITIONS = {
  pending_response: ['in_progress', 'dismissed', 'resolved'],
  in_progress: ['dismissed', 'resolved'],
  dismissed: ['in_progress'],
  resolved: []
};

export const REASON_CODES = ['non_critical_account', 'temporary_account', 'valid_business_case', 'other_methods_available', 'low_priority', 'not_applicable', 'other'];

export function lifecycleTargets(recommendation) {
  if (recommendation?.type !== 'priority') return [];
  return TRANSITIONS[recommendation.lifecycleStage] || [];
}

// Build the UpdateRecommendationLifecycle body, or name the field to fix.
export function lifecycleInput(from, to, code, reason) {
  const text = (reason || '').trim();
  const input = {lifecycleStage: to};
  if (code) input.updateReasonCode = code;
  if (text) input.updateReason = text;
  if (text && (text.length < 10 || text.length > 4096)) return {error: 'reason'};
  if (to === 'dismissed' && !code) return {error: 'code'};
  if ((code === 'other' || from === 'dismissed') && !text) return {error: 'reason'};
  return {input};
}

export function exclusionInput(arn, excluded) {
  return {recommendationResourceExclusions: [{arn, isExcluded: excluded}]};
}

// The per-entry errors of a batch are failures of the request the panel sent.
export function exclusionFailure(result) {
  const failures = result?.batchUpdateRecommendationResourceExclusionErrors || [];
  return failures.length ? failures.map(f => f.errorCode + ' ' + (f.errorMessage || '')).join('; ') : '';
}

export function statusType(status) {
  return {ok: 'success', warning: 'warning', error: 'error'}[status] || 'info';
}

export function recommendationRows(response) {
  return (response?.recommendationSummaries || []).map(r => ({
    id: r.id, arn: r.arn, name: r.name, evaluated: r.id.startsWith(EVALUATED), type: r.type, status: r.status, stage: r.lifecycleStage || '',
    pillars: (r.pillars || []).join(', '), updated: r.lastUpdatedAt || '',
    counts: [r.resourcesAggregates?.errorCount || 0, r.resourcesAggregates?.warningCount || 0, r.resourcesAggregates?.okCount || 0].join(' / ')
  }));
}

export function checkRows(response) {
  return (response?.checkSummaries || []).map(c => ({
    id: c.id, arn: c.arn, name: c.name, source: c.source, pillars: (c.pillars || []).join(', '), services: (c.awsServices || []).join(', '),
    provenance: c.metadata?.[PROVENANCE] || ''
  }));
}

export function resourceRows(response) {
  return (response?.recommendationResourceSummaries || []).map(r => ({
    id: r.id, arn: r.arn, resource: r.awsResourceId, region: r.regionCode, status: r.status,
    details: Object.entries(r.metadata || {}).filter(([key]) => key !== PROVENANCE).map(([, value]) => value).filter(Boolean).join(' / '),
    excluded: r.exclusionStatus === 'excluded', updated: r.lastUpdatedAt || ''
  }));
}

// selectionLoader runs one detail load at a time. Starting a load aborts the
// previous one, and a result or failure of a load that is no longer current is
// reported as stale, so an older selection can never overwrite a newer one.
export function selectionLoader() {
  let current = null;
  return {
    async load(key, work) {
      if (current) current.controller.abort();
      const entry = {key, controller: new AbortController()};
      current = entry;
      try {
        const result = await work(entry.controller.signal);
        return current === entry ? {result} : {stale: true};
      } catch (error) {
        return current === entry && !entry.controller.signal.aborted ? {error} : {stale: true};
      }
    },
    clear() {
      if (current) current.controller.abort();
      current = null;
    },
    current() {
      return current?.key;
    }
  };
}
