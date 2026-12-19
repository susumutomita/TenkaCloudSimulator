// Pure helpers for the AWS IoT jobs panel. The panel calls the same REST API
// (model iot) as SDKs and Scalar.
export const PAGE_LIMIT = 50;
export const PAGE_SIZE = 100;
const JOB_ID = /^[a-zA-Z0-9_-]{1,64}$/;
const NAME = /^[a-zA-Z0-9:_-]{1,128}$/;
const DOCUMENT_CONTROL = /[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/;
const TEXT_CONTROL = /[\u0000-\u001f\u007f-\u009f]/;

export const iotJobsOperations = ['ListJobs', 'DescribeJob', 'CreateJob', 'CancelJob', 'DeleteJob', 'ListJobExecutionsForJob'];

/** Parse a response body; a 204 or other empty body is an empty object. */
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  if (!trimmed) return {};
  const value = JSON.parse(trimmed);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected AWS IoT response.');
  return value;
}

export function errorText(status, body) {
  return body.message || body.Message || 'HTTP ' + status;
}

/** Path of a request with its query members, absent values left out. */
export function withQuery(path, query) {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query || {})) {
    if (value !== undefined && value !== '' && value !== false) params.set(key, String(value));
  }
  const text = params.toString();
  return text ? path + '?' + text : path;
}

/**
 * Follows nextToken until it is absent: the first page carries no token and
 * each later page the token the previous page returned. It stops at
 * PAGE_LIMIT pages and says so rather than looking complete.
 */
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

export function jobsPath(token) {
  return withQuery('/jobs', {maxResults: PAGE_SIZE, nextToken: token});
}

export function executionsPath(jobId, token) {
  return withQuery('/jobs/' + encodeURIComponent(jobId) + '/things', {maxResults: PAGE_SIZE, nextToken: token});
}

export function jobRows(jobs) {
  return jobs.map(j => ({id: j.jobId, status: j.status || '', created: j.createdAt || 0, completed: j.completedAt || 0}));
}

export function executionRows(summaries) {
  return summaries.map(s => {
    const summary = s.jobExecutionSummary || {};
    const arn = s.thingArn || '';
    return {thing: arn.slice(arn.indexOf(':thing/') + 7), status: summary.status || '', queued: summary.queuedAt || 0,
      started: summary.startedAt || 0, updated: summary.lastUpdatedAt || 0};
  });
}

/** Target ARNs of the create form: one thing or thing group name per line. */
export function targetARNs(form, region, account) {
  return form.targets.split('\n').map(line => line.trim()).filter(Boolean).map(name => {
    const [kind, value] = name.startsWith('group:') ? ['thinggroup', name.slice(6)] : ['thing', name];
    return `arn:aws:iot:${region}:${account}:${kind}/${value}`;
  });
}

/** The name of the first invalid create field, or '' when CreateJob may be sent. */
export function createProblem(form) {
  if (!JOB_ID.test(form.jobId)) return 'jobId';
  const names = form.targets.split('\n').map(line => line.trim()).filter(Boolean);
  if (names.length < 1 || names.length > 100 || names.some(name => !NAME.test(name.startsWith('group:') ? name.slice(6) : name))) return 'targets';
  if (form.document.length > 32768 || DOCUMENT_CONTROL.test(form.document)) return 'document';
  if (form.description.length > 2028 || TEXT_CONTROL.test(form.description)) return 'description';
  return '';
}

export function createInput(form, region, account) {
  const input = {targets: targetARNs(form, region, account), document: form.document};
  if (form.description) input.description = form.description;
  return input;
}

export function formatTime(seconds) {
  return seconds ? new Date(Number(seconds) * 1000).toISOString() : '';
}

/** latestOnly hands out tickets; only the newest one may publish its answer. */
export function latestOnly() {
  let latest = 0;
  return {
    begin() { latest += 1; return latest; },
    current(ticket) { return ticket === latest; },
    cancel() { latest += 1; },
  };
}

/** Loads one job: DescribeJob, then every page of ListJobExecutionsForJob. */
export async function loadJob(call, jobId, signal) {
  const described = await call('GET', '/jobs/' + encodeURIComponent(jobId), undefined, signal);
  const executions = await collectPages(token => call('GET', executionsPath(jobId, token), undefined, signal), r => r.executionSummaries);
  return {job: described.job || {}, executions: executionRows(executions.items), truncated: executions.truncated};
}
