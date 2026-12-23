// Requests and response checks of the AWS Elemental MediaConnect flow panel.
// The panel sends the same rest-json requests an SDK sends and shows only
// what they return. Flows carry no media: a started flow is in ERROR and
// DescribeFlow states the reason in messages.

export const mcPageLimit = 50;
export const mcFlowOperations = ['CreateFlow', 'DescribeFlow', 'ListFlows', 'StartFlow', 'StopFlow', 'DeleteFlow', 'AddFlowOutputs', 'UpdateFlowOutput', 'RemoveFlowOutput'];
export const mcProtocols = ['rtp', 'rtp-fec', 'rist', 'srt-listener', 'srt-caller', 'zixi-push', 'zixi-pull', 'udp'];

const flowARN = /^arn:aws:mediaconnect:[a-z0-9-]+:[0-9]{12}:flow:[^:]+:.+$/;
const childARN = kind => new RegExp('^arn:aws:mediaconnect:[a-z0-9-]+:[0-9]{12}:' + kind + ':[^:]+:.+$');
const sourceARN = childARN('source'), outputARN = childARN('output');
const enc = encodeURIComponent;

function query(values) {
  const pairs = Object.entries(values).filter(([, value]) => value !== undefined && value !== '');
  return pairs.length ? '?' + pairs.map(([key, value]) => enc(key) + '=' + enc(String(value))).join('&') : '';
}

// mcRequest maps one operation to its official method, path and body.
export function mcRequest(operation, region, input = {}) {
  const headers = {'X-Simulator-Service': 'mediaconnect', 'X-Simulator-Region': region};
  const json = body => ({headers: {...headers, 'Content-Type': 'application/json'}, body: JSON.stringify(body)});
  const flow = '/v1/flows/' + enc(input.flowArn || '');
  switch (operation) {
    case 'ListFlows':
      return {path: '/v1/flows' + query({maxResults: input.maxResults, nextToken: input.nextToken}), method: 'GET', headers};
    case 'CreateFlow':
      return {path: '/v1/flows', method: 'POST', ...json({name: input.name, source: input.source})};
    case 'DescribeFlow':
      return {path: flow, method: 'GET', headers};
    case 'StartFlow':
      return {path: '/v1/flows/start/' + enc(input.flowArn), method: 'POST', headers};
    case 'StopFlow':
      return {path: '/v1/flows/stop/' + enc(input.flowArn), method: 'POST', headers};
    case 'DeleteFlow':
      return {path: flow, method: 'DELETE', headers};
    case 'AddFlowOutputs':
      return {path: flow + '/outputs', method: 'POST', ...json({outputs: input.outputs})};
    case 'UpdateFlowOutput':
      return {path: flow + '/outputs/' + enc(input.outputArn), method: 'PUT', ...json({outputStatus: input.outputStatus})};
    case 'RemoveFlowOutput':
      return {path: flow + '/outputs/' + enc(input.outputArn), method: 'DELETE', headers};
  }
  throw Error('Unsupported AWS Elemental MediaConnect operation ' + operation + '.');
}

export async function mcCall(request, region, operation, input, signal) {
  const {path, method, headers, body} = mcRequest(operation, region, input);
  const response = await request(path, {method, headers, body, signal});
  const text = await response.text();
  return text ? JSON.parse(text) : {};
}

// mcAllFlows follows nextToken until the service stops sending one. A list
// still continuing after mcPageLimit pages is reported as truncated.
export async function mcAllFlows(request, region, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < mcPageLimit; page += 1) {
    const output = await mcCall(request, region, 'ListFlows', token ? {nextToken: token} : {}, signal);
    if (!Array.isArray(output?.flows)) throw Error('Invalid AWS Elemental MediaConnect ListFlows response.');
    items.push(...output.flows);
    token = output.nextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function flowRows(items) {
  return items.map(item => {
    if (!flowARN.test(item?.flowArn) || typeof item.name !== 'string' || typeof item.status !== 'string')
      throw Error('Invalid AWS Elemental MediaConnect flow summary.');
    return {arn: item.flowArn, name: item.name, status: item.status, zone: item.availabilityZone || '-'};
  });
}

const port = value => Number.isInteger(value) ? String(value) : '-';

export function flowDetail(output) {
  const f = output?.flow;
  if (!flowARN.test(f?.flowArn) || typeof f.name !== 'string' || typeof f.status !== 'string')
    throw Error('Invalid AWS Elemental MediaConnect flow.');
  const sources = (f.sources || []).map(s => {
    if (!sourceARN.test(s?.sourceArn) || typeof s.name !== 'string') throw Error('Invalid AWS Elemental MediaConnect source.');
    return {arn: s.sourceArn, name: s.name, protocol: s.transport?.protocol || '-', port: port(s.ingestPort), allowed: s.whitelistCidr || '-'};
  });
  const outputs = (f.outputs || []).map(o => {
    if (!outputARN.test(o?.outputArn) || typeof o.name !== 'string') throw Error('Invalid AWS Elemental MediaConnect output.');
    const destination = o.destination ? o.destination + (Number.isInteger(o.port) ? ':' + o.port : '') : port(o.port);
    return {arn: o.outputArn, name: o.name, protocol: o.transport?.protocol || '-', destination, status: o.outputStatus || '-'};
  });
  const m = f.maintenance;
  return {arn: f.flowArn, name: f.name, status: f.status, zone: f.availabilityZone || '-', size: f.flowSize || '-',
    maintenance: m?.maintenanceDay ? m.maintenanceDay + ' ' + (m.maintenanceStartHour || '') : '-', sources, outputs,
    errors: (output.messages?.errors || []).map(String)};
}

// The OutputStatus an update toggles an output to.
export function toggledStatus(status) {
  return status === 'ENABLED' ? 'DISABLED' : 'ENABLED';
}

// mcPort parses an optional port field: empty is omitted, anything else must
// be a whole number from 1 to 65535.
export function mcPort(text) {
  if (text === '') return undefined;
  const value = Number(text);
  if (!/^[0-9]+$/.test(text) || value < 1 || value > 65535) throw Error('A port is a whole number from 1 to 65535.');
  return value;
}

// latestSelection hands out one ticket per load. Starting a load aborts the
// previous one, and only the ticket of the latest load is current, so a late
// answer for an earlier selection is dropped.
export function latestSelection() {
  let latest = null;
  return {
    begin(key) {
      latest?.controller.abort();
      latest = {key, controller: new AbortController()};
      return latest;
    },
    current(ticket) { return ticket === latest && !ticket.controller.signal.aborted; },
    clear() { latest?.controller.abort(); latest = null; },
  };
}
