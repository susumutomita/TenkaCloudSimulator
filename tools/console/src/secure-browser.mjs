// Calls behind the WorkSpaces Secure Browser association panel. The
// Associate*/Disassociate* operations are native handlers, so the generic
// catalog descriptors do not list them and the panel calls them directly.
export const sbKinds = ['userSettings', 'networkSettings'];
const portalArn = /^arn:aws:workspaces-web:[a-z0-9-]+:[0-9]{12}:portal\/[0-9a-fA-F-]{36}$/;
const settingsArn = {
  userSettings: /^arn:aws:workspaces-web:[a-z0-9-]+:[0-9]{12}:userSettings\/[0-9a-fA-F-]{36}$/,
  networkSettings: /^arn:aws:workspaces-web:[a-z0-9-]+:[0-9]{12}:networkSettings\/[0-9a-fA-F-]{36}$/,
};
// 50 resources of a kind per Region; pages of 25 end well before this bound.
const maxPages = 5;

export function sbHeaders(region) {
  return {'X-Simulator-Service': 'workspaces-web', 'X-Simulator-Region': region};
}

// sbError names the HTTP status with the service's own message.
export function sbError(status, body) {
  const message = typeof body?.message === 'string' && body.message ? body.message : '';
  const names = {400: 'Invalid request', 403: 'Access denied', 404: 'Not found', 409: 'Conflict'};
  return (names[status] || 'WorkSpaces Secure Browser error') + ' (HTTP ' + status + ')' + (message ? ': ' + message : '.');
}

async function call(request, region, method, path, signal) {
  const response = await request(path, {method, signal, redirect: 'error', headers: sbHeaders(region)});
  const text = await response.text();
  let body = {};
  if (text.trim()) {
    try { body = JSON.parse(text); } catch { body = null; }
  }
  if (response.ok === false) throw Error(sbError(response.status, body));
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('WorkSpaces Secure Browser returned an unreadable response.');
  return body;
}

// sbList reads every page of one list operation, following each token once.
export async function sbList(request, region, path, key, signal) {
  const items = [], seen = new Set();
  let token = '';
  for (let page = 0; page < maxPages; page++) {
    const body = await call(request, region, 'GET', path + '?maxResults=25' + (token ? '&nextToken=' + encodeURIComponent(token) : ''), signal);
    const list = body[key] ?? [];
    if (!Array.isArray(list)) throw Error('WorkSpaces Secure Browser returned an unreadable response.');
    items.push(...list);
    token = typeof body.nextToken === 'string' ? body.nextToken : '';
    if (!token) return items;
    if (seen.has(token)) break;
    seen.add(token);
  }
  throw Error('WorkSpaces Secure Browser returned too many pages.');
}

// sbLoad reads portals and both settings kinds of one Region. Each list is
// read on its own: a refused list leaves the others readable and reports its
// own error in errors[kind].
export async function sbLoad(request, region, signal) {
  const kinds = [['portals', '/portals'], ['userSettings', '/userSettings'], ['networkSettings', '/networkSettings']];
  const results = await Promise.allSettled(kinds.map(([key, path]) => sbList(request, region, path, key, signal)));
  const lists = {}, errors = {};
  kinds.forEach(([key], i) => {
    lists[key] = results[i].status === 'fulfilled' ? results[i].value : [];
    if (results[i].status === 'rejected') errors[key] = results[i].reason?.message || String(results[i].reason);
  });
  return {
    portals: lists.portals.filter(p => portalArn.test(p?.portalArn)).map(p => ({
      arn: p.portalArn, name: typeof p.displayName === 'string' && p.displayName ? p.displayName : '-', status: p.portalStatus ?? '-',
      userSettings: typeof p.userSettingsArn === 'string' ? p.userSettingsArn : '', networkSettings: typeof p.networkSettingsArn === 'string' ? p.networkSettingsArn : ''})),
    userSettings: lists.userSettings.map(s => s?.userSettingsArn).filter(a => settingsArn.userSettings.test(a)),
    networkSettings: lists.networkSettings.map(s => s?.networkSettingsArn).filter(a => settingsArn.networkSettings.test(a)),
    errors,
  };
}

// sbShort is the resource ID at the end of an ARN, for display.
export function sbShort(arn) {
  return typeof arn === 'string' && arn ? arn.slice(arn.lastIndexOf('/') + 1) : '-';
}

function check(portal, kind) {
  if (!sbKinds.includes(kind)) throw Error('Unknown settings kind.');
  if (!portalArn.test(portal)) throw Error('Choose a portal.');
}

export async function sbAssociate(request, region, portal, kind, settings, signal) {
  check(portal, kind);
  if (!settingsArn[kind].test(settings)) throw Error('Choose settings to associate.');
  return call(request, region, 'PUT', '/portals/' + portal + '/' + kind + '?' + kind + 'Arn=' + encodeURIComponent(settings), signal);
}

export async function sbDisassociate(request, region, portal, kind, signal) {
  check(portal, kind);
  return call(request, region, 'DELETE', '/portals/' + portal + '/' + kind, signal);
}
