// Pure helpers for the Amazon Redshift Data API statements panel.
export const TARGET_PREFIX = 'RedshiftData.';
export const PAGE_LIMIT = 50;
export const PAGE_SIZE = 100;
const CLUSTER = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/;
const CONTROL = /[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/;
const LINE_CONTROL = /[\u0000-\u001f\u007f]/;

export function targetFor(operation) {
  return TARGET_PREFIX + operation;
}

// An empty body is {}; every other body must be JSON.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

// Follows NextToken until it is absent. The first request carries no token and
// each later one carries the token the previous page returned. It stops at
// PAGE_LIMIT pages and says so rather than looking complete.
export async function collectPages(fetchPage, pick) {
  const items = [];
  let token;
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetchPage(token);
    items.push(...(pick(result) || []));
    token = result.NextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function listInput(token) {
  return {Status: 'ALL', MaxResults: PAGE_SIZE, ...(token ? {NextToken: token} : {})};
}

export function statementRows(statements) {
  return statements.map(s => ({id: s.Id, name: s.StatementName || '', status: s.Status, query: s.QueryString || '',
    created: s.CreatedAt || 0}));
}

// The ExecuteStatement input of the form, or the name of the first invalid field.
export function executeProblem(form) {
  if (form.cluster.length > 63 || !CLUSTER.test(form.cluster)) return 'cluster';
  if (!form.database || LINE_CONTROL.test(form.database)) return 'database';
  if (!form.dbUser || LINE_CONTROL.test(form.dbUser)) return 'dbUser';
  if (form.name.length > 2048 || LINE_CONTROL.test(form.name)) return 'name';
  if (!form.sql.trim() || CONTROL.test(form.sql)) return 'sql';
  return '';
}

export function executeInput(form) {
  const input = {ClusterIdentifier: form.cluster, Database: form.database, DbUser: form.dbUser, Sql: form.sql};
  if (form.name) input.StatementName = form.name;
  return input;
}

// Turns a GetStatementResult answer into column names and rows of text.
export function resultTable(result) {
  const columns = (result.ColumnMetadata || []).map((c, i) => ({id: 'c' + i, name: c.label || c.name || '?column?', type: c.typeName || ''}));
  const rows = (result.Records || []).map((record, r) => {
    const row = {key: 'r' + r};
    record.forEach((field, i) => { row['c' + i] = fieldText(field); });
    return row;
  });
  return {columns, rows};
}

export function fieldText(field) {
  if (!field || field.isNull) return 'NULL';
  for (const key of ['longValue', 'doubleValue', 'stringValue', 'booleanValue', 'blobValue']) {
    if (key in field) return String(field[key]);
  }
  return '';
}

export function formatTime(seconds) {
  return seconds ? new Date(Number(seconds) * 1000).toISOString() : '';
}

// latestOnly hands out one ticket per load; only the newest ticket is current,
// so an answer for a statement that is no longer selected is dropped.
export function latestOnly() {
  let latest = 0;
  return {
    begin() { latest += 1; return latest; },
    current(ticket) { return ticket === latest; },
    cancel() { latest += 1; },
  };
}

// Loads the detail of one statement: DescribeStatement, then
// GetStatementResult when it finished with a result set.
export async function loadDetail(call, id, signal) {
  const description = await call('DescribeStatement', {Id: id}, signal);
  const result = description.Status === 'FINISHED' && description.HasResultSet ? await call('GetStatementResult', {Id: id}, signal) : null;
  return {description, table: result ? resultTable(result) : null};
}
