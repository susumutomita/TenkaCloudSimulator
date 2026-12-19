// Pure helpers of the AWS Cloud WAN panel. The panel sends the same Network
// Manager REST requests an SDK sends and shows only what they return.

export const cwanPageLimit = 50;
export const cwanOperations = ['ListCoreNetworks', 'GetCoreNetwork', 'ListCoreNetworkPolicyVersions', 'ExecuteCoreNetworkChangeSet',
  'ListAttachments', 'AcceptAttachment', 'RejectAttachment', 'GetNetworkRoutes'];

const coreId = /^core-network-[0-9a-f]{17}$/;
const attachmentId = /^attachment-[0-9a-f]{17}$/;
const globalId = /^global-network-[0-9a-f]{17}$/;

export function cwanRequest(method, path, region, query = {}, input) {
  const entries = Object.entries(query).filter(([, value]) => value !== '' && value !== undefined);
  const suffix = entries.length ? '?' + new URLSearchParams(entries).toString() : '';
  const headers = {'X-Simulator-Service': 'networkmanager', 'X-Simulator-Region': region};
  if (input !== undefined) headers['Content-Type'] = 'application/json';
  return {path: path + suffix, options: {method, redirect: 'error', headers, ...(input !== undefined && {body: JSON.stringify(input)})}};
}

// cwanCall sends one request and returns its parsed output; an error response
// is thrown with the service's message.
export async function cwanCall(request, region, method, path, query, input, signal) {
  const built = cwanRequest(method, path, region, query, input);
  const response = await request(built.path, {...built.options, signal});
  const text = await response.text();
  let output = {};
  try { output = (text && JSON.parse(text)) || {}; } catch { output = {}; }
  if (!response.ok) throw Error(output?.Message || output?.message || 'Network Manager returned HTTP ' + response.status + '.');
  return output;
}

// cwanAll follows NextToken until the service stops sending one. A list that
// still has a token after cwanPageLimit pages is reported as truncated.
export async function cwanAll(request, region, path, member, query, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < cwanPageLimit; page += 1) {
    const output = await cwanCall(request, region, 'GET', path, token ? {...query, nextToken: token} : query, undefined, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid Network Manager response: ' + member + ' is missing.');
    items.push(...output[member]);
    token = output.NextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function coreRows(items) {
  return items.map(item => {
    if (!coreId.test(item?.CoreNetworkId) || !globalId.test(item?.GlobalNetworkId)) throw Error('Invalid core network.');
    return {id: item.CoreNetworkId, global: item.GlobalNetworkId, state: item.State || '', description: item.Description || ''};
  });
}

export function versionRows(items) {
  return items.map(item => {
    if (!Number.isSafeInteger(item?.PolicyVersionId)) throw Error('Invalid policy version.');
    return {id: item.PolicyVersionId, alias: item.Alias || '', state: item.ChangeSetState || '', description: item.Description || ''};
  });
}

export function attachmentRows(items, core) {
  return items.map(item => {
    if (!attachmentId.test(item?.AttachmentId) || item.CoreNetworkId !== core) throw Error('Invalid attachment.');
    return {id: item.AttachmentId, type: item.AttachmentType || '', state: item.State || '', edge: item.EdgeLocation || '',
      segment: item.SegmentName || '', resource: item.ResourceArn || ''};
  });
}

// The segment and edge pairs of a GetCoreNetwork output: one per edge
// location each segment runs at.
export function segmentEdges(core) {
  const pairs = [];
  for (const segment of Array.isArray(core?.Segments) ? core.Segments : []) {
    if (typeof segment?.Name !== 'string') continue;
    for (const edge of Array.isArray(segment.EdgeLocations) ? segment.EdgeLocations : []) {
      if (typeof edge === 'string') pairs.push({value: segment.Name + '@' + edge, segment: segment.Name, edge});
    }
  }
  return pairs;
}

export function routeRows(output) {
  if (!Array.isArray(output?.NetworkRoutes)) throw Error('Invalid Network Manager response: NetworkRoutes is missing.');
  return output.NetworkRoutes.map((route, index) => ({key: index, cidr: route.DestinationCidrBlock || '', type: route.Type || '', state: route.State || '',
    destinations: (Array.isArray(route.Destinations) ? route.Destinations : []).map(d => (d.ResourceId || d.CoreNetworkAttachmentId || '') + (d.EdgeLocation ? ' @ ' + d.EdgeLocation : '')).join(', ')}));
}

// The lists of the panel: the path and member each reads, the query naming
// its parent core network (none for core networks) and its rows.
export const cwanLists = {
  cores: {path: () => '/core-networks', member: 'CoreNetworks', query: () => ({}), rows: items => coreRows(items)},
  versions: {path: core => '/core-networks/' + encodeURIComponent(core) + '/core-network-policy-versions', member: 'CoreNetworkPolicyVersions',
    query: () => ({}), rows: items => versionRows(items), parent: true},
  attachments: {path: () => '/attachments', member: 'Attachments', query: core => ({coreNetworkId: core}),
    rows: (items, core) => attachmentRows(items, core), parent: true},
};

// cwanLoadList reads one list and reports under that list's own error
// source: it clears the list's error, reads nothing when the parent core
// network is not chosen, publishes {rows, truncated} on success and the
// message on failure. An aborted read publishes and reports nothing.
export async function cwanLoadList(request, region, source, parent, signal, {report, publish}) {
  const list = cwanLists[source];
  if (!list) throw Error('Unknown list ' + source + '.');
  report(source, '');
  if (list.parent && !parent) return;
  try {
    const found = await cwanAll(request, region, list.path(parent), list.member, list.query(parent), signal);
    if (signal?.aborted) return;
    publish({rows: list.rows(found.items, parent), truncated: found.truncated});
  } catch (cause) {
    if (!signal?.aborted) report(source, cause.message);
  }
}

// cwanKeep keeps the chosen row while it is still listed; otherwise the first.
export const cwanKeep = (rows, chosen) => rows.some(row => row.id === chosen) ? chosen : rows[0]?.id || '';

export const cwanErrorSources = ['cores', 'core', 'versions', 'attachments', 'routes', 'change'];

export function cwanErrorState(errors, source, message) {
  if (!cwanErrorSources.includes(source)) throw Error('Unknown error source ' + source + '.');
  const next = {...errors};
  if (message) next[source] = message;
  else delete next[source];
  return next;
}

export function cwanErrorMessages(errors) {
  const labels = {cores: ['Core networks', 'コアネットワーク'], core: ['Core network', 'コアネットワーク'], versions: ['Policy versions', 'ポリシーバージョン'],
    attachments: ['Attachments', 'アタッチメント'], routes: ['Routes', 'ルート'], change: ['Change', '変更']};
  return cwanErrorSources.filter(source => errors[source]).map(source => ({source, label: labels[source], message: errors[source]}));
}
