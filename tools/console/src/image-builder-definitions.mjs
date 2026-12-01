const route = '#/imagebuilder';
const descriptorPath = '/_simulator/v1/catalog/aws';
const regions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const admin = 'simulator-admin';
const model = 'imagebuilder';
const modelDigest = '338e1d5df23b731bf5de5c694e8ccdefcc6cdc571be94174755f5dd30a9041e0';
const pageSize = 25, inventoryLimit = 100;
const invalid = () => new Error('Invalid Image Builder response for the selected Region.');
const unavailable = () => new Error('Native Image Builder definitions are not available in this local session.');
const stale = () => new Error('The Image Builder selection is no longer current.');
const record = value => !!value && typeof value === 'object' && !Array.isArray(value);
const string = value => typeof value === 'string';
// AmiNameString in the pinned Image Builder model. Syntax is checked only;
// the buildDate placeholder is metadata, not an expression for this console.
const validAmiName = value => string(value) && value.length <= 127 && /^[-_A-Za-z0-9{][-_A-Za-z0-9\s:{}.]+[-_A-Za-z0-9}]$/.test(value);
const status = value => ['ENABLED', 'DISABLED'].includes(value);
const resourceType = value => ['AMI_IMAGE', 'CONTAINER_IMAGE'].includes(value);
const kinds = new Map([
  ['distribution', {kind:'distributionConfiguration', list:'ListDistributionConfigurations', get:'GetDistributionConfiguration',
    items:'distributionConfigurationSummaryList', wrapper:'distributionConfiguration', query:'distributionConfigurationArn', arn:'distribution-configuration'}],
  ['policy', {kind:'lifecyclePolicy', list:'ListLifecyclePolicies', get:'GetLifecyclePolicy',
    items:'lifecyclePolicySummaryList', wrapper:'lifecyclePolicy', query:'lifecyclePolicyArn', arn:'lifecycle-policy'}],
]);

export function imageBuilderDefinitionsHref(region) {
  return regions.has(region) ? route + '?region=' + region : null;
}
// undefined: unrelated (including the generic catalog); null: malformed.
export function imageBuilderDefinitionsRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  const index = hash.indexOf('?');
  const path = index === -1 ? hash : hash.slice(0, index);
  if (path !== route) return path.startsWith(route + '/') ? null : undefined;
  const region = new URLSearchParams(index === -1 ? '' : hash.slice(index + 1)).get('region');
  return imageBuilderDefinitionsHref(region) === hash ? {region} : null;
}

function numericLoopback(origin) {
  try {
    const url = new URL(origin);
    return url.origin === origin && (url.protocol === 'http:' || url.protocol === 'https:') &&
      (url.hostname === '127.0.0.1' || url.hostname === '[::1]');
  } catch { return false; }
}
function single(list, key, value) {
  const matches = Array.isArray(list) ? list.filter(item => item?.[key] === value) : [];
  return matches.length === 1 ? matches[0] : null;
}

// This presentation gate never grants a permission or overrides the existing
// selected principal that signs in to the local Simulator.
export function imageBuilderDefinitionsAvailable(capabilities, authenticationRequired, region, principal, origin = globalThis.location?.origin) {
  const catalog = capabilities?.services?.catalog;
  const entry = single(catalog?.services, 'model', model);
  return authenticationRequired === true && numericLoopback(origin) &&
    capabilities?.identitySelection === true && (capabilities.principal === '' || capabilities.principal === admin) &&
    principal === admin && capabilities.consoleScope == null && regions.has(region) &&
    Array.isArray(capabilities.regions) && capabilities.regions.includes(region) &&
    catalog?.descriptors === descriptorPath && entry?.serviceId === model && entry.protocol === 'rest-json' &&
    Number.isSafeInteger(entry.operations) && entry.operations >= 4;
}

function operation(op, name, method) {
  return op?.name === name && op.method === method && op.uri === '/' + name && !op.parent && !op.fixed;
}
function bodyMember(op, name, type) {
  const value = single(op.members, 'name', name);
  return value?.type === type && !value.required && !value.location && !value.locationName ? value : null;
}
export function imageBuilderNativeDescriptor(payload) {
  const service = single(payload?.services, 'model', model);
  if (service?.serviceId !== model || service.protocol !== 'rest-json' || service.jsonVersion !== '1.1' ||
      service.apiVersion !== '2019-12-02' || service.signingName !== model || service.iamPrefix !== model ||
      (service.global !== undefined && service.global !== false) || !string(service.account) || !/^\d{12}$/.test(service.account) ||
      service.source?.package !== 'botocore' || service.source.version !== '1.41.6' || service.source.sha256 !== modelDigest ||
      !Array.isArray(service.operations)) return null;
  for (const scope of kinds.values()) {
    if (![scope.list, scope.get].every(name => service.operations.filter(op => op === name).length === 1)) return null;
    const resource = single(service.resources, 'kind', scope.kind);
    const list = resource?.operations?.list, get = resource?.operations?.read;
    if (resource?.limit !== inventoryLimit || resource.parent || resource.nameWire !== 'name' || resource.arnWire !== 'arn' ||
        !operation(list, scope.list, 'POST') || list.items !== scope.items || list.itemArn !== 'arn' || list.itemName !== 'name' ||
        list.inputToken !== 'nextToken' || list.outputToken !== 'nextToken' ||
        !operation(get, scope.get, 'GET') || get.wrapper !== scope.wrapper || get.lookup !== scope.query || get.lookupKey !== 'arn' ||
        !Array.isArray(get.members) || get.members.length !== 1) return null;
    const size = bodyMember(list, 'maxResults', 'integer');
    const token = bodyMember(list, 'nextToken', 'string');
    const key = single(get.members, 'name', scope.query);
    if (size?.min !== 1 || size.max !== pageSize || !token || key?.type !== 'string' || key.required !== true ||
        key.location !== 'querystring' || key.locationName !== scope.query) return null;
  }
  return {account:service.account};
}

function checkedOption(value, check) {
  if (value !== undefined && !check(value)) throw invalid();
  return value;
}
// Missing, malformed and valid are distinct. A bad optional name must not
// hide the rest of a definition that was already readable before this field.
function savedAmiName(settings) {
  if (settings === undefined) return undefined;
  if (!record(settings)) return null;
  const {name} = settings;
  return name === undefined || validAmiName(name) ? name : null;
}
function identity(value, kind, scope, region, account) {
  if (!record(value) || !string(value.name) || !/^[a-z0-9_-]{3,128}$/.test(value.name) ||
      value.arn !== `arn:aws:imagebuilder:${region}:${account}:${scope.arn}/${value.name}`) throw invalid();
  return {arn:value.arn, name:value.name, kind, description:checkedOption(value.description, string)};
}
function definition(value, selected, scope, region, account) {
  const row = identity(value, selected.kind, scope, region, account);
  if (row.arn !== selected.arn) throw invalid();
  if (selected.kind === 'distribution') {
    // These are saved strings, never destinations the simulator contacts.
    if (!Array.isArray(value.distributions)) throw invalid();
    row.destinations = Object.freeze(value.distributions.map(item => {
      if (!record(item) || !string(item.region)) throw invalid();
      return Object.freeze({region:item.region, amiName:savedAmiName(item.amiDistributionConfiguration)});
    }));
    row.destinationRegions = Object.freeze([...new Set(row.destinations.map(item => item.region))]);
  } else {
    row.status = checkedOption(value.status, status);
    row.resourceType = checkedOption(value.resourceType, resourceType);
    row.executionRole = checkedOption(value.executionRole, string);
    if (!Array.isArray(value.policyDetails) || value.policyDetails.length < 1 || value.policyDetails.length > 3) throw invalid();
    row.rules = Object.freeze(value.policyDetails.map(item => {
      const action = item?.action?.type, filter = item?.filter;
      if (!['DELETE', 'DEPRECATE', 'DISABLE'].includes(action) || !record(filter) || !['COUNT', 'AGE'].includes(filter.type) ||
          !Number.isInteger(filter.value) || filter.value < 1 || filter.value > 1000) throw invalid();
      const unit = checkedOption(filter.unit, value => ['DAYS', 'WEEKS', 'MONTHS', 'YEARS'].includes(value));
      const retainAtLeast = checkedOption(filter.retainAtLeast, value => Number.isInteger(value) && value >= 1 && value <= 10);
      return Object.freeze({action, type:filter.type, value:filter.value, unit, retainAtLeast});
    }));
  }
  return Object.freeze(row);
}

export function imageBuilderReadSequence() {
  let active;
  function cancel() { active?.abort(); active = undefined; }
  return {cancel, begin() {
    cancel();
    const current = new AbortController();
    active = current;
    return {signal:current.signal, active:() => current === active && !current.signal.aborted};
  }};
}

// Four fixed native operations, from the existing authenticated request path.
// Complete local inventory only; open accepts a row object issued by that
// latest inventory, not a free-form ARN, stale selection or cross-tab object.
export function imageBuilderDefinitionsClient({request, capabilities, authenticationRequired, region, principal, origin}) {
  if (typeof request !== 'function' || !imageBuilderDefinitionsAvailable(capabilities, authenticationRequired, region, principal, origin)) return null;
  let account, generation = 0, listed = new WeakSet();
  const headers = {'X-Simulator-Service':model, 'X-Simulator-Region':region};
  async function read(path, options, signal) {
    signal.throwIfAborted();
    const response = await request(path, {...options, signal, credentials:'same-origin', redirect:'error'});
    signal.throwIfAborted();
    if (!response.ok || response.status !== 200) throw new Error(`${response.status}: Image Builder read was refused.`);
    if (response.headers.get('content-type')?.split(';')[0].trim().toLowerCase() !== 'application/json') throw invalid();
    const value = await response.json();
    signal.throwIfAborted();
    if (!record(value)) throw invalid();
    return value;
  }
  async function ready(signal) {
    signal.throwIfAborted();
    if (!account) {
      const descriptor = await read(descriptorPath, {method:'GET'}, signal);
      signal.throwIfAborted();
      const scope = imageBuilderNativeDescriptor(descriptor);
      if (!scope) throw unavailable();
      account = scope.account;
    }
    return account;
  }
  function current(revision, signal) {
    signal.throwIfAborted();
    if (revision !== generation) throw stale();
  }
  return {
    async list(kind, signal) {
      signal.throwIfAborted();
      const scope = kinds.get(kind);
      if (!scope) throw stale();
      const revision = ++generation;
      listed = new WeakSet();
      const owner = await ready(signal);
      current(revision, signal);
      const rows = [], identities = new Set(), cursors = new Set();
      let cursor;
      for (let page = 0; page < inventoryLimit / pageSize; page++) {
        const result = await read('/' + scope.list, {method:'POST', headers:{...headers, 'Content-Type':'application/json'},
          body:JSON.stringify({maxResults:pageSize, ...(cursor ? {nextToken:cursor} : {})})}, signal);
        current(revision, signal);
        const inventory = result[scope.items];
        if (!Array.isArray(inventory) || inventory.length > pageSize || (cursor && !inventory.length)) throw invalid();
        for (const value of inventory) {
          const row = Object.freeze(identity(value, kind, scope, region, owner));
          if (identities.has(row.arn)) throw invalid();
          identities.add(row.arn);
          rows.push(row);
        }
        if (!Object.hasOwn(result, 'nextToken')) {
          listed = new WeakSet(rows);
          return Object.freeze(rows);
        }
        cursor = result.nextToken;
        // Native cursors are opaque; only relay bounded, unrepeated tokens
        // from a full page for the same request, never from inputs or a URL.
        if (!string(cursor) || !cursor.length || cursor.length > 65535 || cursors.has(cursor) || inventory.length !== pageSize) throw invalid();
        cursors.add(cursor);
      }
      throw invalid();
    },
    async open(row, signal) {
      signal.throwIfAborted();
      if (!listed.has(row)) throw stale();
      const revision = generation, scope = kinds.get(row.kind);
      const query = new URLSearchParams({[scope.query]:row.arn});
      const value = await read('/' + scope.get + '?' + query, {method:'GET', headers}, signal);
      current(revision, signal);
      return definition(value[scope.wrapper], row, scope, region, account);
    },
  };
}
