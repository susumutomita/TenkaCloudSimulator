// Pure helpers of the Managed Service for Prometheus workspace panel.

export const SERVICE = 'aps';

// Success bodies may be empty (DeleteAlertManagerDefinition answers 202).
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

// The definition blob travels as base64 of UTF-8 text.
export function encodeDefinition(text) {
  const bytes = new TextEncoder().encode(text);
  let binary = '';
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary);
}

export function decodeDefinition(base64) {
  const binary = atob(base64 || '');
  const bytes = Uint8Array.from(binary, c => c.charCodeAt(0));
  return new TextDecoder('utf-8', {fatal: true}).decode(bytes);
}

export function workspacesPath(token) {
  return '/workspaces' + (token ? '?nextToken=' + encodeURIComponent(token) : '');
}

// collectPages follows nextToken until the last page; fetchPage(token)
// resolves to one ListWorkspaces body. A repeated token stops with an error.
export async function collectPages(fetchPage, member = 'workspaces') {
  const items = [];
  const seen = new Set();
  let token;
  for (;;) {
    const body = await fetchPage(token);
    items.push(...(body[member] || []));
    token = body.nextToken;
    if (!token) return items;
    if (seen.has(token)) throw Error('The service repeated a page token.');
    seen.add(token);
  }
}

export function queryPath(workspace, query) {
  return '/workspaces/' + encodeURIComponent(workspace) + '/api/v1/query?query=' + encodeURIComponent(query);
}

function labelText(metric) {
  const entries = Object.entries(metric || {}).filter(([k]) => k !== '__name__').sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0);
  const name = metric?.__name__ || '';
  return name + '{' + entries.map(([k, v]) => k + '="' + v + '"').join(', ') + '}';
}

// queryRows turns an instant query response into table rows.
export function queryRows(body) {
  const data = body?.data;
  if (!data) return [];
  if (data.resultType === 'scalar') return [{key: 'scalar', series: '(scalar)', value: data.result[1]}];
  return (data.result || []).map(item => ({key: labelText(item.metric), series: labelText(item.metric), value: item.value[1]}));
}

export function alertRows(body) {
  return (body?.data?.alerts || []).map(alert => ({
    key: JSON.stringify(alert.labels),
    name: alert.labels?.alertname || '',
    labels: labelText(Object.fromEntries(Object.entries(alert.labels || {}).filter(([k]) => k !== 'alertname'))),
    state: alert.state,
    activeAt: alert.activeAt,
    value: alert.value,
  }));
}

export function errorText(status, body) {
  return body?.message || body?.error || 'HTTP ' + status;
}
