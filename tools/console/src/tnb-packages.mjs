// Pure helpers of the Telco Network Builder package and network instance panel.

export const SERVICE = 'tnb';

// The two package kinds, with their SOL paths and member names.
export const KINDS = {
  function: {
    base: '/sol/vnfpkgm/v1/vnf_packages', member: 'functionPackages', content: '/package_content', descriptor: '/vnfd',
    onboarding: 'onboardingState', operational: 'operationalState', usage: 'usageState', name: 'vnfProductName', descriptorId: 'vnfdId',
  },
  network: {
    base: '/sol/nsd/v1/ns_descriptors', member: 'networkPackages', content: '/nsd_content', descriptor: '/nsd',
    onboarding: 'nsdOnboardingState', operational: 'nsdOperationalState', usage: 'nsdUsageState', name: 'nsdName', descriptorId: 'nsdId',
  },
};

export const INSTANCES = '/sol/nslcm/v1/ns_instances';

// Success bodies may be empty (Delete answers 204).
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

export function errorText(status, body) {
  return body?.message || 'HTTP ' + status;
}

// The console's shared request function throws Error("<status>: <message>")
// for a refused call; failureAnswer turns that back into a status and body.
export function failureAnswer(error) {
  const match = /^(\d{3}): ([\s\S]*)$/.exec(error?.message || '');
  if (!match) throw error;
  return {status: Number(match[1]), ok: false, body: {message: match[2]}};
}

export function listPath(base, token) {
  return base + (token ? '?nextpage_opaque_marker=' + encodeURIComponent(token) : '');
}

export function itemPath(base, id, suffix = '') {
  return base + '/' + encodeURIComponent(id) + suffix;
}

// collectPages follows nextToken until the last page; fetchPage(token)
// resolves to one List body. A repeated token stops with an error.
export async function collectPages(fetchPage, member) {
  const items = [];
  const seen = new Set();
  let token;
  for (;;) {
    const body = await fetchPage(token);
    items.push(...(body[member] || []));
    token = body.nextToken;
    if (!token) return items;
    if (seen.has(token)) throw Error('The service repeated a page token.');
    seen.add(token);
  }
}

// packageRow is the table row of one package summary of the given kind.
export function packageRow(kind, item) {
  const k = KINDS[kind];
  return {
    id: item.id, kind, name: item[k.name] || '', descriptorId: item[k.descriptorId] || '',
    onboarding: item[k.onboarding], operational: item[k.operational], usage: item[k.usage],
  };
}

export const canUpload = row => !!row && row.onboarding === 'CREATED';
export const canReadDescriptor = row => !!row && row.onboarding === 'ONBOARDED';
export const canEnable = row => !!row && row.onboarding === 'ONBOARDED' && row.operational === 'DISABLED';
export const canDisable = row => !!row && row.operational === 'ENABLED';
export const canDeletePackage = row => !!row && row.operational === 'DISABLED' && row.usage === 'NOT_IN_USE';
export const canCreateInstance = row => !!row && row.kind === 'network' && row.onboarding === 'ONBOARDED' && row.operational === 'ENABLED';
export const canDeleteInstance = instance => !!instance && instance.nsState === 'NOT_INSTANTIATED';

// updateBody is the UpdateSol*Package body that sets the operational state.
export function updateBody(kind, state) {
  return {[KINDS[kind].operational]: state};
}

// Descriptor view for one selected package. An answer for a package that is
// no longer selected is ignored, so another package's text is never shown.
export function selectPackage(kind, id) {
  return {kind: id ? kind : '', id: id || '', descriptor: null, descriptorError: null};
}

export function descriptorResult(state, kind, id, status, text) {
  if (state.kind !== kind || state.id !== id) return state;
  if (status < 200 || status > 299) return {...state, descriptor: null, descriptorError: text || 'HTTP ' + status};
  return {...state, descriptor: text, descriptorError: null};
}

// regionSession keeps one list load per panel. Beginning a load aborts the
// previous one, and only the latest load may update the panel.
export function regionSession() {
  let current = null;
  return {
    begin(region) {
      current?.controller.abort();
      current = {region, controller: new AbortController()};
      return current;
    },
    isCurrent(session) {
      return current === session && !session.controller.signal.aborted;
    },
    end() {
      current?.controller.abort();
      current = null;
    },
  };
}

// listAll reads every page of the two package lists and the instance list.
export async function listAll(request, region, signal) {
  const headers = {'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region};
  const read = (base, member) => collectPages(async token => {
    let response;
    try {
      response = await request(listPath(base, token), {method: 'GET', signal, headers});
    } catch (error) {
      if (error?.name === 'AbortError') throw error;
      const answer = failureAnswer(error);
      throw Error(errorText(answer.status, answer.body));
    }
    return parseBody(await response.text());
  }, member);
  const functions = await read(KINDS.function.base, KINDS.function.member);
  const networks = await read(KINDS.network.base, KINDS.network.member);
  const instances = await read(INSTANCES, 'networkInstances');
  return {
    packages: [...functions.map(item => packageRow('function', item)), ...networks.map(item => packageRow('network', item))],
    instances,
  };
}
