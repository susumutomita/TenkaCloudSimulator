const descriptorPath = '/_simulator/v1/catalog/aws';
const settingsPath = '/_simulator/v1/ecr/tag-mutability';
const jsonMediaType = 'application/json';
const receiptFields = ['imageTagMutability', 'region', 'registryId', 'repositoryArn', 'repositoryName'];
// Strong, single opaque version from the private adapter: 32 bytes in
// canonical unpadded base64url. It is never decoded, rebuilt or shown.
const revisionTag = /^"ecr-tm-v1\.[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]"$/;
const targetPrefix = 'AmazonEC2ContainerRegistry_V20150921';
const mediaType = 'application/x-amz-json-1.1';
const modelDigest = '6d0949a8353d74260494d22b105d0a852e5de43504f0793cd41997993bc7727f';
const owner = 'simulator-admin';
const describe = 'DescribeRepositories', put = 'PutImageTagMutability';
const regions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const namePattern = /^(?:[a-z0-9]+(?:[._-][a-z0-9]+)*\/)*[a-z0-9]+(?:[._-][a-z0-9]+)*$/;
const allModes = new Set(['MUTABLE', 'IMMUTABLE', 'MUTABLE_WITH_EXCLUSION', 'IMMUTABLE_WITH_EXCLUSION']);
export const ecrTagMutabilityModes = Object.freeze(['MUTABLE', 'IMMUTABLE']);

const object = value => !!value && typeof value === 'object' && !Array.isArray(value);
const account = value => typeof value === 'string' && value.length === 12 && /^\d{12}$/.test(value);
function one(list, field, value) {
  const matches = Array.isArray(list) ? list.filter(row => row?.[field] === value) : [];
  return matches.length === 1 ? matches[0] : null;
}
function numericLoopback(origin) {
  try {
    const url = new URL(origin);
    return url.origin === origin && (url.protocol === 'http:' || url.protocol === 'https:') &&
      (url.hostname === '127.0.0.1' || url.hostname === '[::1]') &&
      url.port !== '' && url.port !== '80' && url.port !== '443';
  } catch { return false; }
}
function failure(code) { return Object.assign(new Error('ECR tag mutability: '+code), {ecrTagMutabilityCode:code}); }
export function ecrTagMutabilityFailure(error) { return error?.ecrTagMutabilityCode ?? 'unavailable'; }

// Presentation only: the injected, signed-in console transport and native
// service IAM still authenticate and authorize every read and write.
export function ecrTagMutabilityAvailable({capabilities, authenticationRequired, region, principal, origin = globalThis.location?.origin}) {
  const catalog = capabilities?.services?.catalog;
  const ecr = one(catalog?.services, 'model', 'ecr');
  return authenticationRequired === true && numericLoopback(origin) && regions.has(region) &&
    capabilities?.identitySelection === true && capabilities.consoleScope == null &&
    (capabilities.principal === '' || capabilities.principal === owner) && principal === owner &&
    Array.isArray(capabilities.regions) && capabilities.regions.includes(region) &&
    catalog?.descriptors === descriptorPath && catalog.ecrTagMutabilityProfile === 'conditional-v1' &&
    ecr?.serviceId === 'ECR' && ecr.protocol === 'json' &&
    Number.isSafeInteger(ecr.operations) && ecr.operations >= 2;
}

// ECR's catalog advertises PutImageTagMutability natively, but the generic
// edit slot currently describes PutImageScanningConfiguration. Do not use
// that slot, invent another model, or treat a broad service label as admission.
export function ecrTagMutabilityDescriptor(payload) {
  const ecr = one(payload?.services, 'model', 'ecr');
  const repository = one(ecr?.resources, 'kind', 'repository');
  const list = repository?.operations?.list;
  const names = one(list?.members, 'name', 'repositoryNames');
  const registry = one(list?.members, 'name', 'registryId');
  if (ecr?.serviceId !== 'ECR' || ecr.protocol !== 'json' || ecr.jsonVersion !== '1.1' ||
      ecr.apiVersion !== '2015-09-21' || ecr.targetPrefix !== targetPrefix || ecr.signingName !== 'ecr' ||
      ecr.iamPrefix !== 'ecr' || (ecr.global !== undefined && ecr.global !== false) || !account(ecr.account) ||
      !Array.isArray(ecr.accountMembers) || ecr.accountMembers.length !== 1 || ecr.accountMembers[0] !== 'registryId' ||
      ecr.source?.package !== 'botocore' || ecr.source.version !== '1.41.6' || ecr.source.sha256 !== modelDigest ||
      !Array.isArray(ecr.operations) || ![describe, put].every(name => ecr.operations.filter(op => op === name).length === 1) ||
      repository?.nameWire !== 'repositoryName' || repository.arnWire !== 'repositoryArn' || repository.parent ||
      list?.name !== describe || list.method !== 'POST' || list.uri !== '/' || list.fixed || list.parent ||
      list.names !== 'repositoryNames' || list.items !== 'repositories' || list.itemName !== 'repositoryName' ||
      list.itemArn !== 'repositoryArn' || list.inputToken !== 'nextToken' || list.outputToken !== 'nextToken' ||
      names?.type !== 'list' || names.element !== 'string' || names.location || names.locationName ||
      registry?.type !== 'string' || registry.pattern !== '[0-9]{12}' || registry.location || registry.locationName) return null;
  return ecr.account;
}

// The selected row must be canonical resource data, never a search term or
// free-text target. A new row with the same name requires a fresh selection.
export function ecrTagMutabilityRepository(value, region) {
  const name = value?.repositoryName, registryId = value?.registryId;
  if (!object(value) || !regions.has(region) || typeof name !== 'string' || name.length < 2 || name.length > 256 ||
      namePattern.exec(name)?.[0] !== name || !account(registryId) || !Number.isFinite(value.createdAt) || value.createdAt <= 0 ||
      value.repositoryArn !== `arn:aws:ecr:${region}:${registryId}:repository/${name}`) return null;
  return Object.freeze({repositoryName:name, registryId, repositoryArn:value.repositoryArn, createdAt:value.createdAt});
}
const sameRepository = (left, right) => right && left.repositoryArn === right.repositoryArn && left.createdAt === right.createdAt;

function describeSnapshot(payload, target, region) {
  const rows = payload.repositories;
  if (!Array.isArray(rows) || rows.length !== 1 || (payload.nextToken != null && payload.nextToken !== '')) throw failure('invalid-response');
  const row = rows[0], identity = ecrTagMutabilityRepository(row, region);
  if (!identity) throw failure('invalid-response');
  if (!sameRepository(target, identity)) throw failure('changed');
  const mode = row.imageTagMutability;
  if (!allModes.has(mode)) throw failure('invalid-response');
  // Only the private conditional writer supports this plain-mode profile.
  // Native descriptions of exclusion settings remain visible but read-only.
  const editable = ecrTagMutabilityModes.includes(mode) && !Object.hasOwn(row, 'imageTagMutabilityExclusionFilters');
  return Object.freeze({...identity, mode, editable});
}

function refusal(status, code, conditional) {
  if (status === 401 || status === 403) return failure('denied');
  if (conditional) {
    if (status === 404 && code === 'RepositoryNotFound') return failure('missing');
    if (status === 409 && code === 'ReadOnlySetting') return failure('read-only');
    if ((status === 412 && code === 'StaleRevision') || (status === 428 && code === 'RevisionRequired')) return failure('stale-selection');
    if ((status === 400 && code === 'InvalidSelection') || (status === 413 && code === 'RequestTooLarge') ||
        (status === 415 && code === 'UnsupportedMediaType')) return failure('refused');
  } else {
    if (status === 404 || status === 400 && code === 'RepositoryNotFoundException') return failure('missing');
    if (status === 409) return failure('changed');
    if (status >= 400 && status < 500) return failure('refused');
  }
  return failure('unavailable');
}

// Both supplied transports must return the raw, same-origin Response. The
// private one is injected only by the admitted host; native AWS I/O here is
// descriptor/Describe only. No mutation fallback to ordinary AWS Put exists.
export function ecrTagMutabilityClient({request, settingsRequest, repository, ...scope}) {
  if (typeof request !== 'function' || typeof settingsRequest !== 'function' || !ecrTagMutabilityAvailable(scope)) return null;
  const {region} = scope;
  const target = ecrTagMutabilityRepository(repository, region);
  if (!target) return null;
  const {registryId, repositoryName, repositoryArn} = target;
  const query = new URLSearchParams({region, registryId, repositoryName, repositoryArn});
  let descriptorAccount, latest, selection, writing = false, revision = 0;

  function guard(signal, epoch) {
    signal.throwIfAborted();
    if (epoch !== revision) throw failure('stale');
  }
  async function json(transport, path, options, media, signal, epoch, conditional = false) {
    guard(signal, epoch);
    let response;
    try {
      response = await transport(path, {...options, signal, credentials:'same-origin', mode:'same-origin', redirect:'error'});
    } catch {
      guard(signal, epoch);
      // A throwing transport has no verifiable private response/receipt.
      throw failure('unavailable');
    }
    guard(signal, epoch);
    if (response?.redirected === true) throw failure('invalid-response');
    const contentType = response?.headers?.get('content-type')?.split(';')[0].trim().toLowerCase();
    if (response?.status !== 200 || !response.ok) {
      let code;
      if (response?.status >= 400 && response.status < 500 && contentType === media) {
        try {
          const error = await response.json();
          if (conditional) code = error?.code;
          else code = typeof error?.__type === 'string' ? error.__type.split('#').at(-1) : undefined;
        } catch { /* No confirmed typed refusal. Never pass raw error bodies to UI. */ }
        guard(signal, epoch);
      }
      throw refusal(response?.status, code, conditional);
    }
    if (contentType !== media) throw failure('invalid-response');
    let value;
    try { value = await response.json(); } catch { guard(signal, epoch); throw failure('invalid-response'); }
    guard(signal, epoch);
    if (!object(value)) throw failure('invalid-response');
    return {value, response};
  }
  async function readNative(signal, epoch) {
    if (!descriptorAccount) {
      const {value} = await json(request, descriptorPath, {method:'GET'}, jsonMediaType, signal, epoch);
      guard(signal, epoch);
      descriptorAccount = ecrTagMutabilityDescriptor(value);
    }
    guard(signal, epoch);
    if (descriptorAccount !== registryId) throw failure('unavailable');
    const {value} = await json(request, '/', {method:'POST', headers:{
      'Content-Type':mediaType, 'X-Amz-Target':`${targetPrefix}.${describe}`, 'X-Simulator-Region':region,
    }, body:JSON.stringify({registryId, repositoryNames:[repositoryName]})}, mediaType, signal, epoch);
    return describeSnapshot(value, target, region);
  }
  async function conditionalSettings(method, signal, epoch, tag, desired) {
    const options = {method, cache:'no-store'};
    if (method === 'PUT') {
      // Fetch supplies the actual Origin. There is no application-selected
      // Origin/identity header and no native PutImageTagMutability request.
      options.headers = {'Content-Type':jsonMediaType, 'If-Match':tag};
      options.body = JSON.stringify({imageTagMutability:desired});
    }
    const {value, response} = await json(settingsRequest, settingsPath+'?'+query, options, jsonMediaType, signal, epoch, true);
    const etag = response.headers.get('etag');
    const keys = Object.keys(value).sort();
    if (response.headers.get('cache-control') !== 'no-store' || !etag || revisionTag.exec(etag)?.[0] !== etag ||
        keys.length !== receiptFields.length || !receiptFields.every((key, i) => key === keys[i]) ||
        value.region !== region || value.registryId !== registryId || value.repositoryName !== repositoryName ||
        value.repositoryArn !== repositoryArn || !ecrTagMutabilityModes.includes(value.imageTagMutability)) throw failure('invalid-response');
    return {mode:value.imageTagMutability, etag};
  }
  return {
    retire() { revision++; latest = null; selection = null; },
    discard(snapshot) { if (selection?.snapshot === snapshot) selection = null; },
    async read(signal) {
      if (writing) throw failure('busy');
      const epoch = ++revision;
      latest = null;
      selection = null;
      const current = await readNative(signal, epoch);
      guard(signal, epoch);
      return latest = current;
    },
    async openEdit(snapshot, signal) {
      if (writing) throw failure('busy');
      if (!snapshot || snapshot !== latest) throw failure('stale');
      if (!snapshot.editable) throw failure('unsupported');
      const epoch = ++revision;
      selection = null;
      const selected = await conditionalSettings('GET', signal, epoch);
      // The private version pins the current row beginning at its GET. The
      // separate native read checks connection to this displayed selection,
      // including the previously listed creation timestamp and current mode.
      const current = await readNative(signal, epoch);
      guard(signal, epoch);
      if (!current.editable || current.mode !== selected.mode) throw failure('changed');
      latest = current;
      selection = {snapshot:current, tag:selected.etag};
      return current;
    },
    async save(snapshot, desired, signal) {
      if (writing) throw failure('busy');
      const selected = selection;
      if (!snapshot || selected?.snapshot !== snapshot || latest !== snapshot) throw failure('stale');
      if (!snapshot.editable || !ecrTagMutabilityModes.includes(desired)) throw failure('unsupported');
      if (desired === snapshot.mode) throw failure('unchanged');
      const epoch = ++revision;
      latest = null;
      selection = null;  // one selected revision can be submitted only once
      writing = true;
      let accepted = false;
      try {
        const result = await conditionalSettings('PUT', signal, epoch, selected.tag, desired);
        accepted = true;
        guard(signal, epoch);
        if (result.mode !== desired || result.etag === selected.tag) throw failure('invalid-response');
        const saved = await readNative(signal, epoch);
        guard(signal, epoch);
        if (!saved.editable || saved.mode !== desired) throw failure('invalid-response');
        return latest = saved;
      } catch (error) {
        guard(signal, epoch);
        if (!accepted && ['denied','missing','read-only','stale-selection','refused'].includes(ecrTagMutabilityFailure(error))) throw error;
        // A write could have reached SQLite even when transport or readback
        // failed. Require a new explicit read/edit; never retry or fake success.
        throw failure('unconfirmed');
      } finally { writing = false; }
    },
  };
}
