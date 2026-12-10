// Pure helpers of the AWS Global Accelerator listener panel. The panel sends
// the same JSON 1.1 operations an SDK sends and shows only what they return.

export const gaTarget = 'GlobalAccelerator_V20180706';
// AWS serves every Global Accelerator API operation from US West (Oregon) only.
export const gaRegion = 'us-west-2';
export const gaPageLimit = 50;
export const gaOperations = ['ListAccelerators', 'ListListeners', 'CreateListener', 'DeleteListener',
  'ListEndpointGroups', 'CreateEndpointGroup', 'DeleteEndpointGroup'];

export function gaRequest(operation, region, input = {}) {
  return {path: '/', options: {method: 'POST', redirect: 'error', headers: {
    'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': gaTarget + '.' + operation,
    'X-Simulator-Service': 'globalaccelerator', 'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// gaCall sends one operation and returns its parsed output. An empty body
// (DeleteListener and DeleteEndpointGroup) is an empty output; an error
// response is thrown with the service's message.
export async function gaCall(request, region, operation, input, signal) {
  const {path, options} = gaRequest(operation, region, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// gaAll follows NextToken until the service stops sending one. A list that
// still has a token after gaPageLimit pages is reported as truncated.
export async function gaAll(request, region, operation, member, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < gaPageLimit; page += 1) {
    const output = await gaCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS Global Accelerator ' + operation + ' response.');
    items.push(...output[member]);
    token = output.NextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// gaPortRanges parses "80, 443, 8000-8010" into PortRanges. A malformed entry
// is refused instead of being dropped; the service checks overlaps.
export function gaPortRanges(text) {
  const parts = String(text || '').split(/[\s,]+/).filter(Boolean);
  if (parts.length === 0 || parts.length > 10) throw Error('Enter 1 to 10 ports or port ranges.');
  return parts.map(part => {
    const match = /^(\d{1,5})(?:-(\d{1,5}))?$/.exec(part);
    const from = Number(match?.[1]), to = Number(match?.[2] ?? match?.[1]);
    if (!match || from < 1 || to > 65535 || from > to) throw Error('Not a port or port range: ' + part);
    return {FromPort: from, ToPort: to};
  });
}

// gaEndpointIds parses endpoint IDs separated by commas or white space.
export function gaEndpointIds(text) {
  const ids = String(text || '').split(/[\s,]+/).filter(Boolean);
  if (ids.length > 10) throw Error('An endpoint group holds at most 10 endpoints.');
  if (new Set(ids).size !== ids.length) throw Error('An endpoint is listed twice.');
  return ids.map(id => ({EndpointId: id}));
}

export function acceleratorRows(items) {
  return items.map(item => {
    if (typeof item?.AcceleratorArn !== 'string') throw Error('Invalid accelerator.');
    return {arn: item.AcceleratorArn, name: item.Name || '', status: item.Status || '', enabled: item.Enabled === true};
  });
}

export function listenerRows(items) {
  return items.map(item => {
    if (typeof item?.ListenerArn !== 'string' || !Array.isArray(item.PortRanges)) throw Error('Invalid listener.');
    return {arn: item.ListenerArn, protocol: item.Protocol || '', affinity: item.ClientAffinity || '',
      ports: item.PortRanges.map(r => r.FromPort === r.ToPort ? String(r.FromPort) : r.FromPort + '-' + r.ToPort).join(', ')};
  });
}

export function groupRows(items) {
  return items.map(item => {
    if (typeof item?.EndpointGroupArn !== 'string' || !Array.isArray(item.EndpointDescriptions)) throw Error('Invalid endpoint group.');
    return {arn: item.EndpointGroupArn, region: item.EndpointGroupRegion || '', dial: item.TrafficDialPercentage,
      health: (item.HealthCheckProtocol || '') + ':' + (item.HealthCheckPort ?? ''),
      endpoints: item.EndpointDescriptions.map(e => ({id: e.EndpointId, weight: e.Weight, state: e.HealthState || ''}))};
  });
}

// The three lists of the panel: the operation that reads each, its output
// member, the input naming its parent (none for accelerators) and its rows.
export const gaLists = {
  accelerators: {operation: 'ListAccelerators', member: 'Accelerators', input: () => ({}), rows: items => acceleratorRows(items)},
  listeners: {operation: 'ListListeners', member: 'Listeners', input: parent => ({AcceleratorArn: parent}), rows: items => listenerRows(items), parent: true},
  groups: {operation: 'ListEndpointGroups', member: 'EndpointGroups', input: parent => ({ListenerArn: parent}), rows: items => groupRows(items), parent: true},
};

// gaLoadList reads one list in us-west-2 and reports under that list's own
// error source: it clears the list's error, reads nothing when the list's
// parent is not chosen, publishes {rows, truncated} on success and the
// message on failure. An aborted read publishes and reports nothing.
export async function gaLoadList(request, source, parent, signal, {report, publish}) {
  const list = gaLists[source];
  if (!list) throw Error('Unknown list ' + source + '.');
  report(source, '');
  if (list.parent && !parent) return;
  try {
    const found = await gaAll(request, gaRegion, list.operation, list.member, list.input(parent), signal);
    if (signal?.aborted) return;
    publish({rows: list.rows(found.items), truncated: found.truncated});
  } catch (cause) {
    if (!signal?.aborted) report(source, cause.message);
  }
}

// gaKeep keeps the chosen ARN while it is still listed; otherwise the first.
export const gaKeep = (rows, chosen) => rows.some(row => row.arn === chosen) ? chosen : rows[0]?.arn || '';

// Each list and the write actions keep their own error, so a failure of one
// list is shown with its name and cleared only when that list loads again.
export const gaErrorSources = ['accelerators', 'listeners', 'groups', 'change'];

export function gaErrorState(errors, source, message) {
  if (!gaErrorSources.includes(source)) throw Error('Unknown error source ' + source + '.');
  const next = {...errors};
  if (message) next[source] = message;
  else delete next[source];
  return next;
}

export function gaErrorMessages(errors) {
  const labels = {accelerators: ['Accelerators', 'アクセラレーター'], listeners: ['Listeners', 'リスナー'],
    groups: ['Endpoint groups', 'エンドポイントグループ'], change: ['Change', '変更']};
  return gaErrorSources.filter(source => errors[source]).map(source => ({source, label: labels[source], message: errors[source]}));
}
