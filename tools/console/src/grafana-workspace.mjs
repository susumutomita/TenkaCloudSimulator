// Requests and view state of the Amazon Managed Grafana workspace panel.
import {labelText} from './amp-workspace.mjs';

export const grafanaWorkspaceOperations = ['ListPermissions', 'UpdatePermissions', 'DescribeWorkspaceConfiguration', 'UpdateWorkspaceConfiguration', 'ListVersions'];
export const grafanaRoles = ['ADMIN', 'EDITOR', 'VIEWER'];
export const grafanaUserTypes = ['SSO_USER', 'SSO_GROUP'];
export const grafanaPageSize = 20;

const workspaceId = /^g-[0-9a-f]{10}$/;
// The pattern the API reference gives for User.id.
const userId = /^([0-9a-fA-F]{10}-|)[A-Fa-f0-9]{8}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{12}$/;

// The panel is shown for a workspace only when every operation it calls is bound.
export function grafanaWorkspace(service, resource, detail) {
  if (service?.model !== 'grafana' || resource?.kind !== 'workspace' || !workspaceId.test(detail?.id ?? '')) return null;
  if (!grafanaWorkspaceOperations.every(operation => service.operations?.includes(operation))) return null;
  return {id: detail.id};
}

export function userProblem(id) {
  return userId.test(String(id ?? '').trim()) ? '' : 'pattern';
}

async function send(request, region, method, path, input, signal) {
  const init = {method, signal, redirect: 'error', headers: {'X-Simulator-Service': 'grafana', 'X-Simulator-Region': region}};
  if (input) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(input);
  }
  const response = await request(path, init);
  const text = await response.text();
  // A success may carry no body (HTTP 202 or 204 with an empty body).
  let output = {};
  if (text) {
    try { output = JSON.parse(text); } catch { throw Error('Amazon Managed Grafana returned an unreadable response.'); }
  }
  if (!response.ok) throw Error(typeof output?.message === 'string' && output.message ? output.message : 'Amazon Managed Grafana returned HTTP ' + response.status + '.');
  return output ?? {};
}

function workspacePath(id, suffix) {
  if (!workspaceId.test(id)) throw Error('Invalid workspace ID.');
  return '/workspaces/' + id + suffix;
}

// Reads the two documented options out of a stored configuration string.
export function parseConfiguration(text) {
  let document;
  try { document = JSON.parse(text); } catch { throw Error('Invalid workspace configuration.'); }
  if (!document || typeof document !== 'object' || Array.isArray(document)) throw Error('Invalid workspace configuration.');
  return {pluginAdminEnabled: document.plugins?.pluginAdminEnabled === true, unifiedAlertingEnabled: document.unifiedAlerting?.enabled === true};
}

export function configurationText(pluginAdminEnabled, unifiedAlertingEnabled) {
  return JSON.stringify({plugins: {pluginAdminEnabled: !!pluginAdminEnabled}, unifiedAlerting: {enabled: !!unifiedAlertingEnabled}});
}

export async function readConfiguration(request, region, id, signal) {
  const output = await send(request, region, 'GET', workspacePath(id, '/configuration'), null, signal);
  if (typeof output.configuration !== 'string' || typeof output.grafanaVersion !== 'string' || !output.grafanaVersion) throw Error('Invalid workspace configuration.');
  return {text: output.configuration, grafanaVersion: output.grafanaVersion, ...parseConfiguration(output.configuration)};
}

// Every version the workspace can be upgraded to, following nextToken.
export async function listUpgrades(request, region, id, signal) {
  if (!workspaceId.test(id)) throw Error('Invalid workspace ID.');
  const versions = [], tokens = new Set();
  let token;
  do {
    const path = '/versions?workspace-id=' + id + (token ? '&nextToken=' + encodeURIComponent(token) : '');
    const page = await send(request, region, 'GET', path, null, signal);
    if (!Array.isArray(page.grafanaVersions) || !page.grafanaVersions.every(version => typeof version === 'string' && version)) throw Error('Invalid Grafana version list.');
    versions.push(...page.grafanaVersions);
    token = page.nextToken;
    if (token !== undefined && (typeof token !== 'string' || !token || !page.grafanaVersions.length || tokens.has(token))) throw Error('Invalid Grafana version continuation token.');
    tokens.add(token);
  } while (token);
  return versions;
}

// Sends the configuration (answered with an empty body) and reads back what is stored.
export async function saveConfiguration(request, region, id, text, version, signal) {
  const input = {configuration: text};
  if (version) input.grafanaVersion = version;
  await send(request, region, 'PUT', workspacePath(id, '/configuration'), input, signal);
  return readConfiguration(request, region, id, signal);
}

export async function listPermissionPage(request, region, id, token, signal) {
  const path = workspacePath(id, '/permissions') + '?maxResults=' + grafanaPageSize + (token ? '&nextToken=' + encodeURIComponent(token) : '');
  const page = await send(request, region, 'GET', path, null, signal);
  if (!Array.isArray(page.permissions) || !page.permissions.every(entry => grafanaRoles.includes(entry?.role) &&
      grafanaUserTypes.includes(entry.user?.type) && typeof entry.user.id === 'string' && entry.user.id)) throw Error('Invalid workspace permission list.');
  if (page.nextToken !== undefined && (typeof page.nextToken !== 'string' || !page.nextToken || !page.permissions.length)) throw Error('Invalid workspace permission continuation token.');
  return {permissions: page.permissions.map(entry => ({role: entry.role, type: entry.user.type, id: entry.user.id, key: entry.user.type + ' ' + entry.user.id})), nextToken: page.nextToken};
}

// Adds or revokes one role. An instruction error arrives with HTTP 200 and is thrown.
export async function updatePermission(request, region, id, action, role, type, user, signal) {
  if (!['ADD', 'REVOKE'].includes(action) || !grafanaRoles.includes(role) || !grafanaUserTypes.includes(type)) throw Error('Unknown workspace permission instruction.');
  const output = await send(request, region, 'PATCH', workspacePath(id, '/permissions'), {updateInstructionBatch: [{action, role, users: [{id: String(user).trim(), type}]}]}, signal);
  if (!Array.isArray(output.errors)) throw Error('Invalid workspace permission response.');
  if (output.errors.length) throw Error(typeof output.errors[0]?.message === 'string' && output.errors[0].message ? output.errors[0].message : 'The permission update was refused.');
}

// Time ranges of the metrics panel in minutes, each with a step in seconds
// that stays below the 300 points the simulator evaluates for one panel.
export const grafanaPanelRanges = [{minutes: 15, step: 15}, {minutes: 60, step: 30}, {minutes: 360, step: 120}, {minutes: 1440, step: 300}];

// Reads one panel of the simulator's own local path, which is not the Grafana
// HTTP API. A line has the finite values only; latest keeps the text of the
// newest value, so NaN and infinities stay visible beside the chart.
export async function readPanel(request, region, id, {user, prometheus, query, range}, now, signal) {
  if (!workspaceId.test(id)) throw Error('Invalid workspace ID.');
  const end = Math.floor(now / 1000), start = end - range.minutes * 60;
  const input = new URLSearchParams({workspaceId: id, userId: user.trim(), prometheusWorkspaceId: prometheus.trim(), query, start, end, step: range.step});
  const output = await send(request, region, 'GET', '/_grafana/panel?' + input, null, signal);
  if (!Array.isArray(output.series)) throw Error('Invalid panel response.');
  const series = output.series.map(({labels, points}) => {
    const [seconds, latest] = points.at(-1);
    return {title: labelText(labels), latest, at: new Date(seconds * 1000).toISOString(),
      data: points.map(([x, y]) => ({x: new Date(x * 1000), y: Number(y)})).filter(point => Number.isFinite(point.y))};
  });
  return {series, role: output.role, domain: [new Date(start * 1000), new Date(end * 1000)]};
}

// What an empty chart says. No series does not mean no samples: a filter such
// as up == 0 drops every one of them while all targets are healthy.
export function emptyPanelText(series, t) {
  return series.length
    ? t('The query has values in this time range, but all are NaN or infinite and cannot be drawn', 'この時間範囲に値はありますが、すべて NaN または無限大のため描画できません')
    : t('The query returned no series in this time range', 'この時間範囲でクエリが返した系列はありません');
}

// Runs one task at a time: starting another aborts the previous one, and a
// result that arrives after a newer start or a cancel is reported as stale.
export function createSequencer() {
  let current = null;
  return {
    async run(task) {
      current?.abort();
      const controller = new AbortController();
      current = controller;
      try {
        const value = await task(controller.signal);
        return controller === current ? {value} : {stale: true};
      } catch (error) {
        return controller === current ? {error} : {stale: true};
      }
    },
    cancel() { current?.abort(); current = null; },
  };
}

// Paged permission list of one workspace. The first page has no token and
// each returned nextToken is stored at the index of the page it opens.
export function createPermissionView(request, region, id, notify) {
  const sequencer = createSequencer();
  const state = {page: 0, items: [], loading: false, error: '', hasNext: false};
  let tokens = [undefined];
  async function load(page) {
    state.loading = true; state.error = ''; notify({...state});
    const result = await sequencer.run(signal => listPermissionPage(request, region, id, tokens[page], signal));
    if (result.stale) return;
    state.loading = false;
    if (result.error) {
      state.error = result.error.message;
    } else {
      tokens = tokens.slice(0, page + 1);
      if (result.value.nextToken) tokens[page + 1] = result.value.nextToken;
      state.page = page; state.items = result.value.permissions; state.hasNext = !!result.value.nextToken;
    }
    notify({...state});
  }
  return {
    load: () => load(0),
    refresh: () => load(state.page),
    next: () => state.hasNext ? load(state.page + 1) : Promise.resolve(),
    previous: () => state.page > 0 ? load(state.page - 1) : Promise.resolve(),
    dispose: () => sequencer.cancel(),
  };
}
