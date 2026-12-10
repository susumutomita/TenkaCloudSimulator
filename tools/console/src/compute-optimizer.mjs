// Pure helpers of the Compute Optimizer panel. The recommendations it shows
// come only from the operator-supplied synthetic file; nothing here is an AWS
// finding.

export const SERVICE = 'compute-optimizer';
export const TARGET = 'ComputeOptimizerService';
export const PAGE = 10;

export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

// The JSON protocol names the exception in __type, sometimes after a "#".
export function failure(status, body) {
  const type = String(body?.__type || '').split('#').pop();
  return {code: type || 'HTTP ' + status, message: body?.message || body?.Message || 'HTTP ' + status};
}

// tokens[i] is the token that fetches page i; page 0 is fetched without one.
export function storeNextToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export function pageRequest(tokens, index, maxResults) {
  const input = {maxResults};
  if (index > 0) input.nextToken = tokens[index];
  return input;
}

export function hasNext(tokens, index) {
  return typeof tokens[index + 1] === 'string' && tokens[index + 1] !== '';
}

// lastUpdatedTimestamp is epoch seconds; a Region that never opted in has none.
export function updatedText(status) {
  const seconds = status?.lastUpdatedTimestamp;
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(Math.round(seconds * 1000)).toISOString() : '';
}

export function statusType(status) {
  return {Active: 'success', Inactive: 'stopped'}[status] || 'info';
}

const maximum = (metrics, name) => {
  const metric = (metrics || []).find(m => m.name === name && m.statistic === 'Maximum');
  return metric ? String(metric.value) : '';
};

export function recommendationRows(response) {
  return (response?.instanceRecommendations || []).map(r => {
    const top = (r.recommendationOptions || []).find(option => option.rank === 1);
    return {
      arn: r.instanceArn, id: String(r.instanceArn || '').split('/').pop(), name: r.instanceName || '',
      type: r.currentInstanceType, finding: r.finding, reasons: (r.findingReasonCodes || []).join(', '),
      cpu: maximum(r.utilizationMetrics, 'Cpu'), lookBack: r.lookBackPeriodInDays,
      recommended: top ? top.instanceType : '', risk: top ? String(top.performanceRisk) : ''
    };
  });
}

export function findingType(finding) {
  return {Optimized: 'success', Overprovisioned: 'warning', Underprovisioned: 'error'}[finding] || 'info';
}
