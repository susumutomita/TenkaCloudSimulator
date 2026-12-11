// Pure helpers for the Amazon Keyspaces panel.
export const TARGET_PREFIX = 'KeyspacesService.';
export const PAGE_LIMIT = 50;
const NAME = /^[a-zA-Z0-9][a-zA-Z0-9_]{0,47}$/;

export function targetFor(operation) {
  return TARGET_PREFIX + operation;
}

// An empty or 204 body is {}.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

// The KeyspaceName and TableName pattern of the official model.
export function validName(value) {
  return NAME.test(String(value ?? ''));
}

// Follows nextToken until it is absent. The first request carries no token and
// each later request carries the token the previous page returned. It stops at
// PAGE_LIMIT pages and says so rather than looking complete.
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

// One row per column of a table schema, in schema order, with its role.
export function columnRows(schema) {
  const lower = value => String(value ?? '').toLowerCase();
  const partition = (schema?.partitionKeys || []).map(k => lower(k.name));
  const clustering = new Map((schema?.clusteringKeys || []).map(k => [lower(k.name), k.orderBy]));
  const fixed = (schema?.staticColumns || []).map(k => lower(k.name));
  return (schema?.allColumns || []).map(column => {
    const key = lower(column.name);
    let role = 'regular';
    if (partition.includes(key)) role = 'partition key';
    else if (clustering.has(key)) role = 'clustering key ' + clustering.get(key);
    else if (fixed.includes(key)) role = 'static';
    return {name: column.name, type: column.type, role};
  });
}

export function formatTime(seconds) {
  return seconds ? new Date(Number(seconds) * 1000).toISOString() : '';
}

// The UpdateTable input that adds one column, or null when the form is incomplete.
export function addColumnInput(keyspaceName, tableName, form) {
  const name = String(form?.name ?? '').trim();
  const type = String(form?.type ?? '').trim();
  if (!keyspaceName || !tableName || !name || !type) return null;
  return {keyspaceName, tableName, addColumns: [{name, type}]};
}

// The table a write may target: the selected one, and only once the detail on
// screen was loaded for that same keyspace and table.
export function writableTable(keyspaceName, tableName, detail) {
  if (!keyspaceName || !tableName || !detail?.data || detail.loading || detail.error) return null;
  if (detail.key !== keyspaceName + '/' + tableName) return null;
  if (detail.data.keyspaceName !== keyspaceName || detail.data.tableName !== tableName) return null;
  return {keyspaceName, tableName};
}

// Runs one load per selection and publishes {key, loading, data, error}.
// Selecting again aborts the load in flight and clears what the previous
// selection showed; a result or failure of an earlier selection is dropped,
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

// The outcome of one form replaces only that form's earlier outcome; null clears it.
export function nextFeedback(current, form, outcome) {
  const next = {...current};
  if (outcome) next[form] = outcome;
  else delete next[form];
  return next;
}

// The details to load again after a column was added: the table, and the
// selected type of the same keyspace, whose "used by tables" may have changed.
export function reloadAfterColumn(input, keyspaceName, typeName) {
  const keys = [input.keyspaceName + '/' + input.tableName];
  if (typeName && keyspaceName === input.keyspaceName) keys.push(input.keyspaceName + '/' + typeName);
  return keys;
}
