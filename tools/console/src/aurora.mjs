// Amazon Aurora through the RDS API (Query protocol, XML) and the RDS Data
// API (rest-json). The panel lists Aurora DB clusters with DescribeDBClusters,
// lists the snapshots of the selected cluster, takes a snapshot, and runs one
// statement of the simulator's local SQL subset with ExecuteStatement.
import {parseXml} from './cloudsearch-domain.mjs';

export const auroraDataOperations = ['ExecuteStatement'];
export const auroraEngines = ['aurora-mysql', 'aurora-postgresql'];
const maxPages = 200;

export function auroraPanel(service) {
  return service?.model === 'rds-data' && auroraDataOperations.every(operation => service.operations?.includes(operation));
}

const child = (node, name) => node?.children.find(item => item.name === name);
const text = (node, ...path) => path.reduce((current, name) => child(current, name), node)?.text.trim();
const kids = (node, name) => (node?.children ?? []).filter(item => item.name === name);

export function queryFailure(status, source) {
  try {
    const root = parseXml(source);
    const message = text(root, 'Error', 'Message');
    if (message) return text(root, 'Error', 'Code') + ': ' + message;
  } catch { /* fall through to the status */ }
  return 'HTTP ' + status;
}

export function readJSON(source) {
  if (!source || !source.trim()) return {};
  try {
    const body = JSON.parse(source);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export async function rdsQuery(request, region, action, params, signal) {
  const form = new URLSearchParams({Action: action, Version: '2014-10-31'});
  for (const [key, value] of Object.entries(params ?? {})) form.append(key, value);
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: form.toString(),
    headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8', 'X-Simulator-Service': 'rds', 'X-Simulator-Region': region}});
  const body = await response.text();
  if (!response.ok) throw Error(queryFailure(response.status, body));
  return child(parseXml(body), action + 'Result');
}

export function clusterRow(node) {
  return {
    id: text(node, 'DBClusterIdentifier'), arn: text(node, 'DBClusterArn'), engine: text(node, 'Engine'),
    version: text(node, 'EngineVersion') ?? '', status: text(node, 'Status'), dataApi: text(node, 'HttpEndpointEnabled') === 'true',
    database: text(node, 'DatabaseName') ?? '', user: text(node, 'MasterUsername') ?? '',
    members: kids(child(node, 'DBClusterMembers'), 'DBClusterMember').map(member => ({
      id: text(member, 'DBInstanceIdentifier'), writer: text(member, 'IsClusterWriter') === 'true'})),
  };
}

export function snapshotRow(node) {
  return {id: text(node, 'DBClusterSnapshotIdentifier'), status: text(node, 'Status'), created: text(node, 'SnapshotCreateTime') ?? '',
    progress: Number(text(node, 'PercentProgress') ?? 0), engine: text(node, 'Engine')};
}

// Pages through a Describe operation, following every Marker it returns.
async function describeAll(request, region, action, params, list, item, signal) {
  const items = [];
  let marker;
  for (let page = 0; page < maxPages; page++) {
    const result = await rdsQuery(request, region, action, marker ? {...params, Marker: marker} : params, signal);
    items.push(...kids(child(result, list), item));
    marker = text(result, 'Marker');
    if (!marker) return items;
  }
  throw Error(action + ' did not finish within ' + maxPages + ' pages.');
}

export async function auroraClusters(request, region, signal) {
  const nodes = await describeAll(request, region, 'DescribeDBClusters', {}, 'DBClusters', 'DBCluster', signal);
  return nodes.map(clusterRow).filter(row => auroraEngines.includes(row.engine));
}

export async function clusterSnapshots(request, region, cluster, signal) {
  const nodes = await describeAll(request, region, 'DescribeDBClusterSnapshots', {DBClusterIdentifier: cluster}, 'DBClusterSnapshots', 'DBClusterSnapshot', signal);
  return nodes.map(snapshotRow);
}

export async function executeStatement(request, region, input, signal) {
  const response = await request('/Execute', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input),
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'rds-data', 'X-Simulator-Region': region}});
  const body = readJSON(await response.text());
  if (!response.ok || body.unreadable) {
    const code = response.headers?.get?.('x-amzn-errortype')?.split(':')[0] || body.__type || '';
    throw Error((code ? code + ': ' : '') + ((!body.unreadable && body.message) || 'HTTP ' + response.status));
  }
  return body;
}

// fieldValue renders one Data API Field.
export function fieldValue(field) {
  if (!field || field.isNull) return 'NULL';
  for (const key of ['longValue', 'stringValue', 'booleanValue', 'doubleValue']) if (key in field) return String(field[key]);
  return '';
}

// resultTable turns an ExecuteStatement answer into columns and rows.
export function resultTable(output) {
  const records = Array.isArray(output?.records) ? output.records : null;
  if (!records) return {columns: [], rows: [], updated: Number(output?.numberOfRecordsUpdated ?? 0)};
  const width = records[0]?.length ?? output.columnMetadata?.length ?? 0;
  const columns = Array.from({length: width}, (_, i) => output.columnMetadata?.[i]?.label ?? 'column ' + (i + 1));
  return {columns, rows: records.map(record => record.map(fieldValue)), updated: Number(output.numberOfRecordsUpdated ?? 0)};
}

export const validSnapshotName = name => /^[A-Za-z][A-Za-z0-9-]{0,62}$/.test(name) && !name.endsWith('-') && !name.includes('--');
export const validSecretArn = arn => /^arn:aws:secretsmanager:[a-z0-9-]+:\d{12}:secret:.+$/.test(arn) && arn.length <= 100;

// The panel state. The cluster list, the snapshots of the selected cluster,
// a snapshot request and a statement each keep their own error. Changing the
// selection aborts the snapshot load of the previous cluster, drops answers
// for it, and clears its snapshots and statement result. A statement and a
// snapshot are sent with the cluster that was selected when they started and
// their answers are shown only while that cluster is still selected.
export class AuroraView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {clusters: null, listError: null, selected: null, snapshots: null, snapshotError: null,
      snapshotting: false, snapshotMessage: null, snapshotRequestError: null, running: false, result: null, sqlError: null};
    this.list = null;
    this.snapshots = null;
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    this.list?.abort();
    this.snapshots?.abort();
  }

  cluster() { return this.state.clusters?.find(row => row.id === this.state.selected) ?? null; }

  async load() {
    this.list?.abort();
    const controller = new AbortController();
    this.list = controller;
    this.set({clusters: null, listError: null});
    try {
      const clusters = await auroraClusters(this.request, this.region, controller.signal);
      if (this.list === controller) this.set({clusters});
    } catch (error) {
      if (this.list === controller) this.set({clusters: [], listError: error.message});
    }
  }

  select(id) {
    this.set({selected: id, snapshotMessage: null, snapshotRequestError: null, result: null, sqlError: null});
    return this.loadSnapshots(id);
  }

  // Reloads the snapshot list of a cluster without touching other sections.
  async loadSnapshots(id) {
    this.snapshots?.abort();
    const controller = new AbortController();
    this.snapshots = controller;
    this.set({snapshots: null, snapshotError: null});
    try {
      const snapshots = await clusterSnapshots(this.request, this.region, id, controller.signal);
      if (this.snapshots === controller && this.state.selected === id) this.set({snapshots});
    } catch (error) {
      if (this.snapshots === controller && this.state.selected === id) this.set({snapshots: [], snapshotError: error.message});
    }
  }

  async snapshot(name) {
    const id = this.state.selected;
    if (!id || !validSnapshotName(name)) return;
    this.set({snapshotting: true, snapshotMessage: null, snapshotRequestError: null});
    try {
      const result = await rdsQuery(this.request, this.region, 'CreateDBClusterSnapshot', {DBClusterSnapshotIdentifier: name, DBClusterIdentifier: id});
      if (this.disposed || this.state.selected !== id) return;
      this.set({snapshotMessage: text(result, 'DBClusterSnapshot', 'DBClusterSnapshotIdentifier')});
      await this.loadSnapshots(id);
    } catch (error) {
      if (this.state.selected === id) this.set({snapshotRequestError: error.message});
    } finally {
      this.set({snapshotting: false});
    }
  }

  async run(secretArn, sql) {
    const cluster = this.cluster();
    if (!cluster) return;
    this.set({running: true, result: null, sqlError: null});
    try {
      const output = await executeStatement(this.request, this.region, {resourceArn: cluster.arn, secretArn, sql, includeResultMetadata: true});
      if (!this.disposed && this.state.selected === cluster.id) this.set({result: resultTable(output)});
    } catch (error) {
      if (this.state.selected === cluster.id) this.set({sqlError: error.message});
    } finally {
      this.set({running: false});
    }
  }
}
