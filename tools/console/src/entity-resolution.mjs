// Pure helpers for the Entity Resolution record matching panel.
export const UNIQUE_ID = /^[a-zA-Z0-9_-]{1,38}$/;
export const PAGE_LIMIT = 100;

// One "field=value" per line. A field repeated on two lines is an error, so a
// silently dropped line cannot change what is matched.
export function parseAttributes(text) {
  const attributes = {};
  for (const [index, raw] of String(text || '').split('\n').entries()) {
    if (!raw.trim()) continue;
    const at = raw.indexOf('=');
    const key = at < 0 ? '' : raw.slice(0, at).trim();
    if (!key) return {error: 'line', line: index + 1};
    if (Object.hasOwn(attributes, key)) return {error: 'duplicate', line: index + 1, key};
    attributes[key] = raw.slice(at + 1);
  }
  return {attributes};
}

export function matchRequest(workflow, source, uniqueId, attributes) {
  return {
    path: '/matchingworkflows/' + encodeURIComponent(workflow) + '/generateMatches',
    body: {records: [{inputSourceARN: source, uniqueId, recordAttributeMap: attributes}]},
  };
}

export function validMatch(workflow, source, uniqueId, attributes) {
  return Boolean(workflow && source && UNIQUE_ID.test(uniqueId) && attributes && Object.keys(attributes).length);
}

// An empty body (204 or no content) is an empty object, not a parse error.
export async function readBody(response) {
  const text = await response.text();
  return text ? JSON.parse(text) : {};
}

// Follow nextToken until it is absent. A server that never stops is refused
// after PAGE_LIMIT pages instead of looping.
export async function listAll(request, path, member) {
  const items = [];
  let token = '';
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const separator = path.includes('?') ? '&' : '?';
    const response = await request(token ? path + separator + 'nextToken=' + encodeURIComponent(token) : path);
    const body = await readBody(response);
    if (!response.ok) throw Error(body.message || 'HTTP ' + response.status);
    items.push(...(body[member] || []));
    token = body.nextToken || '';
    if (!token) return items;
  }
  throw Error('The list did not end after ' + PAGE_LIMIT + ' pages.');
}

// Table rows of the group a record was matched into.
export function groupRows(result) {
  const rows = [];
  for (const group of result?.matchGroups || [])
    for (const record of group.records || [])
      rows.push({key: group.matchId + ':' + record.inputSourceARN + ':' + record.recordId, matchId: group.matchId,
        rule: group.matchRule || '', source: record.inputSourceARN, recordId: record.recordId});
  return rows;
}

// Runs one load per selection and publishes {key, loading, data, error}.
// Selecting again aborts the load in flight and clears what the previous
// selection showed; the result or failure of an earlier selection is dropped,
// whenever it arrives. An empty key selects nothing.
export function selectionLoader(load, publish) {
  let controller = null;
  return function select(key) {
    if (controller) controller.abort();
    controller = null;
    if (!key) {
      publish({key: '', loading: false, data: null, error: ''});
      return Promise.resolve();
    }
    const own = new AbortController();
    controller = own;
    publish({key, loading: true, data: null, error: ''});
    return Promise.resolve().then(() => load(key, own.signal)).then(
      data => { if (controller === own) publish({key, loading: false, data, error: ''}); },
      error => { if (controller === own) publish({key, loading: false, data: null, error: String(error?.message || error)}); });
  };
}

export function jobsPath(workflow) {
  return '/matchingworkflows/' + encodeURIComponent(workflow) + '/jobs';
}

// The key of a job selection is the workflow and the job ID, so a job detail
// can never be shown under another workflow.
export function jobKey(workflow, jobId) {
  return workflow && jobId ? workflow + '\n' + jobId : '';
}

export function jobPath(key) {
  const [workflow, jobId] = key.split('\n');
  return jobsPath(workflow) + '/' + encodeURIComponent(jobId);
}

export function formatTime(seconds) {
  return seconds === undefined || seconds === null ? '' : new Date(Number(seconds) * 1000).toISOString();
}

// One row per documented job metric, in the order of the API reference.
export function metricRows(job) {
  const metrics = job?.metrics || {};
  return ['inputRecords', 'totalRecordsProcessed', 'recordsNotProcessed', 'deleteRecordsProcessed', 'matchIDs']
    .filter(name => metrics[name] !== undefined).map(name => ({name, value: String(metrics[name])}));
}
