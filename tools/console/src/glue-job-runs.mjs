// Pure helpers for the Glue visual job run panel.
export const TARGET_PREFIX = 'AWSGlue';
export const PAGE_SIZE = 25;

export const requestFor = (op, input, region) => ({
  path: '/',
  options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': TARGET_PREFIX + '.' + op, 'X-Simulator-Region': region}, body: JSON.stringify(input)},
});

// An empty body (HTTP 204 or 200 with no content) is an empty result; an error
// body carries the modeled message.
export function parseBody(status, text) {
  let body = {};
  if (text && text.trim()) {
    try { body = JSON.parse(text); } catch { throw new Error('HTTP ' + status); }
  }
  if (status < 200 || status >= 300) throw new Error(body.message || body.Message || 'HTTP ' + status);
  return body;
}

// Timestamps arrive as epoch seconds on the JSON protocol.
export const isoTime = seconds => Number.isFinite(Number(seconds)) && seconds !== undefined && seconds !== null
  ? new Date(Math.round(Number(seconds) * 1000)).toISOString() : '';

export function runRows(runs) {
  return (runs || []).map(run => ({
    id: run.Id, state: run.JobRunState, started: isoTime(run.StartedOn), completed: isoTime(run.CompletedOn),
    seconds: run.ExecutionTime ?? 0, error: run.ErrorMessage || '',
  }));
}

// The first page is tokenless; each returned NextToken is kept at the next
// page's index, so going back reuses the token that produced that page.
export function rememberToken(tokens, index, next) {
  const kept = tokens.slice(0, index + 1);
  if (next) kept[index + 1] = next;
  return kept;
}

export const canStart = (job, busy) => !busy && typeof job === 'string' && job.trim() !== '';

export function jobNames(pages) {
  return [...new Set(pages.flatMap(page => page.JobNames || []))].sort();
}
