// Pure helpers for the Amazon MemoryDB clusters and ACLs panel. The panel
// sends the same JSON 1.1 operations an SDK sends and shows what they return.
// A cluster has an endpoint while its local port is open.

export const memDBPanelOperations = ['DescribeClusters', 'DescribeACLs', 'DeleteCluster'];

export function memDBRequest(region, operation, input = {}) {
  if (!memDBPanelOperations.includes(operation)) throw Error('Unknown Amazon MemoryDB panel operation.');
  return {path: '/', options: {method: 'POST', redirect: 'error', headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': 'AmazonMemoryDB.' + operation, 'X-Simulator-Service': 'memorydb', 'X-Simulator-Region': region},
  body: JSON.stringify(input)}};
}

/** Parse a response body; an empty body is an empty object, never an error. */
export function memDBParse(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Amazon MemoryDB response.');
  return value;
}

/** Send one operation; a failure throws the service's message with its error code. */
export async function memDBCall(request, region, operation, input, signal) {
  const {path, options} = memDBRequest(region, operation, input);
  const response = await request(path, {...options, signal});
  const body = memDBParse(await response.text());
  if (!response.ok) {
    const code = String(body.__type || '').split('#').pop();
    throw Error((code ? code + ': ' : '') + (body.message || body.Message || 'HTTP ' + response.status));
  }
  return body;
}

/**
 * Read every page of a Describe operation. The first request carries no
 * NextToken; each later request carries the token the previous page returned.
 * A token that repeats would loop forever and is refused.
 */
export async function memDBListAll(request, region, operation, member, signal) {
  const items = [], seen = new Set();
  let token = '';
  do {
    const page = await memDBCall(request, region, operation, token ? {NextToken: token} : {}, signal);
    if (!Array.isArray(page[member])) throw Error('Invalid Amazon MemoryDB ' + operation + ' response.');
    items.push(...page[member]);
    token = typeof page.NextToken === 'string' ? page.NextToken : '';
    if (token && seen.has(token)) throw Error('Amazon MemoryDB returned the same NextToken twice.');
    seen.add(token);
  } while (token);
  return items;
}

export function memDBClusterRows(clusters) {
  return clusters.map(c => ({
    name: String(c?.Name || ''), status: String(c?.Status || ''),
    engine: [c?.Engine, c?.EngineVersion].filter(Boolean).join(' '), nodeType: String(c?.NodeType || ''),
    shards: Number.isInteger(c?.NumberOfShards) ? c.NumberOfShards : '', acl: String(c?.ACLName || ''), tls: c?.TLSEnabled === true,
    endpoint: c?.ClusterEndpoint ? c.ClusterEndpoint.Address + ':' + c.ClusterEndpoint.Port : '',
  }));
}

export function memDBACLRows(acls) {
  const list = value => Array.isArray(value) ? value.filter(v => typeof v === 'string').join(', ') : '';
  return acls.map(a => ({name: String(a?.Name || ''), status: String(a?.Status || ''), users: list(a?.UserNames), clusters: list(a?.Clusters)}));
}

export function memDBStatusType(status) {
  if (status === 'available' || status === 'active') return 'success';
  if (status === 'deleting') return 'stopped';
  return status ? 'in-progress' : 'pending';
}

/** DeleteCluster is accepted in every state the simulator reports. */
export function memDBCanDelete(row) {
  return Boolean(row?.name) && row.status !== 'deleting';
}

/**
 * A loader that keeps only the newest request of one section: starting a load
 * aborts the one in flight, and a result or failure of an older load is
 * dropped even when it arrives last.
 */
export function memDBLatestLoader() {
  let current = null;
  return {
    async run(load, apply, fail) {
      current?.abort();
      const controller = new AbortController();
      current = controller;
      try {
        const value = await load(controller.signal);
        if (current === controller) apply(value);
      } catch (error) {
        if (current === controller) fail(error);
      }
    },
    abort() {current?.abort(); current = null;},
  };
}
