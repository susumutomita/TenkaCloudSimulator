// Pure helpers of the Oracle Database@AWS VM cluster panel. The panel sends
// the same JSON 1.0 operations an SDK sends and shows only what they return.

export const odbTarget = 'Odb';
export const odbPageLimit = 50;
export const odbOperations = ['ListCloudVmClusters', 'ListCloudAutonomousVmClusters', 'DeleteCloudVmCluster', 'DeleteCloudAutonomousVmCluster'];

export function odbRequest(operation, region, input = {}) {
  return {path: '/', options: {method: 'POST', redirect: 'error', headers: {
    'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': odbTarget + '.' + operation,
    'X-Simulator-Service': 'odb', 'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// odbCall sends one operation and returns its parsed output. An empty body is
// an empty output; an error response is thrown with the service's message.
export async function odbCall(request, region, operation, input, signal) {
  const {path, options} = odbRequest(operation, region, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// odbAll follows nextToken until the service stops sending one. A list that
// still has a token after odbPageLimit pages is reported as truncated.
export async function odbAll(request, region, operation, member, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < odbPageLimit; page += 1) {
    const output = await odbCall(request, region, operation, token ? {nextToken: token} : {}, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid Oracle Database@AWS ' + operation + ' response.');
    items.push(...output[member]);
    token = output.nextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

function clusterRow(item, idMember) {
  if (typeof item?.[idMember] !== 'string') throw Error('Invalid cluster.');
  return {id: item[idMember], name: item.displayName ?? '', status: item.status || '', reason: item.statusReason || '',
    infrastructure: item.cloudExadataInfrastructureId || '', network: item.odbNetworkId || ''};
}

// The two lists of the panel: the operation that reads each, its output
// member, its identifier member and the operation that deletes one entry.
export const odbLists = {
  vm: {operation: 'ListCloudVmClusters', member: 'cloudVmClusters', id: 'cloudVmClusterId', remove: 'DeleteCloudVmCluster'},
  autonomous: {operation: 'ListCloudAutonomousVmClusters', member: 'cloudAutonomousVmClusters', id: 'cloudAutonomousVmClusterId', remove: 'DeleteCloudAutonomousVmCluster'},
};

export function odbRows(source, items) {
  const list = odbLists[source];
  if (!list) throw Error('Unknown list ' + source + '.');
  return items.map(item => clusterRow(item, list.id));
}

// odbDeleteInput names the cluster to delete by its documented ID member.
export function odbDeleteInput(source, id) {
  const list = odbLists[source];
  if (!list || !id) throw Error('Choose a cluster.');
  return {operation: list.remove, input: {[list.id]: id}};
}

// odbLoadList reads one list in the given Region and reports under that
// list's own error source. An aborted read publishes and reports nothing.
export async function odbLoadList(request, region, source, signal, {report, publish}) {
  const list = odbLists[source];
  if (!list) throw Error('Unknown list ' + source + '.');
  report(source, '');
  try {
    const found = await odbAll(request, region, list.operation, list.member, signal);
    if (signal?.aborted) return;
    publish({region, rows: odbRows(source, found.items), truncated: found.truncated});
  } catch (cause) {
    if (!signal?.aborted) report(source, cause.message);
  }
}

// odbShown shows a list only for the Region it was read in.
export const odbShown = (list, region) => list && list.region === region ? list : null;

export const odbErrorSources = ['vm', 'autonomous', 'change'];

export function odbErrorState(errors, source, message) {
  if (!odbErrorSources.includes(source)) throw Error('Unknown error source ' + source + '.');
  const next = {...errors};
  if (message) next[source] = message;
  else delete next[source];
  return next;
}

export function odbErrorMessages(errors) {
  const labels = {vm: ['Exadata VM clusters', 'Exadata VM クラスター'], autonomous: ['Autonomous VM clusters', 'Autonomous VM クラスター'], change: ['Change', '変更']};
  return odbErrorSources.filter(source => errors[source]).map(source => ({source, label: labels[source], message: errors[source]}));
}
