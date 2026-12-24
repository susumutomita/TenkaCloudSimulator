import {parseXML} from './catalog-query.mjs';

// Pure helpers and the per-section loader of the Amazon DocumentDB and Neptune
// lifecycle panel. The panel sends the same RDS Query requests as the boto3
// docdb and neptune clients and reads the real XML; it shows the
// clock-evaluated status the API reports.

export const API_VERSION = '2014-10-31';
// MaxRecords 20 is inside the documented range (20 to 100) of all three Describe operations.
export const PAGE_SIZE = 20;

export const sections = [
  {id: 'clusters', action: 'DescribeDBClusters', list: 'DBClusters', item: 'DBCluster', name: 'DBClusterIdentifier', status: 'Status',
    columns: ['Engine', 'EngineVersion', 'Endpoint'], members: true},
  {id: 'instances', action: 'DescribeDBInstances', list: 'DBInstances', item: 'DBInstance', name: 'DBInstanceIdentifier', status: 'DBInstanceStatus',
    columns: ['Engine', 'DBClusterIdentifier', 'DBInstanceClass']},
  {id: 'snapshots', action: 'DescribeDBClusterSnapshots', list: 'DBClusterSnapshots', item: 'DBClusterSnapshot', name: 'DBClusterSnapshotIdentifier', status: 'Status',
    columns: ['Engine', 'DBClusterIdentifier', 'SnapshotType', 'SnapshotCreateTime']},
];

// The cluster actions the panel offers; the generic RDS tabs create, modify and delete.
export const actions = ['StopDBCluster', 'StartDBCluster', 'CreateDBClusterSnapshot'];

// The engines whose clusters follow this lifecycle.
export const engines = ['docdb', 'neptune'];

export const panelOperations = [...sections.map(section => section.action), ...actions];

const headers = region => ({'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8', 'X-Simulator-Service': 'rds', 'X-Simulator-Region': region});

export function describeForm(section, marker) {
  const form = new URLSearchParams({Action: section.action, Version: API_VERSION, MaxRecords: String(PAGE_SIZE)});
  if (marker) form.append('Marker', marker);
  return form.toString();
}

const child = (node, name) => node?.children.find(item => item.name === name);
const text = (node, name) => child(node, name)?.text ?? '';

/** Rows and the next Marker of one Describe response. A response without the list is refused, not shown as empty. */
export function parsePage(section, body) {
  const root = parseXML(body);
  const result = child(root, section.action + 'Result');
  const list = child(result, section.list);
  if (root.name !== section.action + 'Response' || !result || !list) throw Error('Unexpected ' + section.action + ' response.');
  const rows = list.children.filter(node => node.name === section.item).map(node => {
    const row = {name: text(node, section.name), status: text(node, section.status)};
    for (const column of section.columns) row[column] = text(node, column);
    if (row.Endpoint) row.Endpoint += ':' + text(node, 'Port');
    if (section.members) row.members = (child(node, 'DBClusterMembers')?.children || []).filter(m => m.name === 'DBClusterMember').map(m => text(m, 'DBInstanceIdentifier'));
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

/** Only available is settled; stopped is a settled stop; everything else is in progress. */
export function statusType(status) {
  if (status === 'available') return 'success';
  if (status === 'stopped') return 'stopped';
  return status ? 'in-progress' : 'pending';
}

/** The documented snapshot identifier rule of CreateDBClusterSnapshot. */
export function validSnapshotName(value) {
  const name = String(value || '');
  return /^[A-Za-z][A-Za-z0-9-]{0,62}$/.test(name) && !name.endsWith('-') && !name.includes('--');
}

/** Which actions a cluster of these engines accepts in this status, as the API decides them. */
export function allowedActions(row) {
  if (!row || !engines.includes(row.Engine)) return [];
  if (row.status === 'available') return ['StopDBCluster', 'CreateDBClusterSnapshot'];
  if (row.status === 'stopped') return ['StartDBCluster'];
  return [];
}

export function actionForm(action, cluster, snapshot) {
  const form = new URLSearchParams({Action: action, Version: API_VERSION, DBClusterIdentifier: cluster});
  if (action === 'CreateDBClusterSnapshot') form.append('DBClusterSnapshotIdentifier', snapshot);
  return form.toString();
}

/**
 * Run one cluster action for the cluster named at the click. The answer must
 * be the action's own response; a 204 or any other body without it is an error.
 */
export async function runAction(request, region, action, cluster, snapshot) {
  const response = await request('/', {method: 'POST', body: actionForm(action, cluster, snapshot), headers: headers(region)});
  const body = await response.text();
  if (!response.ok) throw Error(errorText(response.status, body));
  let root;
  try { root = parseXML(body); } catch { throw Error('Unexpected ' + action + ' response.'); }
  if (root.name !== action + 'Response' || !child(root, action + 'Result')) throw Error('Unexpected ' + action + ' response.');
  return cluster;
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
      const response = await request('/', {method: 'POST', signal: controller.signal, body: describeForm(section, markers[page]), headers: headers(region)});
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
      set({rows: [], error: error.message, loading: false, page, hasNext: false});
    }
  }
  return {
    state: () => state,
    refresh: () => { markers = ['']; return load(0); },
    reload: () => load(state.page),
    next: () => load(state.page + 1),
    previous: () => load(state.page - 1),
    stop: () => { sequence++; if (controller) controller.abort(); },
  };
}
