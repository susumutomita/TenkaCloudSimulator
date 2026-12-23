// Requests and pure helpers of the AWS Deadline Cloud jobs panel. The panel
// sends the rest-json requests an SDK sends and shows what they return. No
// worker exists: a task changes only through UpdateJob, UpdateStep and
// UpdateTask.

export const deadlineJobOperations = ['CreateJob', 'GetJob', 'ListJobs', 'UpdateJob', 'ListSteps', 'ListTasks'];
const farmPattern = /^farm-[0-9a-f]{32}$/, queuePattern = /^queue-[0-9a-f]{32}$/, jobPattern = /^job-[0-9a-f]{32}$/, stepPattern = /^step-[0-9a-f]{32}$/;

// parseBody accepts an empty body (HTTP 204 or a bare 200) as an empty object.
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const body = JSON.parse(text);
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Invalid response.');
  return body;
}

// deadlineRequest builds one request. ids holds farm, queue, job and step.
export function deadlineRequest(operation, region, ids, input = {}) {
  if (!farmPattern.test(ids.farm ?? '') || !queuePattern.test(ids.queue ?? '')) throw Error('Invalid farm or queue.');
  const headers = {'X-Simulator-Service': 'deadline', 'X-Simulator-Region': region};
  const json = {...headers, 'Content-Type': 'application/json'};
  const jobs = '/2023-10-12/farms/' + ids.farm + '/queues/' + ids.queue + '/jobs';
  const page = () => {
    const query = new URLSearchParams({maxResults: String(input.maxResults ?? 25)});
    if (input.nextToken) query.set('nextToken', input.nextToken);
    return '?' + query.toString();
  };
  const job = () => {
    if (!jobPattern.test(ids.job ?? '')) throw Error('Invalid job.');
    return jobs + '/' + ids.job;
  };
  switch (operation) {
    case 'ListJobs': return {path: jobs + page(), options: {method: 'GET', headers}};
    case 'CreateJob': return {path: jobs, options: {method: 'POST', headers: json, body: JSON.stringify(input)}};
    case 'GetJob': return {path: job(), options: {method: 'GET', headers}};
    case 'UpdateJob': return {path: job(), options: {method: 'PATCH', headers: json, body: JSON.stringify(input)}};
    case 'ListSteps': return {path: job() + '/steps' + page(), options: {method: 'GET', headers}};
    case 'ListTasks':
      if (!stepPattern.test(ids.step ?? '')) throw Error('Invalid step.');
      return {path: job() + '/steps/' + ids.step + '/tasks' + page(), options: {method: 'GET', headers}};
  }
  throw Error('Unknown Deadline Cloud panel operation.');
}

export async function deadlineCall(request, region, operation, ids, input, signal) {
  const {path, options} = deadlineRequest(operation, region, ids, input);
  const response = await request(path, {...options, signal, redirect: 'error'});
  const body = parseBody(await response.text());
  if (response.ok === false) {
    const failure = Error(body.message || body.Message || 'HTTP ' + response.status);
    failure.code = String(body.__type ?? '').split('#').pop() || response.headers?.get?.('x-amzn-errortype') || '';
    throw failure;
  }
  return body;
}

export function deadlineTime(value) {
  if (typeof value === 'number' && Number.isFinite(value) && value >= 0) return new Date(Math.round(value * 1000)).toISOString();
  if (typeof value === 'string' && !Number.isNaN(Date.parse(value))) return new Date(value).toISOString();
  return '';
}

export function jobRow(job) {
  return {id: job.jobId, name: job.name ?? '', lifecycle: job.lifecycleStatus ?? '', status: job.taskRunStatus ?? '',
    priority: job.priority ?? '', created: deadlineTime(job.createdAt), counts: job.taskRunStatusCounts ?? {}};
}

export function listPage(body, member) {
  if (!Array.isArray(body?.[member])) throw Error('Invalid ' + member + ' list.');
  return {items: body[member], next: typeof body.nextToken === 'string' && body.nextToken ? body.nextToken : undefined};
}

// allSteps follows nextToken from a tokenless first request, at most limit pages.
export async function allSteps(request, region, ids, signal, limit = 20) {
  const steps = [];
  let nextToken;
  for (let page = 0; page < limit; page++) {
    const body = await deadlineCall(request, region, 'ListSteps', ids, {maxResults: 100, nextToken}, signal);
    const {items, next} = listPage(body, 'steps');
    steps.push(...items.map(s => ({id: s.stepId, name: s.name ?? '', status: s.taskRunStatus ?? '', counts: s.taskRunStatusCounts ?? {}})));
    if (!next) return {steps, truncated: false};
    nextToken = next;
  }
  return {steps, truncated: true};
}

export function taskRow(task) {
  const parameters = Object.entries(task.parameters ?? {}).map(([name, value]) => name + '=' + Object.values(value ?? {})[0]).join(', ');
  return {id: task.taskId, status: task.runStatus ?? '', target: task.targetRunStatus ?? '', parameters};
}

// submitInput checks the submit form and returns the CreateJob input or {error}.
export function submitInput(template, type, priority) {
  if (typeof template !== 'string' || !template.trim()) return {error: 'template'};
  if (type !== 'JSON' && type !== 'YAML') return {error: 'type'};
  const number = Number(priority);
  if (!/^\d+$/.test(String(priority).trim()) || number > 100) return {error: 'priority'};
  return {input: {template, templateType: type, priority: number}};
}

// counted lists the non-zero task status counts.
export function counted(counts) {
  return Object.entries(counts ?? {}).filter(([, n]) => Number(n) > 0).map(([status, n]) => status + ' ' + n).join(', ');
}

// The job actions: a target task run status for UpdateJob, or the archive.
export const jobActions = [
  {key: 'READY', input: {targetTaskRunStatus: 'READY'}},
  {key: 'SUSPENDED', input: {targetTaskRunStatus: 'SUSPENDED'}},
  {key: 'CANCELED', input: {targetTaskRunStatus: 'CANCELED'}},
  {key: 'SUCCEEDED', input: {targetTaskRunStatus: 'SUCCEEDED'}},
  {key: 'FAILED', input: {targetTaskRunStatus: 'FAILED'}},
  {key: 'ARCHIVED', input: {lifecycleStatus: 'ARCHIVED'}},
];

export function firstPager() { return {index: 0, tokens: [undefined]}; }
export function nextPager(pager, token) {
  if (!token) return pager;
  const tokens = pager.tokens.slice(0, pager.index + 1);
  tokens[pager.index + 1] = token;
  return {index: pager.index + 1, tokens};
}
export function previousPager(pager) { return pager.index === 0 ? pager : {...pager, index: pager.index - 1}; }
export function currentToken(pager) { return pager.tokens[pager.index]; }
