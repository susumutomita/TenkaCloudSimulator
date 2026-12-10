// Request and response helpers for the X-Ray trace panel. They only shape
// calls to the native API and check what it returned; nothing is derived
// that the stored segments do not say.
const traceForm = /^1-[0-9a-f]{8}-[0-9a-f]{24}$/;
const segmentForm = /^[0-9a-f]{16}$/;

export const summariesPath = '/TraceSummaries';
export const tracesPath = '/Traces';
export const windowSeconds = 6 * 3600;

// GetTraceSummaries accepts at most six hours.
export function recentWindow(nowMs) {
  const end = Math.floor(nowMs / 1000);
  return {StartTime: end - windowSeconds, EndTime: end};
}

// A continuation token is bound to its window, so a following page repeats it.
export function summaryQuery(range, token) {
  const query = {StartTime: range.StartTime, EndTime: range.EndTime, TimeRangeType: 'TraceId'};
  if (token) query.NextToken = token;
  return query;
}

const seconds = value => typeof value === 'number' && Number.isFinite(value) && value >= 0;
const flag = value => typeof value === 'boolean';
const text = value => typeof value === 'string';
const optional = (value, check) => value === undefined || check(value);
const instant = value => new Date(value * 1000).toISOString();

export function secondsText(value) {
  return seconds(value) ? value.toFixed(3) + ' s' : '-';
}

export function traceRows(data) {
  if (!Array.isArray(data?.TraceSummaries) || !optional(data.NextToken, text)) throw Error('Invalid trace summaries response.');
  const rows = data.TraceSummaries.map(item => {
    const http = item?.Http;
    if (!item || !text(item.Id) || !traceForm.test(item.Id) || !seconds(item.StartTime)
        || !optional(item.Duration, seconds) || !optional(item.ResponseTime, seconds)
        || !['HasFault', 'HasError', 'HasThrottle', 'IsPartial'].every(name => optional(item[name], flag))
        || !optional(http, value => value !== null && typeof value === 'object' && !Array.isArray(value))
        || !optional(http?.HttpMethod, text) || !optional(http?.HttpURL, text) || !optional(http?.HttpStatus, Number.isInteger)) {
      throw Error('Invalid trace summary.');
    }
    return {
      id: item.Id, started: instant(item.StartTime), duration: item.Duration, responseTime: item.ResponseTime,
      flags: ['Fault', 'Error', 'Throttle'].filter(name => item['Has' + name]).map(name => name.toLowerCase()),
      // HasFault and HasError describe the root segment; without one they are absent.
      rooted: item.HasFault !== undefined && item.HasError !== undefined,
      partial: item.IsPartial === true,
      method: http?.HttpMethod, url: http?.HttpURL, status: http?.HttpStatus,
    };
  });
  if (new Set(rows.map(row => row.id)).size !== rows.length) throw Error('Duplicate trace ID.');
  return {rows, next: data.NextToken || ''};
}

// segmentRows lists the stored segments of one BatchGetTraces trace with each
// parent before its children. A segment whose parent is not stored, or that
// sits on a parent cycle, is still listed once.
export function segmentRows(trace) {
  if (!Array.isArray(trace?.Segments)) throw Error('Invalid trace response.');
  const nodes = trace.Segments.map(item => {
    let document;
    try { document = JSON.parse(item?.Document); } catch { throw Error('Invalid segment document.'); }
    const open = document?.in_progress === true;
    if (!document || typeof document !== 'object' || !text(item.Id) || !segmentForm.test(item.Id) || document.id !== item.Id
        || !text(document.name) || !document.name || !seconds(document.start_time) || !optional(document.parent_id, text)
        || (open ? document.end_time !== undefined : !seconds(document.end_time) || document.end_time < document.start_time)) {
      throw Error('Invalid segment document.');
    }
    return {
      id: item.Id, name: document.name, parent: document.parent_id || '', start: document.start_time,
      started: instant(document.start_time), inProgress: open,
      duration: open ? undefined : Math.round((document.end_time - document.start_time) * 1e6) / 1e6,
      flags: ['fault', 'error', 'throttle'].filter(name => document[name] === true),
    };
  });
  const byId = new Map(nodes.map(node => [node.id, node]));
  if (byId.size !== nodes.length) throw Error('Duplicate segment ID.');
  const order = (a, b) => a.start - b.start || (a.id < b.id ? -1 : 1);
  const children = new Map();
  for (const node of nodes) {
    if (!byId.has(node.parent)) continue;
    if (!children.has(node.parent)) children.set(node.parent, []);
    children.get(node.parent).push(node);
  }
  const rows = [], listed = new Set();
  function place(node, depth) {
    if (listed.has(node.id)) return;
    listed.add(node.id);
    const {start, ...row} = node;
    rows.push({...row, depth});
    for (const child of (children.get(node.id) || []).sort(order)) place(child, depth + 1);
  }
  const sorted = [...nodes].sort(order);
  for (const node of sorted) if (!byId.has(node.parent)) place(node, 0);
  for (const node of sorted) place(node, 0);
  return rows;
}
