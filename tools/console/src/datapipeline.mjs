// Pure helpers for the AWS Data Pipeline panel. The panel calls the same JSON API as SDKs and Scalar.

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Data Pipeline response.');
  return value;
}

/** Error text of a failure; the service sends message or Message. */
export function errorText(status, body) {
  return body.message || body.Message || 'HTTP ' + status;
}

/** The request of one operation. The marker of a later page is sent only when one was returned. */
export function operationRequest(operation, region, input) {
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': 'DataPipeline.' + operation, 'X-Simulator-Region': region}, body: JSON.stringify(input || {})}};
}

/**
 * Read every page of a marker-paged list. The first request carries no marker; each returned marker
 * is sent with the next request. Stops after maxPages and reports that more results exist.
 */
export async function collectPages(fetchPage, maxPages = 10) {
  const pages = [];
  let marker;
  do {
    const page = await fetchPage(marker);
    pages.push(page);
    marker = page.hasMoreResults && page.marker ? page.marker : undefined;
  } while (marker && pages.length < maxPages);
  return {pages, truncated: Boolean(marker)};
}

/** Split a list into batches of at most size items, for the 25-id limits of the API. */
export function batches(list, size = 25) {
  const out = [];
  for (let i = 0; i < list.length; i += size) out.push(list.slice(i, i + size));
  return out;
}

export function fieldValue(fields, key) {
  const field = (fields || []).find(f => f.key === key);
  return field ? (field.stringValue ?? field.refValue ?? '') : '';
}

/** Pipelines of ListPipelines pages joined with their described state. */
export function pipelineRows(pages, described) {
  const states = new Map(described.flatMap(page => page.pipelineDescriptionList || [])
    .map(p => [p.pipelineId, fieldValue(p.fields, '@pipelineState')]));
  return pages.flatMap(page => page.pipelineIdList || []).map(p => ({id: p.id, name: p.name, state: states.get(p.id) || ''}));
}

/**
 * Instances of a pipeline in run order with their status, times and, for a run that executed and
 * failed, the failure text of its attempt (matched by the attempt's @instanceParent).
 */
export function runRows(described, attempts = []) {
  const failures = new Map(attempts.flatMap(page => page.pipelineObjects || [])
    .map(o => [fieldValue(o.fields, '@instanceParent'), fieldValue(o.fields, 'errorMessage')]));
  return described.flatMap(page => page.pipelineObjects || []).map(o => ({
    id: o.id, status: fieldValue(o.fields, '@status'), scheduled: fieldValue(o.fields, '@scheduledStartTime'),
    ended: fieldValue(o.fields, '@actualEndTime'), error: failures.get(o.id) || ''
  }));
}

export function stateType(state) {
  if (state === 'SCHEDULED' || state === 'FINISHED') return 'success';
  if (state === 'FAILED') return 'error';
  if (state === 'CANCELED' || state === 'INACTIVE') return 'stopped';
  return state ? 'in-progress' : 'pending';
}

/** Messages of a validate or put response: one line per validation error and warning. */
export function validationLines(result) {
  const lines = [];
  for (const [list, key, label] of [[result.validationErrors, 'errors', 'Error'], [result.validationWarnings, 'warnings', 'Warning']]) {
    for (const item of list || []) for (const message of item[key] || []) lines.push(label + (item.id ? ' in ' + item.id : '') + ': ' + message);
  }
  return lines;
}

/** The definition text the editor shows, and the objects it submits. */
export function definitionText(objects) {
  return JSON.stringify(objects || [], null, 2);
}

export function parseDefinition(text) {
  const value = JSON.parse(text);
  if (!Array.isArray(value)) throw Error('The definition must be a JSON list of pipeline objects.');
  return value;
}
