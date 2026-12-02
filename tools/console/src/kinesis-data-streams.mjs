// The dedicated Data streams landing uses the existing native control plane,
// not the separate Firehose or Kinesis Video Streams models.
export const KINESIS_DATA_STREAMS_PRODUCT = Object.freeze({
  id:'kinesis', label:'Amazon Kinesis Data Streams', category:'analytics',
});
const {id:model, label:title} = KINESIS_DATA_STREAMS_PRODUCT;
const route = '#/kinesis', descriptorPath = '/_simulator/v1/catalog/aws';
const regions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const aliases = new Set(['kinesis', 'amazon kinesis', 'aws kinesis', 'kinesis data streams', 'amazon kinesis data streams',
  'aws kinesis data streams', 'kinesis data stream', 'kds', 'キネシス', 'kinesis データストリーム']);
const admin = 'simulator-admin', apiVersion = '2013-12-02', target = 'Kinesis_20131202';
const media = 'application/x-amz-json-1.1';
const modelPath = 'botocore/data/kinesis/2013-12-02/service-2.json';
const modelDigest = '2e9f91e8dc0c6e110dd2190744b408703572db7e5e806061661d7b10f6400d91';
const listOp = 'ListStreams', detailOp = 'DescribeStreamSummary';
const pageSize = 25;
export const KINESIS_DATA_STREAMS_VIEW_LIMIT = 50;
const invalid = () => new Error('Invalid Kinesis response for the selected Region.');
const unavailable = () => new Error('Native Kinesis stream configuration is not available in this local session.');
const stale = () => new Error('The Kinesis stream selection is no longer current.');
const record = value => !!value && typeof value === 'object' && !Array.isArray(value);
const text = (value, max) => typeof value === 'string' && value.length > 0 && value.length <= max;
const streamName = value => text(value, 128) && !/[^a-zA-Z0-9_.-]/u.test(value);
const capacityMode = value => value === 'PROVISIONED' || value === 'ON_DEMAND';
const encryption = value => value === 'NONE' || value === 'KMS';

export function kinesisDataStreamsAlias(query) {
  return typeof query === 'string' && aliases.has(query.normalize('NFKC').trim().toLowerCase());
}
export function kinesisDataStreamsHref(region) {
  return regions.has(region) ? `${route}?region=${region}` : null;
}
// undefined: unrelated route (including Video, Firehose and generic Catalog).
// null: an explicit Kinesis route with noncanonical or unsupported coordinates.
export function kinesisDataStreamsRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  const split = hash.indexOf('?'), path = split < 0 ? hash : hash.slice(0, split);
  if (path !== route) return path.startsWith(route + '/') ? null : undefined;
  const region = new URLSearchParams(split < 0 ? '' : hash.slice(split + 1)).get('region');
  return kinesisDataStreamsHref(region) === hash ? {region} : null;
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
function catalogSummary(capabilities) {
  const catalog = capabilities?.services?.catalog, entry = single(catalog?.services, 'model', model);
  return catalog?.descriptors === descriptorPath && entry?.title === title && entry.serviceId === 'Kinesis' &&
    entry.protocol === 'json' && Number.isSafeInteger(entry.operations) && entry.operations >= 2 ? entry : null;
}

// Visibility is narrower than the existing generic catalog. The request
// callback still uses the simulator's authenticated session and normal IAM;
// this pane never sets a principal or adds a credential.
export function kinesisDataStreamsAvailable(capabilities, authenticationRequired, region, principal, origin = globalThis.location?.origin) {
  return authenticationRequired === true && numericLoopback(origin) && capabilities?.identitySelection === true &&
    (capabilities.principal === '' || capabilities.principal === admin) && principal === admin && capabilities.consoleScope == null &&
    regions.has(region) && Array.isArray(capabilities.regions) && capabilities.regions.includes(region) && !!catalogSummary(capabilities);
}

function operation(value, name, members) {
  return value?.name === name && value.method === 'POST' && value.uri === '/' && value.parent === undefined &&
    value.fixed === undefined && Array.isArray(value.members) && value.members.length === members;
}
function bodyMember(op, name, type, min, max) {
  const field = single(op.members, 'name', name);
  return field?.type === type && field.min === min && field.max === max && !field.required &&
    field.location === undefined && field.locationName === undefined;
}
// Match the retained local binding, not another AWS model with a ListStreams
// operation, and accept only an exact descriptor for the advertised summary.
export function kinesisDataStreamsNativeDescriptor(payload, capabilities) {
  const summary = catalogSummary(capabilities), source = single(payload?.services, 'model', model);
  const pin = source?.source;
  if (!summary || source?.title !== title || source.serviceId !== summary.serviceId || source.protocol !== summary.protocol ||
      source.apiVersion !== apiVersion || source.jsonVersion !== '1.1' || source.targetPrefix !== target ||
      source.signingName !== model || source.iamPrefix !== model || (source.global !== undefined && source.global !== false) ||
      typeof source.account !== 'string' || source.account.length !== 12 || /[^0-9]/u.test(source.account) ||
      pin?.package !== 'botocore' || pin.version !== '1.41.6' || pin.file !== modelPath || pin.sha256 !== modelDigest ||
      !Array.isArray(source.operations) || source.operations.length !== summary.operations ||
      source.operations.some(name => !text(name, 128)) || new Set(source.operations).size !== source.operations.length ||
      ![listOp, detailOp].every(name => source.operations.includes(name))) return null;
  const stream = single(source.resources, 'kind', 'stream'), list = stream?.operations?.list, read = stream?.operations?.read;
  if (!stream || stream.parent !== undefined || stream.limit !== KINESIS_DATA_STREAMS_VIEW_LIMIT ||
      stream.nameWire !== 'StreamName' || stream.arnWire !== 'StreamARN' || !operation(list, listOp, 3) ||
      list.items !== 'StreamSummaries' || list.itemName !== 'StreamName' || list.itemArn !== 'StreamARN' ||
      list.inputToken !== 'NextToken' || list.outputToken !== 'NextToken' ||
      !bodyMember(list, 'Limit', 'integer', 1, 10000) || !bodyMember(list, 'NextToken', 'string', 1, 1048576) ||
      !bodyMember(list, 'ExclusiveStartStreamName', 'string', 1, 128) || !operation(read, detailOp, 2) ||
      read.wrapper !== 'StreamDescriptionSummary' || read.lookup !== 'StreamName' || read.lookupKey !== 'name' ||
      !bodyMember(read, 'StreamName', 'string', 1, 128) || !bodyMember(read, 'StreamARN', 'string', 1, 2048)) return null;
  const recordActions = ['ListShards', 'GetShardIterator', 'GetRecords', 'PutRecord'];
  const canUseRecords = recordActions.every(action => source.operations.includes(action));
  return canUseRecords ? {account:source.account, records:true} : {account:source.account};
}

function identity(value, region, account) {
  if (!record(value) || !streamName(value.StreamName) ||
      value.StreamARN !== `arn:aws:kinesis:${region}:${account}:stream/${value.StreamName}`) throw invalid();
  const mode = value.StreamModeDetails?.StreamMode, createdAtSeconds = value.StreamCreationTimestamp;
  if (!Number.isFinite(createdAtSeconds) || createdAtSeconds < 0) throw invalid();
  if (value.StreamModeDetails !== undefined && (!record(value.StreamModeDetails) || !capacityMode(mode))) throw invalid();
  return {arn:value.StreamARN, name:value.StreamName, capacityMode:mode, createdAtSeconds};
}
function configuration(value, selected, region, account) {
  const id = identity(value, region, account);
  const retentionHours = value.RetentionPeriodHours, encryptionType = value.EncryptionType;
  if (id.arn !== selected.arn || !Number.isInteger(retentionHours) || retentionHours < 24 || retentionHours > 8760 ||
      (encryptionType !== undefined && !encryption(encryptionType))) throw invalid();
  // Kinesis ARNs use a name. Refuse an observable replacement rather than
  // display it as the former row; creation time is not a server version token.
  if (id.createdAtSeconds !== selected.createdAtSeconds) throw stale();
  return Object.freeze({...id, retentionHours, encryptionType});
}

export function kinesisDataStreamsReadSequence() {
  let active;
  function cancel() { active?.abort(); active = undefined; }
  return {cancel, begin() {
    cancel();
    const next = new AbortController();
    active = next;
    return {signal:next.signal, active:() => active === next && !next.signal.aborted};
  }};
}

// The only native operations are ListStreams and DescribeStreamSummary.
// Discard old inventories before a reload: only exact issued rows may open.
export function kinesisDataStreamsClient({request, capabilities, authenticationRequired, region, principal, origin} = {}) {
  if (typeof request !== 'function' || !kinesisDataStreamsAvailable(capabilities, authenticationRequired, region, principal, origin)) return null;
  let account, records = false, generation = 0, detailSequence = 0, listed = new WeakSet();
  async function read(path, options, expectedMedia, signal) {
    signal.throwIfAborted();
    const response = await request(path, {...options, signal, credentials:'same-origin', redirect:'error', cache:'no-store'});
    signal.throwIfAborted();
    if (response?.status !== 200 || !response.ok) throw new Error(`${response?.status ?? 'Unavailable'}: Kinesis configuration read was refused.`);
    if (response.headers.get('content-type')?.split(';')[0].trim().toLowerCase() !== expectedMedia) throw invalid();
    const value = await response.json();
    signal.throwIfAborted();
    if (!record(value)) throw invalid();
    return value;
  }
  const native = (operation, input, signal) => read('/', {method:'POST', headers:{'Content-Type':media,
    'X-Amz-Target':`${target}.${operation}`, 'X-Simulator-Region':region}, body:JSON.stringify(input)}, media, signal);
  function current(revision, signal, detail) {
    signal.throwIfAborted();
    if (revision !== generation || (detail !== undefined && detail !== detailSequence)) throw stale();
  }
  return {
    async list(signal = new AbortController().signal) {
      signal.throwIfAborted();
      const revision = ++generation;
      listed = new WeakSet();
      if (!account) {
        const descriptor = await read(descriptorPath, {method:'GET'}, 'application/json', signal);
        current(revision, signal);
        const scope = kinesisDataStreamsNativeDescriptor(descriptor, capabilities);
        if (!scope) throw unavailable();
        account = scope.account;
        records = scope.records === true;
      }
      const rows = [], arns = new Set(), tokens = new Set();
      let cursor;
      for (let page = 0; page < KINESIS_DATA_STREAMS_VIEW_LIMIT / pageSize; page++) {
        const result = await native(listOp, {Limit:pageSize, ...(cursor ? {NextToken:cursor} : {})}, signal);
        current(revision, signal);
        const {StreamSummaries:summary, StreamNames:names, HasMoreStreams:more} = result;
        if (!Array.isArray(summary) || !Array.isArray(names) || summary.length !== names.length ||
            summary.length > pageSize || (cursor && !summary.length) || typeof more !== 'boolean' ||
            more !== Object.hasOwn(result, 'NextToken')) throw invalid();
        for (let i = 0; i < summary.length; i++) {
          const item = Object.freeze(identity(summary[i], region, account));
          if (names[i] !== item.name || arns.has(item.arn)) throw invalid();
          arns.add(item.arn);
          rows.push(item);
        }
        if (!more) { cursor = undefined; break; }
        cursor = result.NextToken;
        // Opaque local continuation only. Never derive or accept it from a URL
        // or fall back to the unimplemented ExclusiveStartStreamName member.
        if (!text(cursor, 4096) || tokens.has(cursor) || summary.length !== pageSize) throw invalid();
        tokens.add(cursor);
      }
      current(revision, signal);
      listed = new WeakSet(rows);
      return Object.freeze({rows:Object.freeze(rows), truncated:cursor !== undefined, ...(records && {records:true})});
    },
    async open(row, signal = new AbortController().signal) {
      signal.throwIfAborted();
      if (!listed.has(row)) throw stale();
      const revision = generation, detail = ++detailSequence;
      const result = await native(detailOp, {StreamARN:row.arn}, signal);
      current(revision, signal, detail);
      return configuration(result.StreamDescriptionSummary, row, region, account);
    },
  };
}
