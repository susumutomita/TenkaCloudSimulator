// Pure helpers for the AWS Launch Wizard panel.
export const SERVICE = 'launchwizard';
export const PAGE_LIMIT = 50;
export const lwOperations = ['ListWorkloads', 'ListWorkloadDeploymentPatterns', 'GetWorkloadDeploymentPattern', 'CreateDeployment',
  'ListDeployments', 'ListDeploymentEvents', 'DeleteDeployment'];

export function lwPanel(service) {
  return service.model === 'launch-wizard' && lwOperations.every(op => service.operations.includes(op));
}

export function pathFor(operation) {
  return '/' + operation.charAt(0).toLowerCase() + operation.slice(1);
}

// An empty or 204 body is an empty object.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

export async function lwCall(request, region, operation, input, signal) {
  const response = await request(pathFor(operation), {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const text = await response.text();
  let body;
  try { body = parseBody(text); } catch { body = {}; }
  if (!response.ok) {
    const code = response.headers?.get?.('x-amzn-errortype')?.split(':')[0] || body.__type || '';
    throw Error((code ? code + ': ' : '') + (body.message || body.Message || 'HTTP ' + response.status));
  }
  return body;
}

// The console's shared request function throws for a refused call with the
// X-Amzn-ErrorType name in error.code; lwCall's own error starts with it.
export function errorCode(error) {
  return error?.code || String(error?.message || '').split(':')[0];
}

// A dry run that would succeed answers the DryRunOperation error.
export function dryRunPassed(error) {
  return errorCode(error) === 'DryRunOperation';
}

// Follows nextToken: the first request carries none and each later one the
// token the previous page returned. It stops at PAGE_LIMIT pages and says so.
export async function collectPages(fetchPage, pick) {
  const items = [];
  let token;
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetchPage(token);
    items.push(...(pick(result) || []));
    token = result.nextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// Page tokens: index 0 is the tokenless first page; the token a page returns
// is stored at the next index.
export function storeNextToken(tokens, index, next) {
  const kept = tokens.slice(0, index + 1);
  kept[index] = index === 0 ? undefined : tokens[index];
  if (next) kept[index + 1] = next;
  return kept;
}

export function pageRequest(tokens, index, maxResults) {
  const input = {maxResults};
  if (index > 0 && tokens[index]) input.nextToken = tokens[index];
  return input;
}

export function hasNext(tokens, index) {
  return Boolean(tokens[index + 1]);
}

// The specifications text must be one JSON object of 1 to 100 string values.
export function parseSpecifications(text) {
  let value;
  try { value = JSON.parse(String(text || '')); } catch { return {error: 'json'}; }
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {error: 'object'};
  const entries = Object.entries(value);
  if (entries.length < 1 || entries.length > 100) return {error: 'count'};
  if (entries.some(([, v]) => typeof v !== 'string')) return {error: 'string'};
  return {value};
}

export function validDeploymentName(value) {
  return /^[A-Za-z0-9_.-]{1,50}$/.test(String(value ?? ''));
}

export function fieldRows(pattern) {
  return (pattern?.specifications || []).map(field => ({
    name: field.name, required: field.required || '', description: field.description || '',
    allowed: (field.allowedValues || []).join(', '),
    conditions: (field.conditionals || []).map(c => `${c.name} ${c.comparator === 'NotEqual' ? '≠' : '='} ${c.value}`).join(' and ')}));
}

export function deploymentRows(response) {
  return (response.deployments || []).map(d => ({id: d.id, name: d.name || '', workloadName: d.workloadName || '',
    patternName: d.patternName || '', status: d.status || '', createdAt: d.createdAt || 0}));
}

export function eventRows(events) {
  return events.map((e, index) => ({key: index, name: e.name || '', status: e.status || '', statusReason: e.statusReason || '',
    description: e.description || '', timestamp: e.timestamp || 0}));
}

export function statusType(status) {
  return {COMPLETED: 'success', FAILED: 'error', DELETE_FAILED: 'error', DELETED: 'stopped'}[status] || 'in-progress';
}

export function formatTime(seconds) {
  return seconds ? new Date(Number(seconds) * 1000).toISOString() : '';
}

// latestLoader keeps one request in flight per section: starting a new load
// aborts the previous one, and a result is applied only while its load is
// still the latest, so an older response that resolves last is dropped.
export function latestLoader() {
  let current = null;
  return {
    start() {
      if (current) current.abort();
      const controller = new AbortController();
      current = controller;
      return {signal: controller.signal, latest: () => current === controller};
    },
    cancel() {
      if (current) current.abort();
      current = null;
    },
  };
}

// A deployment selection belongs to the page it was made on: moving to another
// page clears it, and a reload of the same page keeps it only while the
// deployment is still listed. Delete therefore never targets a row that is not
// on screen.
export function selectionAfterPage(selected, rows, samePage) {
  return samePage && selected && rows.some(row => row.id === selected) ? selected : null;
}

// loadLatest runs one load of a section through its latestLoader. It reports
// loading at once and, only while this load is still the latest, its result or
// failure and then the end of loading, so a slow table shows "Loading" instead
// of "empty" and an older load that resolves last changes nothing.
export async function loadLatest(loader, work, {start, result, failure, done}) {
  const load = loader.start();
  start();
  try {
    const value = await work(load.signal);
    if (load.latest()) result(value);
  } catch (error) {
    if (load.latest()) failure(error);
  } finally {
    if (load.latest()) done();
  }
}
