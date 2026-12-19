// Native Amazon Quick Sight calls for the console panel: data sources,
// datasets with their SPICE ingestions, dashboards with their versions and
// permissions. Every list follows NextToken until the API stops returning one.
export const quickSightOperations = ['ListDataSources', 'ListDataSets', 'ListIngestions', 'CreateIngestion', 'ListDashboards',
  'ListDashboardVersions', 'DescribeDashboardPermissions', 'UpdateDashboardPublishedVersion'];
const maxPages = 200;
const identifier = /^[\w-]{1,512}$/;

// Whether the selected service is the one this panel drives.
export function quickSightPanel(service) {
  return service?.model === 'quicksight' && quickSightOperations.every(operation => service.operations?.includes(operation));
}

// An empty body is a valid answer (HTTP 200 without content or 204). A body
// that is not a JSON object is marked so the caller reports the status.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.Message || body.message)) || 'HTTP ' + status;
}

export function validId(value) {
  return identifier.test(String(value ?? ''));
}

// A dataset ID follows the unconstrained ResourceId shape; the simulator
// refuses only a slash, a control character and more than 96 characters.
export function validDataSetId(value) {
  const text = String(value ?? '');
  return text.length > 0 && [...text].length <= 96 && !text.includes('/') && !/\p{Cc}/u.test(text);
}

// One REST JSON call under /accounts/<account>.
export async function qsCall(request, region, account, method, path, body, signal) {
  const init = {method, signal, redirect: 'error', headers: {'X-Simulator-Service': 'quicksight', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers['Content-Type'] = 'application/json';
  }
  const response = await request('/accounts/' + encodeURIComponent(account) + path, init);
  const output = readBody(await response.text());
  if (!response.ok || output.unreadable) throw Error(errorMessage(response.status, output));
  return output;
}

// Follows NextToken: the first page has no token and each returned token
// fetches the next page.
export async function qsPages(request, region, account, path, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const query = token ? (path.includes('?') ? '&' : '?') + 'next-token=' + encodeURIComponent(token) : '';
    const output = await qsCall(request, region, account, 'GET', path + query, undefined, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected response for ' + path + '.');
    items.push(...output[member]);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error(path + ' did not finish within ' + maxPages + ' pages.');
}

export function ingestionsPath(dataSetId) {
  return '/data-sets/' + encodeURIComponent(dataSetId) + '/ingestions';
}

// The rows a finished ingestion reports, or its error.
export function ingestionResult(ingestion) {
  if (ingestion?.ErrorInfo) return ingestion.ErrorInfo.Type + ': ' + (ingestion.ErrorInfo.Message ?? '');
  const rows = ingestion?.RowInfo;
  return rows ? rows.RowsIngested + ' ingested, ' + rows.RowsDropped + ' dropped' : '-';
}

// A new manual refresh of a dataset.
export async function refreshDataSet(request, region, account, dataSetId, signal, id = 'console-' + Date.now()) {
  if (!validDataSetId(dataSetId)) throw Error('Invalid dataset ID.');
  return qsCall(request, region, account, 'PUT', ingestionsPath(dataSetId) + '/' + encodeURIComponent(id), {IngestionType: 'FULL_REFRESH'}, signal);
}

export async function dashboardDetail(request, region, account, dashboardId, signal) {
  if (!validId(dashboardId)) throw Error('Invalid dashboard ID.');
  const base = '/dashboards/' + encodeURIComponent(dashboardId);
  const versions = await qsPages(request, region, account, base + '/versions', 'DashboardVersionSummaryList', signal);
  const permissions = (await qsCall(request, region, account, 'GET', base + '/permissions', undefined, signal)).Permissions;
  if (!Array.isArray(permissions)) throw Error('Unexpected permissions response.');
  return {versions, permissions};
}

export async function publishVersion(request, region, account, dashboardId, version, signal) {
  if (!validId(dashboardId) || !Number.isInteger(version) || version < 1) throw Error('Invalid dashboard version.');
  return qsCall(request, region, account, 'PUT', '/dashboards/' + encodeURIComponent(dashboardId) + '/versions/' + version, undefined, signal);
}

// Loads the detail of one selected item. A new selection aborts the previous
// load and a result is applied only while its key is still selected, so one
// item's detail never shows under another.
export function selectionLoader(load, apply) {
  let current = null;
  let controller = null;
  return {
    get key() { return current; },
    async select(key) {
      controller?.abort();
      current = key;
      controller = key === null ? null : new AbortController();
      apply(key, null, null);
      if (key === null) return;
      const mine = controller;
      try {
        const value = await load(key, mine.signal);
        if (current === key && controller === mine) apply(key, value, null);
      } catch (error) {
        if (current === key && controller === mine && !mine.signal.aborted) apply(key, null, error);
      }
    },
    stop() { controller?.abort(); current = null; controller = null; },
  };
}

// Loads each list on its own, so a list the caller may not read shows its own
// error and the other lists still load.
export async function loadSections(loaders) {
  const names = Object.keys(loaders);
  const settled = await Promise.allSettled(names.map(name => loaders[name]()));
  return Object.fromEntries(names.map((name, i) => [name, settled[i].status === 'fulfilled'
    ? {items: settled[i].value, error: null} : {items: null, error: settled[i].reason?.message ?? String(settled[i].reason)}]));
}
