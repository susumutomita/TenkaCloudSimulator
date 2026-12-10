// Native AppFlow calls behind the flow run panel. DescribeFlowExecutionRecords
// and StartFlow are served by the simulator's own handlers, so the generic
// catalog descriptors do not list them and the panel calls them directly.
const flowName = /^[a-zA-Z0-9][\w!@#.-]{0,255}$/;
// A flow keeps its 100 newest runs; pages of 100 end well before this bound.
const maxPages = 5;

// startedAt is epoch seconds on the wire (a JSON number such as 1796903017.444).
// Anything that is not a finite date renders as a dash instead of throwing.
export function appFlowStarted(value) {
  const seconds = typeof value === 'number' ? value : typeof value === 'string' && value.trim() !== '' ? Number(value) : NaN;
  const date = new Date(seconds * 1000);
  return Number.isFinite(seconds) && !Number.isNaN(date.getTime()) ? date.toISOString() : '-';
}

export function appFlowRunnable(detail) {
  if (!detail || typeof detail.flowName !== 'string' || !flowName.test(detail.flowName)) return {ok: false, reason: 'unknown'};
  if (detail.triggerConfig?.triggerType !== 'OnDemand') return {ok: false, reason: 'trigger'};
  return {ok: true, reason: ''};
}

async function post(request, region, path, input, signal) {
  const response = await request(path, {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'appflow', 'X-Simulator-Region': region},
    body: JSON.stringify(input)});
  const text = await response.text();
  let body = {};
  if (text.trim()) {
    try { body = JSON.parse(text); } catch { body = null; }
  }
  if (response.ok === false) throw Error(appFlowError(response.status, body));
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('AppFlow returned an unreadable response.');
  return body;
}

// appFlowError names the HTTP status with the service's own message.
export function appFlowError(status, body) {
  const message = typeof body?.message === 'string' && body.message ? body.message : '';
  const names = {400: 'Invalid request', 402: 'Quota exceeded', 403: 'Access denied', 404: 'Not found', 409: 'Conflict'};
  return (names[status] || 'AppFlow error') + ' (HTTP ' + status + ')' + (message ? ': ' + message : '.');
}

// appFlowRuns reads every page of a flow's runs, newest first, following each
// token once. An empty body is a page without runs.
export async function appFlowRuns(request, region, name, signal) {
  const runs = [], seen = new Set();
  let token = '';
  for (let page = 0; page < maxPages; page++) {
    const body = await post(request, region, '/describe-flow-execution-records',
      {flowName: name, maxResults: 100, ...(token && {nextToken: token})}, signal);
    const list = body.flowExecutions ?? [];
    if (!Array.isArray(list)) throw Error('AppFlow returned an unreadable list of runs.');
    runs.push(...list.map(run => ({id: String(run.executionId ?? ''), status: String(run.executionStatus ?? ''),
      startedAt: run.startedAt, bytes: run.executionResult?.bytesWritten ?? null})));
    token = typeof body.nextToken === 'string' ? body.nextToken : '';
    if (!token) return runs;
    if (seen.has(token)) break;
    seen.add(token);
  }
  throw Error('AppFlow returned too many pages of runs.');
}

// appFlowStart runs an OnDemand flow and returns the execution id.
export async function appFlowStart(request, region, name, signal) {
  const body = await post(request, region, '/start-flow', {flowName: name}, signal);
  if (typeof body.executionId !== 'string' || !body.executionId) throw Error('AppFlow returned no execution id.');
  return body.executionId;
}
