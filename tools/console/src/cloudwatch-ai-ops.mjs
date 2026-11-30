// CloudWatch > AI Operations > Configuration, not investigation execution.
// https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Investigations-GetStarted-Group.html
const descriptorPath = '/_simulator/v1/catalog/aws';
const collection = '/investigationGroups';
const model = 'aiops';
const admin = 'simulator-admin';
const modelSHA = 'b0dcb453c8443f0799c1e6c87719499268650d2ad9bd163c9757db298e9fe245';
const regions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const commands = ['ListInvestigationGroups', 'GetInvestigationGroup'];
const invalid = () => Error('Invalid AI Operations configuration for the selected Region.');
const stale = () => new DOMException('The selected group is no longer current.', 'AbortError');
const object = value => !!value && typeof value === 'object' && !Array.isArray(value);
const matches = (value, pattern) => typeof value === 'string' && pattern.exec(value)?.[0] === value;
function unique(items, key, value) {
  const matching = Array.isArray(items) ? items.filter(item => item?.[key] === value) : [];
  return matching.length === 1 ? matching[0] : null;
}
function numericLoopback(origin) {
  try {
    const url = new URL(origin);
    return url.origin === origin && ['http:', 'https:'].includes(url.protocol)
      && ['127.0.0.1', '[::1]'].includes(url.hostname);
  } catch { return false; }
}

const dedicated = '#/cloudwatch-ai-operations';

// undefined is unrelated; null is a malformed dedicated bookmark. Keep the
// already-valid bare aliases, but do not let an ambiguous query choose the
// global Region or mount the named API client.
export function cloudWatchAIOpsRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  if (hash === dedicated || hash === dedicated + '/') return {region:'us-east-1'};
  const index = hash.indexOf('?');
  const path = index === -1 ? hash : hash.slice(0,index);
  if (path !== dedicated) return path.startsWith(dedicated + '/') ? null : undefined;
  const region = new URLSearchParams(index === -1 ? '' : hash.slice(index + 1)).get('region');
  return regions.has(region) && hash === dedicated + '?region=' + region ? {region} : null;
}

// Preserve the original named catalog bookmark as a preselection only. An
// unrelated catalog link is undefined, but malformed explicit AIOps intent
// is null and must not fall through to the default catalog or a Region.
export function cloudWatchAIOpsLegacyCatalogRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  const index=hash.indexOf('?');
  if (index===-1) return undefined;
  const path=hash.slice(0,index);
  if (path!=='#/catalog'&&!path.startsWith('#/catalog/')) return undefined;
  const query = new URLSearchParams(hash.slice(index+1));
  const services = query.getAll('service');
  if (!services.includes(model)) return undefined;
  const selected = query.getAll('region');
  if (path!=='#/catalog'||services.length!==1||selected.length>1||query.size!==1+selected.length) return null;
  const region = selected[0] ?? 'us-east-1';
  return regions.has(region) ? {region} : null;
}

// The ordinary local owner must be signed in and selected. The shared
// request callback and native provider keep every server authorization check.
export function cloudWatchAIOpsAvailable(capabilities, region, {authenticationRequired, principal,
  origin = globalThis.location?.origin} = {}) {
  const catalog = capabilities?.services?.catalog;
  const entry = unique(catalog?.services, 'model', model);
  return authenticationRequired === true && principal === admin && numericLoopback(origin)
    && capabilities?.identitySelection === true && ['', admin].includes(capabilities.principal)
    && capabilities.consoleScope == null && regions.has(region)
    && Array.isArray(capabilities.regions) && capabilities.regions.includes(region) && catalog?.descriptors === descriptorPath
    && entry?.serviceId === 'AIOps' && entry.protocol === 'rest-json'
    && Number.isSafeInteger(entry.operations) && entry.operations >= commands.length;
}

export function cloudWatchAIOpsNativeDescriptor(payload) {
  const entry = unique(payload?.services, 'model', model);
  const group = unique(entry?.resources, 'kind', 'investigationGroup');
  const ops = group?.operations, list = ops?.list, read = ops?.read, identifier = unique(read?.members, 'name', 'identifier');
  if (entry?.serviceId !== 'AIOps' || entry.protocol !== 'rest-json' || entry.apiVersion !== '2018-05-10'
    || entry.signingName !== model || entry.iamPrefix !== model || (entry.global !== undefined && entry.global !== false)
    || entry.source?.package !== 'botocore' || entry.source.version !== '1.41.6' || entry.source.sha256 !== modelSHA
    || !matches(entry.account, /^\d{12}$/) || !Array.isArray(entry.operations)
    || !commands.every(name => entry.operations.filter(op => op === name).length === 1)
    || group?.limit !== 1 || group.parent || group.arnWire !== 'arn' || group.nameWire !== 'name'
    || list?.name !== commands[0] || list.method !== 'GET' || list.uri !== collection || list.fixed || list.parent || list.wrapper
    || list.items !== 'investigationGroups' || list.itemArn !== 'arn' || list.itemName !== 'name'
    || list.inputToken !== 'nextToken' || list.outputToken !== 'nextToken'
    || read?.name !== commands[1] || read.method !== 'GET' || read.uri !== collection + '/{identifier}'
    || read.lookup !== 'identifier' || read.lookupKey !== 'name' || read.parent || read.wrapper || read.fixed
    || read.members?.length !== 1 || identifier?.type !== 'string' || identifier.required !== true
    || identifier.location !== 'uri' || identifier.locationName !== 'identifier') return null;
  return {account:entry.account};
}

function identity(value, account, region) {
  if (!object(value) || !matches(value.name, /^[-_A-Za-z0-9\[\](){}.: ]{1,512}$/) || typeof value.arn !== 'string') throw invalid();
  const parent = `arn:aws:aiops:${region}:${account}:investigation-group/`;
  if (!value.arn.startsWith(parent) || !matches(value.arn.slice(parent.length), /^[A-Za-z0-9]{16}$/)) throw invalid();
  return {name:value.name, arn:value.arn};
}
function configuration(value, selected, account, region) {
  const row = identity(value, account, region), retention = value.retentionInDays, history = value.isCloudTrailEventHistoryEnabled;
  const encryption = value.encryptionConfiguration;
  const savedText = text => text === undefined || typeof text === 'string' && text.length > 0 && text.length <= 2048;
  if (row.arn !== selected.arn || row.name !== selected.name || !savedText(value.roleArn)
    || (retention !== undefined && (!Number.isSafeInteger(retention) || retention < 7 || retention > 90))
    || (history !== undefined && typeof history !== 'boolean')
    || (encryption !== undefined && (!object(encryption) || !['AWS_OWNED_KEY', 'CUSTOMER_MANAGED_KMS_KEY'].includes(encryption.type)
      || !savedText(encryption.kmsKeyId)))) throw invalid();
  return Object.freeze({...row, roleArn:value.roleArn, retention, history, encryption:encryption?.type, kmsKeyId:encryption?.kmsKeyId});
}

export function cloudWatchAIOpsReadSequence() {
  let pending;
  function cancel() { pending?.abort(); pending = undefined; }
  return {cancel, begin() {
    cancel();
    const read = new AbortController();
    pending = read;
    return {signal:read.signal, current:() => pending === read && !read.signal.aborted};
  }};
}

// The two wire operations are fixed from the pinned official REST-JSON
// model. Nothing in a descriptor, list row or saved setting becomes a URL.
export function cloudWatchAIOpsClient({request, capabilities, region, ...browser}) {
  if (typeof request !== 'function' || !cloudWatchAIOpsAvailable(capabilities, region, browser)) return null;
  let account, generation = 0, listed = new WeakSet();
  const scope = {'X-Simulator-Service':model, 'X-Simulator-Region':region};
  async function read(path, headers, signal) {
    signal.throwIfAborted();
    const reply = await request(path, {method:'GET', credentials:'same-origin', cache:'no-store', redirect:'error', headers, signal});
    signal.throwIfAborted();
    if (reply.status !== 200) throw Error(`${reply.status}: AI Operations read was refused.`);
    if (reply.headers.get('content-type')?.split(';')[0].trim().toLowerCase() !== 'application/json') throw invalid();
    const data = await reply.json();
    signal.throwIfAborted();
    if (!object(data)) throw invalid();
    return data;
  }
  function requireCurrent(revision, signal) {
    signal.throwIfAborted();
    if (revision !== generation) throw stale();
  }
  return {
    async list(signal) {
      signal.throwIfAborted();
      const revision = ++generation;
      listed = new WeakSet();
      if (!account) {
        const descriptor = cloudWatchAIOpsNativeDescriptor(await read(descriptorPath, {}, signal));
        requireCurrent(revision, signal);
        if (!descriptor) throw Error('AI Operations configuration is not available for this native catalog.');
        account = descriptor.account;
      }
      const result = await read(collection, scope, signal);
      requireCurrent(revision, signal);
      if (!Array.isArray(result.investigationGroups) || result.investigationGroups.length > 1 || Object.hasOwn(result, 'nextToken')) throw invalid();
      const rows = result.investigationGroups.map(value => Object.freeze(identity(value, account, region)));
      listed = new WeakSet(rows);
      return Object.freeze(rows);
    },
    async open(row, signal) {
      signal.throwIfAborted();
      if (!listed.has(row)) throw stale();
      const revision = generation;
      const result = await read(collection + '/' + encodeURIComponent(row.arn), scope, signal);
      requireCurrent(revision, signal);
      return configuration(result, row, account, region);
    },
  };
}
