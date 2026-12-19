// Native Amazon VPC Lattice calls for the associations and the auth policy of
// one service network or service. The catalog descriptors leave these
// operations out, so this panel calls them itself. A view is bound to one
// resource for its whole life: closing it aborts its requests, and nothing
// that answers later changes what is shown.
export const latticeOperations = ['ListServiceNetworkServiceAssociations', 'ListServiceNetworkVpcAssociations', 'GetAuthPolicy'];

const ids = {serviceNetwork: /^sn-[0-9a-z]{17}$/, service: /^svc-[0-9a-z]{17}$/};
const paths = {service: '/servicenetworkserviceassociations', vpc: '/servicenetworkvpcassociations'};
const associationIDs = {service: /^snsa-[0-9a-z]{17}$/, vpc: /^snva-[0-9a-z]{17}$/};
// A service network holds at most 500 associations of a kind and a page 100.
const maxPages = 20;

// The service network or service of a detail row, or null when the row is not
// one of the selected Region that this panel can address.
export function latticeTarget(service, resource, detail, region) {
  if (service?.model !== 'vpc-lattice' || !ids[resource?.kind] || !latticeOperations.every(operation => service.operations?.includes(operation))) return null;
  const {id, arn} = detail ?? {};
  if (typeof id !== 'string' || !ids[resource.kind].test(id) || typeof arn !== 'string') return null;
  const parts = arn.split(':');
  const path = resource.kind === 'service' ? 'service/' : 'servicenetwork/';
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'vpc-lattice' || parts[3] !== region || parts[5] !== path + id) return null;
  return {kind: resource.kind, id, arn};
}

// One call. A 204 or any other empty answer is null; an error carries the
// modeled code so that a missing auth policy can be told from a failure.
async function call(request, region, method, path, body, signal) {
  const headers = {'X-Simulator-Service': 'vpc-lattice', 'X-Simulator-Region': region};
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  const response = await request(path, {method, signal, redirect: 'error', headers, body: body === undefined ? undefined : JSON.stringify(body)});
  const text = response.status === 204 ? '' : await response.text();
  let parsed = null;
  if (text) {
    try { parsed = JSON.parse(text); } catch { parsed = undefined; }
  }
  if (response.ok === false) {
    const error = Error(typeof parsed?.message === 'string' && parsed.message ? parsed.message : 'VPC Lattice returned HTTP ' + response.status + '.');
    error.code = response.headers?.get?.('X-Amzn-ErrorType') ?? '';
    error.resourceType = parsed?.resourceType;
    throw error;
  }
  if (parsed === undefined) throw Error('VPC Lattice returned a response that is not JSON.');
  return parsed;
}

// One row of an association list, checked against the resource it was asked for.
export function associationRow(kind, item, target) {
  if (!associationIDs[kind].test(item?.id) || typeof item.status !== 'string') throw Error('Invalid VPC Lattice association.');
  const own = target.kind === 'service' ? item.serviceId : item.serviceNetworkId;
  if (own !== target.id) throw Error('Invalid VPC Lattice association.');
  const row = {id: item.id, status: item.status, network: item.serviceNetworkId, networkName: typeof item.serviceNetworkName === 'string' ? item.serviceNetworkName : '',
    created: typeof item.createdAt === 'string' ? item.createdAt : ''};
  if (kind === 'vpc') {
    if (typeof item.vpcId !== 'string') throw Error('Invalid VPC Lattice association.');
    return {...row, other: item.vpcId, name: ''};
  }
  if (typeof item.serviceId !== 'string' || typeof item.serviceNetworkId !== 'string') throw Error('Invalid VPC Lattice association.');
  return {...row, other: item.serviceId, name: typeof item.serviceName === 'string' ? item.serviceName : '',
    domain: typeof item.dnsEntry?.domainName === 'string' ? item.dnsEntry.domainName : ''};
}

// Reads every page of one association list, following each token once.
export async function listAssociations(request, region, kind, target, signal) {
  const filter = target.kind === 'service' ? 'serviceIdentifier' : 'serviceNetworkIdentifier';
  const rows = [], tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('VPC Lattice returned more pages than a service network can hold.');
    const query = new URLSearchParams({[filter]: target.id});
    if (token) query.set('nextToken', token);
    const output = await call(request, region, 'GET', paths[kind] + '?' + query.toString(), undefined, signal);
    if (!Array.isArray(output?.items)) throw Error('Invalid VPC Lattice association list.');
    for (const item of output.items) rows.push(associationRow(kind, item, target));
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.items.length) throw Error('Invalid VPC Lattice page token.');
    tokens.add(token);
  }
}

// The auth policy of the resource, or null when it has none.
export async function readPolicy(request, region, target, signal) {
  try {
    const output = await call(request, region, 'GET', '/authpolicy/' + encodeURIComponent(target.id), undefined, signal);
    if (typeof output?.policy !== 'string' || (output.state !== 'Active' && output.state !== 'Inactive')) throw Error('Invalid VPC Lattice auth policy.');
    return {policy: output.policy, state: output.state, updated: typeof output.lastUpdatedAt === 'string' ? output.lastUpdatedAt : ''};
  } catch (error) {
    if (error.code === 'ResourceNotFoundException' && error.resourceType === 'authpolicy') return null;
    throw error;
  }
}

const section = () => ({rows: [], loading: true, error: ''});

// The state of the panel for one resource. Every section keeps its own error;
// a write reports in its own slot and then reloads only what it changed.
export function latticeView({request, region, target, notify}) {
  const controller = new AbortController();
  const {signal} = controller;
  const lists = target.kind === 'service' ? ['service'] : ['service', 'vpc'];
  const state = {target, service: section(), vpc: section(), policy: {value: null, loading: true, error: ''}, write: {busy: false, error: '', done: ''}};
  const change = update => {
    if (signal.aborted) return false;
    update();
    notify({...state, service: {...state.service}, vpc: {...state.vpc}, policy: {...state.policy}, write: {...state.write}});
    return true;
  };
  // Each section counts its reads. A write reloads what it changed while the
  // first read may still be on its way; only the newest read of a section is
  // shown, so a slow earlier answer cannot replace a newer list or policy.
  const reads = {service: 0, vpc: 0, policy: 0};
  const loadList = async kind => {
    const read = ++reads[kind];
    if (!change(() => { state[kind].loading = true; state[kind].error = ''; })) return;
    try {
      const rows = await listAssociations(request, region, kind, target, signal);
      if (read === reads[kind]) change(() => { state[kind] = {rows, loading: false, error: ''}; });
    } catch (error) {
      if (read === reads[kind]) change(() => { state[kind] = {rows: [], loading: false, error: error.message}; });
    }
  };
  const loadPolicy = async () => {
    const read = ++reads.policy;
    if (!change(() => { state.policy.loading = true; state.policy.error = ''; })) return;
    try {
      const value = await readPolicy(request, region, target, signal);
      if (read === reads.policy) change(() => { state.policy = {value, loading: false, error: ''}; });
    } catch (error) {
      if (read === reads.policy) change(() => { state.policy = {value: null, loading: false, error: error.message}; });
    }
  };
  // One write at a time. The identifiers come from the view's own target.
  const write = async (done, method, path, body, reload) => {
    if (state.write.busy || signal.aborted) return false;
    change(() => { state.write = {busy: true, error: '', done: ''}; });
    try {
      await call(request, region, method, path, body, signal);
    } catch (error) {
      change(() => { state.write = {busy: false, error: error.message, done: ''}; });
      return false;
    }
    change(() => { state.write = {busy: false, error: '', done}; });
    await reload();
    return true;
  };
  return {
    state,
    load: () => Promise.all([...lists.map(loadList), loadPolicy()]),
    reload: kind => kind === 'policy' ? loadPolicy() : loadList(kind),
    associate: (kind, other) => write('associated', 'POST', paths[kind],
      {serviceNetworkIdentifier: target.id, [kind === 'vpc' ? 'vpcIdentifier' : 'serviceIdentifier']: other}, () => loadList(kind)),
    disassociate: (kind, id) => write('disassociated', 'DELETE', paths[kind] + '/' + encodeURIComponent(id), undefined, () => loadList(kind)),
    savePolicy: policy => write('saved', 'PUT', '/authpolicy/' + encodeURIComponent(target.id), {policy}, loadPolicy),
    deletePolicy: () => write('deleted', 'DELETE', '/authpolicy/' + encodeURIComponent(target.id), undefined, loadPolicy),
    close: () => controller.abort(),
  };
}
