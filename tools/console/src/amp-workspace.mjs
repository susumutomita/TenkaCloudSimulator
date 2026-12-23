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

// labelText writes a label set as Prometheus does.
export function labelText(metric) {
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

// Panel state for one selected workspace. Every selection starts from an
// empty state, so nothing of the previous workspace can be shown or saved.
export function selectWorkspace(id) {
  return {workspace: id || '', definitionStatus: id ? 'loading' : 'none', definition: null, draft: '', definitionError: null,
    rows: [], queryError: null, alerts: [], alertsError: null};
}

// describeResult applies a DescribeAlertManagerDefinition answer for id. An
// answer for a workspace that is no longer selected is ignored.
export function describeResult(state, id, status, body) {
  if (state.workspace !== id) return state;
  if (status === 404) return {...state, definitionStatus: 'absent', definition: null, draft: '', definitionError: null};
  if (status < 200 || status > 299) return {...state, definitionStatus: 'error', definition: null, draft: '', definitionError: errorText(status, body)};
  try {
    const text = decodeDefinition(body.alertManagerDefinition.data);
    return {...state, definitionStatus: 'loaded', definition: {text, modifiedAt: body.alertManagerDefinition.modifiedAt}, draft: text, definitionError: null};
  } catch {
    return {...state, definitionStatus: 'error', definition: null, draft: '', definitionError: 'The stored definition is not UTF-8 text.'};
  }
}

// A definition is saved (created or updated) only after the selected
// workspace's own Describe answered, and deleted only when it exists.
export function canSave(state) {
  return !!state.workspace && (state.definitionStatus === 'loaded' || state.definitionStatus === 'absent') && state.draft.trim() !== '';
}

export function canDelete(state) {
  return !!state.workspace && state.definitionStatus === 'loaded';
}

export function queryResult(state, id, status, body) {
  if (state.workspace !== id) return state;
  if (status < 200 || status > 299) return {...state, rows: [], queryError: errorText(status, body)};
  return {...state, rows: queryRows(body), queryError: null};
}

export function alertsResult(state, id, status, body) {
  if (state.workspace !== id) return state;
  if (status < 200 || status > 299) return {...state, alerts: [], alertsError: errorText(status, body)};
  return {...state, alerts: alertRows(body), alertsError: null};
}

// The console's shared request function throws Error("<status>: <message>")
// for a refused call. failureAnswer turns that back into a status and body,
// so a 404 from Describe means "no definition" and not a failure.
export function failureAnswer(error) {
  const match = /^(\d{3}): ([\s\S]*)$/.exec(error?.message || '');
  if (!match) throw error;
  return {status: Number(match[1]), ok: false, body: {message: match[2]}};
}

// regionSession keeps one workspace-list load per panel. Beginning a load
// aborts the previous one, and only the latest load may update the panel, so
// a late answer for an earlier Region is discarded.
export function regionSession() {
  let current = null;
  return {
    begin(region) {
      current?.controller.abort();
      current = {region, controller: new AbortController()};
      return current;
    },
    isCurrent(session) {
      return current === session && !session.controller.signal.aborted;
    },
    end() {
      current?.controller.abort();
      current = null;
    },
  };
}

// listWorkspaces reads every page of ListWorkspaces in one Region.
export function listWorkspaces(request, region, signal) {
  return collectPages(async token => {
    let response;
    try {
      response = await request(workspacesPath(token), {method: 'GET', signal, headers: {'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}});
    } catch (error) {
      if (error?.name === 'AbortError') throw error;
      const answer = failureAnswer(error);
      throw Error(errorText(answer.status, answer.body));
    }
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  });
}
