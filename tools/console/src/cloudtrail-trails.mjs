const route = '#/cloudtrail';
const descriptorPath = '/_simulator/v1/catalog/aws';
const regions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const admin = 'simulator-admin';
const model = 'cloudtrail';
const targetPrefix = 'com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101';
const modelDigest = '47518a69b3affabe424be6381e8c75b78b1579a661bc35ee65ad0696a459644c';
const trailLimit = 5;
const invalidResponse = () => new Error('Invalid CloudTrail response for the selected home Region.');
const unavailable = () => new Error('Native CloudTrail Trails are not available in this local session.');
const stale = () => new Error('The CloudTrail selection is no longer current.');
const object = value => !!value && typeof value === 'object' && !Array.isArray(value);
function single(list, key, value) {
  const matches = Array.isArray(list) ? list.filter(item => item?.[key] === value) : [];
  return matches.length === 1 ? matches[0] : null;
}

export function cloudTrailTrailsHref(region) {
  return regions.has(region) ? route + '?region=' + region : null;
}

// A scoped product bookmark is distinct from the legacy catalog route.
// undefined: unrelated route; null: malformed CloudTrail bookmark.
export function cloudTrailTrailsRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  const index = hash.indexOf('?');
  const path = index === -1 ? hash : hash.slice(0, index);
  if (path !== route) return path.startsWith(route + '/') ? null : undefined;
  const region = new URLSearchParams(index === -1 ? '' : hash.slice(index + 1)).get('region');
  return cloudTrailTrailsHref(region) === hash ? {region} : null;
}

function numericLoopback(origin) {
  try {
    const url = new URL(origin);
    return url.origin === origin && (url.protocol === 'http:' || url.protocol === 'https:') &&
      (url.hostname === '127.0.0.1' || url.hostname === '[::1]');
  } catch { return false; }
}

// An operator can select any identity. Every other session is bound to its own.
function currentIdentity(capabilities, principal) {
  if (typeof principal !== 'string' || principal === '') return false;
  return capabilities?.identitySelection === true ? capabilities.principal === '' || capabilities.principal === admin :
    capabilities?.identitySelection === false && capabilities.principal === principal;
}

// Discovery does not grant IAM. Each native request goes through the existing
// authenticated caller with its current selected identity and Region, so an
// identity that may only look up events sees the event history and no trail.
export function cloudTrailTrailsAvailable(capabilities, authenticationRequired, region, principal, origin = globalThis.location?.origin) {
  const catalog = capabilities?.services?.catalog;
  const entry = single(catalog?.services, 'model', model);
  return authenticationRequired === true && numericLoopback(origin) &&
    currentIdentity(capabilities, principal) && capabilities.consoleScope == null && regions.has(region) &&
    Array.isArray(capabilities.regions) && capabilities.regions.includes(region) &&
    catalog?.descriptors === descriptorPath && entry?.serviceId === 'CloudTrail' && entry.protocol === 'json' &&
    Number.isSafeInteger(entry.operations) && entry.operations >= 2;
}

// A host that embeds the console without the catalog advertises the event
// history alone. That page looks up events; it reads and changes no trail.
export function cloudTrailHistoryOnly(capabilities, region) {
  return capabilities?.services?.cloudtrail?.eventHistory === true && capabilities.consoleScope == null && regions.has(region);
}

// The generic catalog selects DescribeTrails in this revision. The dedicated
// view binds the fixed ListTrails AWS action only when that reviewed action is
// also advertised. Do not reinterpret or replace the generic catalog choice.
export function cloudTrailNativeDescriptor(payload) {
  const service = single(payload?.services, 'model', model);
  const resource = single(service?.resources, 'kind', 'trail');
  const read = resource?.operations?.read;
  const input = single(read?.members, 'name', 'Name');
  if (service?.serviceId !== 'CloudTrail' || service.protocol !== 'json' || service.jsonVersion !== '1.1' ||
      service.targetPrefix !== targetPrefix || service.apiVersion !== '2013-11-01' ||
      service.signingName !== model || service.iamPrefix !== model || (service.global !== undefined && service.global !== false) ||
      typeof service.account !== 'string' || !/^\d{12}$/.test(service.account) ||
      service.source?.package !== 'botocore' || service.source.version !== '1.41.6' || service.source.sha256 !== modelDigest ||
      !Array.isArray(service.operations) || !['ListTrails', 'GetTrail'].every(name => service.operations.filter(op => op === name).length === 1) ||
      resource?.limit !== trailLimit || resource.parent || resource.nameWire !== 'Name' || resource.arnWire !== 'TrailARN' ||
      read?.name !== 'GetTrail' || read.method !== 'POST' || read.uri !== '/' || read.wrapper !== 'Trail' ||
      read.lookup !== 'Name' || read.lookupKey !== 'name' || read.parent || read.fixed ||
      !Array.isArray(read.members) || read.members.length !== 1 ||
      input?.type !== 'string' || input.required !== true || input.location || input.locationName) return null;
  return {account:service.account};
}

function validName(name) {
  if (typeof name !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9._-]{1,126}[A-Za-z0-9]$/.test(name) || /[._-]{2}/.test(name)) return false;
  const octets = name.split('.');
  const address = octets.length === 4 && octets.every(value => /^(0|[1-9][0-9]{0,2})$/.test(value) && Number(value) <= 255);
  return !address;
}

function identity(value, region, account) {
  if (!object(value) || value.HomeRegion !== region || !validName(value.Name) ||
      value.TrailARN !== `arn:aws:cloudtrail:${region}:${account}:trail/${value.Name}`) throw invalidResponse();
  return {name:value.Name, arn:value.TrailARN, homeRegion:region};
}

const wireText = {
  bucket:'S3BucketName', prefix:'S3KeyPrefix', logGroup:'CloudWatchLogsLogGroupArn', logRole:'CloudWatchLogsRoleArn',
  snsTopic:'SnsTopicName', snsARN:'SnsTopicARN', kmsKey:'KmsKeyId',
};
const wireBoolean = {multiRegion:'IsMultiRegionTrail', logValidation:'LogFileValidationEnabled', globalEvents:'IncludeGlobalServiceEvents'};
function details(value, selected, region, account) {
  const row = identity(value, region, account);
  if (row.arn !== selected.arn) throw invalidResponse();
  for (const [key, field] of Object.entries(wireText)) {
    if (value[field] !== undefined && typeof value[field] !== 'string') throw invalidResponse();
    row[key] = value[field];
  }
  for (const [key, field] of Object.entries(wireBoolean)) {
    if (value[field] !== undefined && typeof value[field] !== 'boolean') throw invalidResponse();
    row[key] = value[field];
  }
  return Object.freeze(row);
}

export function cloudTrailReadSequence() {
  let active;
  function cancel() { active?.abort(); active = undefined; }
  return {cancel, begin() {
    cancel();
    const current = new AbortController();
    active = current;
    return {signal:current.signal, active:() => current === active && !current.signal.aborted};
  }};
}

// Official AWS JSON 1.1, using only ListTrails and GetTrail. A selected trail
// must be the actual object returned by this client's latest native inventory.
export function cloudTrailTrailsClient({request, capabilities, authenticationRequired, region, principal, origin}) {
  if (typeof request !== 'function' || !cloudTrailTrailsAvailable(capabilities, authenticationRequired, region, principal, origin)) return null;
  let scope, generation = 0, listed = new WeakSet();

  async function read(path, options, mediaType, signal) {
    signal.throwIfAborted();
    const response = await request(path, {...options, signal, credentials:'same-origin', redirect:'error'});
    signal.throwIfAborted();
    if (!response.ok || response.status !== 200) throw new Error(`${response.status}: CloudTrail read was refused.`);
    if (response.headers.get('content-type')?.split(';')[0].trim().toLowerCase() !== mediaType) throw invalidResponse();
    const value = await response.json();
    signal.throwIfAborted();
    if (!object(value)) throw invalidResponse();
    return value;
  }
  async function ready(signal) {
    signal.throwIfAborted();
    if (!scope) {
      const descriptor = await read(descriptorPath, {method:'GET'}, 'application/json', signal);
      signal.throwIfAborted();
      const matched = cloudTrailNativeDescriptor(descriptor);
      if (!matched) throw unavailable();
      scope = matched;
    }
    return scope;
  }
  function native(action, input, signal) {
    const mediaType = 'application/x-amz-json-1.1';
    return read('/', {method:'POST', headers:{'Content-Type':mediaType, 'X-Amz-Target':`${targetPrefix}.${action}`,
      'X-Simulator-Service':model, 'X-Simulator-Region':region}, body:JSON.stringify(input)}, mediaType, signal);
  }

  return {
    async list(signal) {
      signal.throwIfAborted();
      const revision = ++generation;
      listed = new WeakSet();
      const {account} = await ready(signal);
      signal.throwIfAborted();
      if (revision !== generation) throw stale();
      const page = await native('ListTrails', {}, signal);
      signal.throwIfAborted();
      if (revision !== generation) throw stale();
      // This provider directly holds at most five home-Region trails. Its
      // default native page covers that limit; never accept a partial list.
      if (!Array.isArray(page.Trails) || page.Trails.length > trailLimit || Object.hasOwn(page, 'NextToken')) throw invalidResponse();
      const rows = page.Trails.map(value => Object.freeze(identity(value, region, account)));
      if (new Set(rows.map(row => row.arn)).size !== rows.length) throw invalidResponse();
      listed = new WeakSet(rows);
      return Object.freeze(rows);
    },
    async open(row, signal) {
      signal.throwIfAborted();
      if (!listed.has(row)) throw stale();
      const revision = generation;
      const response = await native('GetTrail', {Name:row.arn}, signal);
      signal.throwIfAborted();
      if (revision !== generation || !listed.has(row)) throw stale();
      return details(response.Trail, row, region, scope.account);
    },
  };
}
