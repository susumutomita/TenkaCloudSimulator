const route = '#/ssm-appconfig';
const descriptorPath = '/_simulator/v1/catalog/aws';
const regions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const appID = /^[a-z0-9]{4,7}$/;
const model = 'appconfig';
const pageSize = 20;
const invalid = () => new Error('Invalid AppConfig response.');
const unavailable = () => new Error('Native AppConfig applications are not available in this local session.');
const object = value => !!value && typeof value === 'object' && !Array.isArray(value);
const single = (list, key, name) => {
  const matches = Array.isArray(list) ? list.filter(value => value?.[key] === name) : [];
  return matches.length === 1 ? matches[0] : null;
};

export function appConfigApplicationsHref(region) {
  return regions.has(region) ? route + '?region=' + region : null;
}

// undefined is an unrelated route, null is a malformed AppConfig bookmark.
// Do not interpret an unknown or duplicated Region as the default Region.
export function appConfigApplicationsRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  const index = hash.indexOf('?');
  const path = index === -1 ? hash : hash.slice(0, index);
  if (path !== route) return path.startsWith(route + '/') ? null : undefined;
  const region = new URLSearchParams(index === -1 ? '' : hash.slice(index + 1)).get('region');
  return appConfigApplicationsHref(region) === hash ? {region} : null;
}

function numericLoopback(origin) {
  try {
    const url = new URL(origin);
    return url.origin === origin && (url.protocol === 'http:' || url.protocol === 'https:') &&
      (url.hostname === '127.0.0.1' || url.hostname === '[::1]');
  } catch {
    return false;
  }
}

// Discovery is not an IAM grant. The existing cookie authenticator and
// selected-identity request function still authorize each native operation.
export function appConfigApplicationsAvailable(capabilities, authenticationRequired, region, principal, origin = globalThis.location?.origin) {
  const catalog = capabilities?.services?.catalog;
  const entry = single(catalog?.services, 'model', model);
  return authenticationRequired === true && numericLoopback(origin) &&
    capabilities?.identitySelection === true && (capabilities.principal === '' || capabilities.principal === 'simulator-admin') &&
    principal === 'simulator-admin' && capabilities.consoleScope == null && regions.has(region) &&
    Array.isArray(capabilities.regions) && capabilities.regions.includes(region) &&
    catalog?.descriptors === descriptorPath && entry?.serviceId === 'AppConfig' && entry.protocol === 'rest-json' &&
    Number.isSafeInteger(entry.operations) && entry.operations >= 4;
}

const wire = Object.freeze({
  applications: {name: 'ListApplications', kind: 'application', uri: '/applications'},
  environments: {name: 'ListEnvironments', kind: 'environment', uri: '/applications/{ApplicationId}/environments', parent: true},
  profiles: {name: 'ListConfigurationProfiles', kind: 'configurationProfile', uri: '/applications/{ApplicationId}/configurationprofiles', parent: true},
});
const get = {name: 'GetApplication', uri: '/applications/{ApplicationId}'};

function member(op, name, place, wireName, type) {
  const value = single(op?.members, 'name', name);
  return value?.location === place && value.locationName === wireName && value.type === type ? value : null;
}

function matchesGET(op, contract) {
  return op?.name === contract.name && op.method === 'GET' && op.uri === contract.uri &&
    !op.wrapper && !op.valueItems && !op.fixed;
}

export function appConfigNativeDescriptor(payload) {
  const service = single(payload?.services, 'model', model);
  if (service?.serviceId !== 'AppConfig' || service.protocol !== 'rest-json' ||
      service.apiVersion !== '2019-10-09' || service.signingName !== model || service.iamPrefix !== model ||
      (service.global !== undefined && service.global !== false) ||
      !Array.isArray(service.operations) ||
      ![get, ...Object.values(wire)].every(({name}) => service.operations.filter(op => op === name).length === 1)) return false;
  const application = single(service.resources, 'kind', 'application');
  const read = application?.operations?.read;
  if (!matchesGET(read, get) || read.lookup !== 'ApplicationId' || read.lookupKey !== 'id' || read.parent ||
      member(read, 'ApplicationId', 'uri', 'ApplicationId', 'string')?.required !== true) return false;
  return Object.values(wire).every(contract => {
    const resource = single(service.resources, 'kind', contract.kind);
    const op = resource?.operations?.list;
    const size = member(op, 'MaxResults', 'querystring', 'max_results', 'integer');
    return resource?.idWire === 'Id' && resource.nameWire === 'Name' &&
      matchesGET(op, contract) && op.items === 'Items' && op.itemId === 'Id' && op.itemName === 'Name' &&
      op.inputToken === 'NextToken' && op.outputToken === 'NextToken' && !op.lookup &&
      member(op, 'NextToken', 'querystring', 'next_token', 'string') && size?.min === 1 && size.max === 50 &&
      (contract.parent ? resource.parent === 'application' && op.parent === 'ApplicationId' &&
        member(op, 'ApplicationId', 'uri', 'ApplicationId', 'string')?.required === true : !resource.parent && !op.parent);
  });
}

function string(value, min, max) {
  if (typeof value !== 'string' || value.length < min || value.length > max * 2) return false;
  return [...value].length <= max;
}

function row(value, kind, parent) {
  if (!object(value) || typeof value.Id !== 'string' || !appID.test(value.Id) ||
      !string(value.Name, 1, kind === 'profiles' ? 128 : 64) ||
      (parent !== undefined && value.ApplicationId !== parent) ||
      (value.Description !== undefined && !string(value.Description, 0, 1024))) throw invalid();
  const result = {id: value.Id, name: value.Name, description: value.Description ?? ''};
  if (kind === 'environments') {
    if (value.State !== 'READY_FOR_DEPLOYMENT') throw invalid();
    result.state = value.State;
  }
  if (kind === 'profiles') {
    if (!string(value.LocationUri, 1, 2048) ||
        (value.Type !== undefined && !['AWS.Freeform', 'AWS.AppConfig.FeatureFlags'].includes(value.Type))) throw invalid();
    result.location = value.LocationUri;
    result.type = value.Type ?? '';
  }
  return Object.freeze(result);
}

// Native application names may contain only whitespace. Keep the saved
// value unchanged; the Applications link and title still need a visible name.
export function appConfigApplicationLabel({name, id}) {
  return name.trim() ? {text: name, identity: name + ' (' + id + ')'} : {text: id, identity: '(' + id + ')'};
}

function validToken(value) {
  return typeof value === 'string' && value.length > 0 && value.length <= 2048;
}

function page(value, kind, parent, sent) {
  const next = value.NextToken;
  if (!Array.isArray(value.Items) || value.Items.length > pageSize ||
      (next !== undefined && (!validToken(next) || next === sent || !value.Items.length))) throw invalid();
  const items = value.Items.map(item => row(item, kind, parent));
  if (new Set(items.map(item => item.id)).size !== items.length) throw invalid();
  return {items, next: next ?? ''};
}

export function appendAppConfigPage(previous, current) {
  const seen = previous?.seen ?? [];
  const items = [...(previous?.items ?? []), ...current.items];
  if (new Set(items.map(item => item.id)).size !== items.length ||
      (current.next && seen.includes(current.next))) throw new Error('AppConfig inventory changed. Refresh the list.');
  return {...current, items, seen: current.next ? [...seen, current.next] : seen};
}

export function appConfigReadSequence() {
  let pending;
  function cancel() {
    pending?.abort();
    pending = undefined;
  }
  return {cancel, begin() {
    cancel();
    const owner = new AbortController();
    pending = owner;
    return {signal: owner.signal, active: () => owner === pending && !owner.signal.aborted};
  }};
}

// The four GETs are deliberately fixed native operations, never a dynamic
// renderer for arbitrary advertised paths. See AWS AppConfig API 2019-10-09.
export function appConfigApplicationsClient({request, capabilities, authenticationRequired, region, principal, origin}) {
  if (!appConfigApplicationsAvailable(capabilities, authenticationRequired, region, principal, origin)) return null;
  let checked = false;
  const listed = new WeakSet(), opened = new WeakSet();

  async function read(path, headers, signal) {
    signal.throwIfAborted();
    const response = await request(path, {method: 'GET', credentials: 'same-origin', redirect: 'error', headers, signal});
    signal.throwIfAborted();
    if (!response.ok) throw new Error(`${response.status}: AppConfig request refused.`);
    if (response.headers.get('content-type')?.split(';')[0].trim() !== 'application/json') throw invalid();
    const value = await response.json();
    signal.throwIfAborted();
    if (!object(value)) throw invalid();
    return value;
  }

  async function ready(signal) {
    signal.throwIfAborted();
    if (!checked) {
      if (!appConfigNativeDescriptor(await read(descriptorPath, {}, signal))) throw unavailable();
      signal.throwIfAborted();
      checked = true;
    }
  }

  function native(path, signal) {
    return read(path, {'X-Simulator-Service': model, 'X-Simulator-Region': region}, signal);
  }

  async function list(kind, parent, token, signal) {
    if (token !== '' && !validToken(token)) throw invalid();
    const query = new URLSearchParams({max_results: String(pageSize)});
    if (token) query.set('next_token', token);
    const path = parent === undefined ? wire[kind].uri : wire[kind].uri.replace('{ApplicationId}', parent);
    return page(await native(path + '?' + query, signal), kind, parent, token);
  }

  return {
    async applications(token, signal) {
      await ready(signal);
      const result = await list('applications', undefined, token, signal);
      result.items.forEach(item => listed.add(item));
      return result;
    },
    async open(listedApplication, signal) {
      if (!listed.has(listedApplication)) throw invalid();
      const id = listedApplication.id;
      const application = row(await native(get.uri.replace('{ApplicationId}', id), signal), 'applications');
      if (application.id !== id) throw invalid();
      const [environments, profiles] = await Promise.all([
        list('environments', id, '', signal), list('profiles', id, '', signal),
      ]);
      opened.add(application);
      return {application, environments, profiles};
    },
    childPage(application, kind, token, signal) {
      if (!opened.has(application) || !['environments', 'profiles'].includes(kind) || !validToken(token)) throw invalid();
      return list(kind, application.id, token, signal);
    },
  };
}
