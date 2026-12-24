import {parseXML} from './catalog-query.mjs';

// Pure helpers and the per-section loader of the Amazon ElastiCache lifecycle
// panel. The panel sends the same Query requests as SDKs and reads the real
// XML; it shows the clock-evaluated status the API reports and changes nothing.

export const API_VERSION = '2015-02-02';
// MaxRecords 20 is inside the documented range of all three Describe operations.
export const PAGE_SIZE = 20;

export const sections = [
  {id: 'clusters', action: 'DescribeCacheClusters', list: 'CacheClusters', item: 'CacheCluster', name: 'CacheClusterId', status: 'CacheClusterStatus', input: {ShowCacheNodeInfo: 'true'},
    columns: ['Engine', 'CacheNodeType', 'NumCacheNodes', 'Endpoint']},
  {id: 'groups', action: 'DescribeReplicationGroups', list: 'ReplicationGroups', item: 'ReplicationGroup', name: 'ReplicationGroupId', status: 'Status',
    columns: ['Engine', 'CacheNodeType', 'Description', 'Endpoint']},
  {id: 'snapshots', action: 'DescribeSnapshots', list: 'Snapshots', item: 'Snapshot', name: 'SnapshotName', status: 'SnapshotStatus',
    columns: ['CacheClusterId', 'ReplicationGroupId', 'Engine']},
];

export const panelOperations = sections.map(section => section.action);

export function describeForm(section, marker) {
  const form = new URLSearchParams({Action: section.action, Version: API_VERSION, MaxRecords: String(PAGE_SIZE), ...section.input});
  if (marker) form.append('Marker', marker);
  return form.toString();
}

const child = (node, name) => node?.children.find(item => item.name === name);
const text = (node, name) => child(node, name)?.text ?? '';

/** The address and port of the first endpoint inside a description, or empty while none is open. */
export function endpointOf(node) {
  if (/^(Primary|Configuration)?Endpoint$/.test(node.name)) return text(node, 'Address') + ':' + text(node, 'Port');
  for (const item of node.children) {
    const found = endpointOf(item);
    if (found) return found;
  }
  return '';
}

/** Rows and the next Marker of one Describe response. A response without the list is refused, not shown as empty. */
export function parsePage(section, body) {
  const root = parseXML(body);
  const result = child(root, section.action + 'Result');
  const list = child(result, section.list);
  if (root.name !== section.action + 'Response' || !result || !list) throw Error('Unexpected ' + section.action + ' response.');
  const rows = list.children.filter(node => node.name === section.item).map(node => {
    const row = {name: text(node, section.name), status: text(node, section.status)};
    for (const column of section.columns) row[column] = column === 'Endpoint' ? endpointOf(node) : text(node, column);
    return row;
  });
  return {rows, marker: text(result, 'Marker')};
}

/** The service's error code and message, or the HTTP status when the body is not an error document. */
export function errorText(status, body) {
  try {
    const error = child(parseXML(body), 'Error');
    const code = text(error, 'Code'), message = text(error, 'Message');
    if (code || message) return [code, message].filter(Boolean).join(': ');
  } catch { /* not XML: fall through to the status */ }
  return 'HTTP ' + status;
}

/** Only available is settled; every other reported status is a transition in progress. */
export function statusType(status) {
  if (status === 'available') return 'success';
  return status ? 'in-progress' : 'pending';
}

/**
 * One section's loader. Each section owns its rows, error and paging, so a
 * failure or a success elsewhere never replaces them. Starting a load aborts
 * the previous one, and a response that arrives after a newer load started is
 * dropped. The first page is tokenless; each returned Marker is kept at the
 * next page's index.
 */
export function createSectionLoader(request, region, section, publish) {
  let state = {rows: [], error: '', loading: false, page: 0, hasNext: false};
  let markers = [''];
  let sequence = 0;
  let controller = null;
  const set = change => { state = {...state, ...change}; publish(state); };
  async function load(page) {
    if (page < 0 || page >= markers.length) return;
    if (controller) controller.abort();
    controller = new AbortController();
    const mine = ++sequence;
    set({loading: true});
    try {
      const response = await request('/', {method: 'POST', signal: controller.signal, body: describeForm(section, markers[page]),
        headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8', 'X-Simulator-Service': 'elasticache', 'X-Simulator-Region': region}});
      const body = await response.text();
      if (mine !== sequence) return;
      if (!response.ok) throw Error(errorText(response.status, body));
      const parsed = parsePage(section, body);
      markers = markers.slice(0, page + 1);
      if (parsed.marker) markers[page + 1] = parsed.marker;
      set({rows: parsed.rows, error: '', loading: false, page, hasNext: Boolean(parsed.marker)});
    } catch (error) {
      if (mine !== sequence) return;
      // The rows of the failed page are not known: show none rather than another page's.
      // The failed page becomes the current one, so Previous returns to the page before it.
      set({rows: [], error: error.message, loading: false, page, hasNext: false});
    }
  }
  return {
    state: () => state,
    refresh: () => { markers = ['']; return load(0); },
    next: () => load(state.page + 1),
    previous: () => load(state.page - 1),
    stop: () => { sequence++; if (controller) controller.abort(); },
  };
}
