// Pure helpers for the Amazon Simple Workflow Service panel.
export const TARGET_PREFIX = 'SimpleWorkflowService.';
export const PAGE_LIMIT = 50;
const NAME_FORBIDDEN = /[:/|\u0000-\u001f\u007f-\u009f]/;

export function targetFor(operation) {
  return TARGET_PREFIX + operation;
}

// Void operations answer with an empty or 204 body; an empty body is {}.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

// SWF names must not contain a colon, slash, vertical bar or control character
// and must not be the literal "arn".
export function validName(value) {
  const text = String(value ?? '');
  return text.length >= 1 && text.length <= 256 && text !== 'arn' && !NAME_FORBIDDEN.test(text);
}

export function validRetention(value) {
  const text = String(value ?? '').trim();
  if (text === 'NONE') return true;
  return /^\d{1,8}$/.test(text) && Number(text) <= 90;
}

// Follows nextPageToken until it is absent. The first request carries no token
// and each later request carries the token the previous page returned. It stops
// at PAGE_LIMIT pages and says so rather than looking complete.
export async function collectPages(fetchPage, pick) {
  const items = [];
  let token;
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetchPage(token);
    items.push(...(pick(result) || []));
    token = result.nextPageToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function domainRows(infos) {
  return infos.map(info => ({name: info.name, status: info.status, description: info.description || '', arn: info.arn || ''}))
    .sort((a, b) => a.name.localeCompare(b.name));
}

// Open executions first, then closed ones, newest start first within each.
export function executionRows(open, closed) {
  const row = info => ({key: info.execution.workflowId + '/' + info.execution.runId, workflowId: info.execution.workflowId,
    runId: info.execution.runId, type: info.workflowType.name + ' ' + info.workflowType.version, status: info.executionStatus,
    closeStatus: info.closeStatus || '', started: info.startTimestamp, closed: info.closeTimestamp || 0});
  const byStart = (a, b) => b.started - a.started || a.key.localeCompare(b.key);
  return [...open.map(row).sort(byStart), ...closed.map(row).sort(byStart)];
}

export function startInput(domain, form) {
  const input = {domain, workflowId: form.workflowId.trim(), workflowType: {name: form.typeName.trim(), version: form.typeVersion.trim()}};
  if (form.input) input.input = form.input;
  return input;
}

export function startProblem(form) {
  if (!validName(form.workflowId.trim())) return 'workflowId';
  if (!validName(form.typeName.trim())) return 'typeName';
  if (!validName(form.typeVersion.trim())) return 'typeVersion';
  return '';
}

export function formatTime(seconds) {
  return seconds ? new Date(Number(seconds) * 1000).toISOString() : '';
}
