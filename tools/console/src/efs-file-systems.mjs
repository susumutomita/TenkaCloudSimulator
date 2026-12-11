// Pure helpers for the Amazon EFS panel. The panel calls the same REST API as SDKs and Scalar.

const base = '/2015-02-01';

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Amazon EFS response.');
  return value;
}

/** Error text of a failure: the EFS ErrorCode and Message, or the status. */
export function errorText(status, body) {
  const message = body.Message || body.message || 'HTTP ' + status;
  return body.ErrorCode ? body.ErrorCode + ': ' + message : message;
}

/** The request of one call. Query members without a value are left out. */
export function efsRequest(method, path, region, {query, body} = {}) {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query || {})) if (value !== undefined && value !== '') params.append(key, value);
  const text = params.toString();
  const headers = {'X-Simulator-Service': 'elasticfilesystem', 'X-Simulator-Region': region};
  const options = {method, headers};
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  return {path: base + path + (text ? '?' + text : ''), options};
}

/**
 * Read every page of a list. The first request carries no token; the token a page returns in
 * tokenOut is sent with the next request. Stops after maxPages and reports that more exist.
 */
export async function collectPages(fetchPage, tokenOut, maxPages = 20) {
  const pages = [];
  let token;
  do {
    const page = await fetchPage(token);
    pages.push(page);
    token = page[tokenOut] || undefined;
  } while (token && pages.length < maxPages);
  return {pages, truncated: Boolean(token)};
}

const list = (pages, member) => pages.flatMap(page => Array.isArray(page[member]) ? page[member] : []);

export function fileSystemRows(pages) {
  return list(pages, 'FileSystems').map(fs => ({
    id: fs.FileSystemId, name: fs.Name || '', state: fs.LifeCycleState, performance: fs.PerformanceMode,
    throughput: fs.ThroughputMode + (fs.ThroughputMode === 'provisioned' && fs.ProvisionedThroughputInMibps ? ' (' + fs.ProvisionedThroughputInMibps + ' MiBps)' : ''),
    mountTargets: fs.NumberOfMountTargets ?? 0, encrypted: Boolean(fs.Encrypted), zone: fs.AvailabilityZoneName || ''
  }));
}

export function accessPointRows(pages) {
  return list(pages, 'AccessPoints').map(ap => ({
    id: ap.AccessPointId, name: ap.Name || '', state: ap.LifeCycleState, path: ap.RootDirectory?.Path || '/',
    user: ap.PosixUser ? ap.PosixUser.Uid + ':' + ap.PosixUser.Gid : ''
  }));
}

export function mountTargetRows(pages) {
  return list(pages, 'MountTargets').map(mt => ({
    id: mt.MountTargetId, state: mt.LifeCycleState, subnet: mt.SubnetId, zone: mt.AvailabilityZoneName || '',
    ip: mt.IpAddress || '', vpc: mt.VpcId || ''
  }));
}

/**
 * Load the access points and the mount targets of one file system side by side. Each list reports
 * its own loading state, rows and error through its sink ({loading, rows, error}), so a failure of
 * one list neither stops nor hides the other. isCurrent drops the results of a superseded load.
 */
export function loadDetailLists(call, id, signal, isCurrent, sinks) {
  const one = async (read, sink) => {
    sink.error(null); sink.loading(true);
    try {
      const rows = await read();
      if (isCurrent()) sink.rows(rows);
    } catch (error) {
      if (isCurrent()) sink.error(error.message);
    } finally {
      if (isCurrent()) sink.loading(false);
    }
  };
  return Promise.all([
    one(async () => accessPointRows((await collectPages(token => call('GET', '/access-points', {query: {FileSystemId: id, NextToken: token}}, signal), 'NextToken')).pages), sinks.points),
    one(async () => mountTargetRows((await collectPages(marker => call('GET', '/mount-targets', {query: {FileSystemId: id, Marker: marker}}, signal), 'NextMarker')).pages), sinks.targets)]);
}

export function stateType(state) {
  if (state === 'available') return 'success';
  if (state === 'error') return 'error';
  if (state === 'deleted') return 'stopped';
  return state ? 'in-progress' : 'pending';
}

/** CreateFileSystem input. A Name becomes the Name tag; an empty one is left out. */
export function fileSystemInput(token, name, throughput) {
  const input = {CreationToken: token, ThroughputMode: throughput || 'bursting'};
  if (name) input.Tags = [{Key: 'Name', Value: name}];
  return input;
}

/** CreateAccessPoint input. Uid and Gid are sent together or not at all. */
export function accessPointInput(token, fileSystemId, path, uid, gid) {
  const input = {ClientToken: token, FileSystemId: fileSystemId};
  if (path) input.RootDirectory = {Path: path};
  if (uid !== '' || gid !== '') {
    if (!/^\d+$/.test(uid) || !/^\d+$/.test(gid)) throw Error('POSIX user and group IDs must both be whole numbers.');
    input.PosixUser = {Uid: Number(uid), Gid: Number(gid)};
  }
  return input;
}

/** CreateMountTarget input from a subnet, comma-separated security groups and an optional address. */
export function mountTargetInput(fileSystemId, subnet, groups, address) {
  const input = {FileSystemId: fileSystemId, SubnetId: subnet.trim(),
    SecurityGroups: groups.split(',').map(g => g.trim()).filter(Boolean)};
  if (address.trim()) input.IpAddress = address.trim();
  return input;
}

/** A random creation token, unique enough for one console request. */
export function newToken() {
  return 'console-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
}

/**
 * Tracks the selection a detail load belongs to. begin() starts a load for a key and aborts the
 * previous one; current(load) is true only while that load is the latest for the selected key.
 */
export function latestGuard() {
  let latest = null;
  return {
    begin(key) {
      if (latest) latest.controller.abort();
      latest = {key, controller: new AbortController()};
      return latest;
    },
    current(load) {
      return latest === load && !load.controller.signal.aborted;
    },
    clear() {
      if (latest) latest.controller.abort();
      latest = null;
    },
    key() {
      return latest ? latest.key : null;
    }
  };
}
