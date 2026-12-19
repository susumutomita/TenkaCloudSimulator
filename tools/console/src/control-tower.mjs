// Pure helpers of the AWS Control Tower panel. Controls come only from the
// operator-supplied synthetic Control Catalog file; enabling one stores a
// governance record and deploys nothing.

export const SERVICE = 'controltower';
export const CATALOG = 'controlcatalog';

// A success may carry an empty body (TagResource answers 204).
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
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

// ListControls takes its token and page size in the query string.
export function controlListPath(token) {
  return '/list-controls' + (token ? '?nextToken=' + encodeURIComponent(token) : '');
}

// Follow every NextToken of ListControls; fetchPage(path) resolves to a body.
export async function loadAllControls(fetchPage, limit = 50) {
  const controls = [];
  let token;
  for (let page = 0; page < limit; page++) {
    const result = await fetchPage(controlListPath(token));
    controls.push(...(result?.Controls || []));
    token = result?.NextToken;
    if (!token) return controls;
  }
  throw Error('ListControls returned more pages than the panel follows');
}

export function controlOptions(controls) {
  return controls.map(c => ({value: c.Arn, label: c.Name, description: c.Arn}));
}

const OU = /^arn:aws:organizations::[0-9]{12}:ou\/o-[a-z0-9]{10,32}\/ou-[0-9a-z]{4,32}-[a-z0-9]{8,32}$/;

// Build the EnableControl input, or say why the form cannot be sent.
// parameters is a JSON object whose members are the control's parameters.
export function enableInput({control, target, parameters}) {
  if (!control) return {error: 'control'};
  const ou = (target || '').trim();
  if (!OU.test(ou)) return {error: 'target'};
  const input = {controlIdentifier: control, targetIdentifier: ou};
  const text = (parameters || '').trim();
  if (text) {
    let value;
    try { value = JSON.parse(text); } catch { return {error: 'parameters'}; }
    if (!value || typeof value !== 'object' || Array.isArray(value)) return {error: 'parameters'};
    const list = Object.entries(value).map(([key, v]) => ({key, value: v}));
    if (list.length) input.parameters = list;
  }
  return {input};
}

export function enabledRows(response) {
  return (response?.enabledControls || []).map(e => ({
    arn: e.arn, control: e.controlIdentifier, target: e.targetIdentifier,
    status: e.statusSummary?.status || '', drift: e.driftStatusSummary?.driftStatus || '',
    lastOperation: e.statusSummary?.lastOperationIdentifier || ''
  }));
}

export function operationRows(response) {
  return (response?.controlOperations || []).map(o => ({
    id: o.operationIdentifier, type: o.operationType, status: o.status,
    control: o.controlIdentifier, target: o.targetIdentifier, enabled: o.enabledControlIdentifier, at: o.startTime
  }));
}

export function statusType(status) {
  return {SUCCEEDED: 'success', FAILED: 'error', UNDER_CHANGE: 'in-progress', IN_PROGRESS: 'in-progress'}[status] || 'info';
}

// Each section keeps its own request generation: only the latest request of a
// section may store its result, so a slow earlier response never overwrites a
// later one, and one section never hides another section's error.
export function sectionGate() {
  let current = 0;
  return {begin() { current += 1; return current; }, isCurrent(id) { return id === current; }};
}
