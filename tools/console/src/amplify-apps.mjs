// A bounded read-only projection of the saved regional Amplify app inventory.
// https://docs.aws.amazon.com/amplify/latest/APIReference/API_ListApps.html
// https://docs.aws.amazon.com/amplify/latest/APIReference/API_GetApp.html
export const AMPLIFY_APPS_PRODUCT = Object.freeze({id:'amplify',label:'AWS Amplify',category:'frontend'});
const {id:model,label:title} = AMPLIFY_APPS_PRODUCT;
const route = '#/amplify', descriptors = '/_simulator/v1/catalog/aws', apps = '/apps';
const regions = new Set(['us-east-1','us-west-2','ap-northeast-1','eu-west-1']);
const aliases = new Set(['amplify','aws amplify','amplify hosting','aws amplify hosting','アンプリファイ','amplify ホスティング']);
const platforms = new Set(['WEB','WEB_DYNAMIC','WEB_COMPUTE']);
const listOp = 'ListApps', getOp = 'GetApp', owner = 'simulator-admin';
const modelFile = 'botocore/data/amplify/2017-07-25/service-2.json';
const modelSHA = '602c55d9c517a1233f2fb956013b3b38b3ffeae4d9063f189a847364719b08a5';
const pageSize = 10, appLimit = 25;
const descriptorLimit = 16 * 1024 * 1024, appBodyLimit = 2 * 1024 * 1024;
const record = value => !!value && typeof value === 'object' && !Array.isArray(value);
const visibleName = value => typeof value === 'string' && value.length > 0 && value.length <= 510 && [...value].length <= 255;
const validID = value => typeof value === 'string' && /^d[a-z0-9]{1,19}$/.exec(value)?.[0] === value;
const timestamp = value => Number.isFinite(value) && value >= 0 && value <= 8.64e12;

function fail(kind) { return Object.assign(new Error('Amplify app read: ' + kind), {kind}); }
function refusal(status) { return fail(status === 401 || status === 403 ? 'denied' : status === 404 ? 'missing' : 'unavailable'); }

export function amplifyAppsAlias(query) {
  return typeof query === 'string' && aliases.has(query.normalize('NFKC').trim().toLowerCase());
}
export function amplifyAppsHref(region) {
  return regions.has(region) ? route + '?region=' + region : null;
}
// undefined means an unrelated route; null means an explicit, invalid Amplify link.
export function amplifyAppsRoute(hash) {
  if (typeof hash !== 'string') return undefined;
  const split = hash.indexOf('?'), path = split < 0 ? hash : hash.slice(0, split);
  if (path !== route) return path.startsWith(route + '/') ? null : undefined;
  const region = new URLSearchParams(split < 0 ? '' : hash.slice(split + 1)).get('region');
  return amplifyAppsHref(region) === hash ? {region} : null;
}

function numericLoopback(origin) {
  try {
    const url = new URL(origin);
    return url.origin === origin && (url.protocol === 'http:' || url.protocol === 'https:') &&
      (url.hostname === '127.0.0.1' || url.hostname === '[::1]');
  } catch { return false; }
}
function single(list,key,value) {
  const hits = Array.isArray(list) ? list.filter(item => item?.[key] === value) : [];
  return hits.length === 1 ? hits[0] : null;
}
function advertised(capabilities) {
  const catalog = capabilities?.services?.catalog, entry = single(catalog?.services,'model',model);
  return catalog?.descriptors === descriptors && entry?.title === title && entry.serviceId === 'Amplify' &&
    entry.protocol === 'rest-json' && Number.isSafeInteger(entry.operations) && entry.operations >= 2 ? entry : null;
}
// This is intentionally narrower than the generic Catalog; native permission
// evaluation and the existing request callback are still authoritative.
export function amplifyAppsAvailable(capabilities,authenticationRequired,region,principal,origin = globalThis.location?.origin) {
  return authenticationRequired === true && numericLoopback(origin) && capabilities?.identitySelection === true &&
    (capabilities.principal === '' || capabilities.principal === owner) && capabilities.consoleScope == null &&
    principal === owner && regions.has(region) && Array.isArray(capabilities.regions) &&
    capabilities.regions.includes(region) && !!advertised(capabilities);
}

function isGet(op,name,uri) {
  return op?.name === name && op.method === 'GET' && op.uri === uri && op.parent === undefined &&
    op.fixed === undefined && Array.isArray(op.members);
}
function matchingField(op,name,location,type) {
  const field = single(op.members,'name',name);
  return field?.location === location && field.locationName === name && field.type === type ? field : null;
}
export function amplifyAppsDescriptor(payload,capabilities) {
  const summary = advertised(capabilities), source = single(payload?.services,'model',model), pin = source?.source;
  if (!summary || source?.title !== title || source.serviceId !== 'Amplify' || source.protocol !== 'rest-json' ||
      source.apiVersion !== '2017-07-25' || source.jsonVersion !== '1.1' || source.signingName !== model ||
      source.iamPrefix !== model || (source.global !== undefined && source.global !== false) ||
      typeof source.account !== 'string' || source.account.length !== 12 || /[^0-9]/u.test(source.account) ||
      pin?.package !== 'botocore' || pin.version !== '1.41.6' || pin.file !== modelFile || pin.sha256 !== modelSHA ||
      !Array.isArray(source.operations) || source.operations.length !== summary.operations ||
      source.operations.some(op => typeof op !== 'string') || new Set(source.operations).size !== source.operations.length ||
      ![listOp,getOp].every(op => source.operations.includes(op))) return null;
  const app = single(source.resources,'kind','app'), list = app?.operations?.list, get = app?.operations?.read;
  if (!app || app.parent !== undefined || app.limit !== appLimit || app.nameWire !== 'name' ||
      app.idWire !== 'appId' || app.arnWire !== 'appArn' || !isGet(list,listOp,apps) || list.members.length !== 2 ||
      list.items !== 'apps' || list.itemId !== 'appId' || list.itemArn !== 'appArn' || list.itemName !== 'name' ||
      list.inputToken !== 'nextToken' || list.outputToken !== 'nextToken' ||
      !isGet(get,getOp,apps+'/{appId}') || get.members.length !== 1 || get.wrapper !== 'app' ||
      get.lookup !== 'appId' || get.lookupKey !== 'id') return null;
  const page = matchingField(list,'maxResults','querystring','integer');
  const cursor = matchingField(list,'nextToken','querystring','string');
  const id = matchingField(get,'appId','uri','string');
  if (page?.min !== 0 || page.max !== 100 || page.required || cursor?.max !== 2000 || cursor.required ||
      id?.required !== true || id.min !== 1 || id.max !== 20 || id.pattern !== 'd[a-z0-9]+') return null;
  return {account:source.account};
}

function projectApp(raw,region,account) {
  if (!record(raw) || !validID(raw.appId) || raw.appArn !== 'arn:aws:amplify:' + region + ':' + account + ':apps/' + raw.appId ||
      !visibleName(raw.name) || !platforms.has(raw.platform) || !timestamp(raw.createTime) || !timestamp(raw.updateTime) ||
      typeof raw.enableBranchAutoBuild !== 'boolean') throw fail('malformed');
  // Do not copy environment variables, authorization settings, repository,
  // build specs, URLs, tags, or arbitrary provider response fields to the view.
  return Object.freeze({id:raw.appId, arn:raw.appArn, name:raw.name, platform:raw.platform, createdAt:raw.createTime,
    updatedAt:raw.updateTime, branchAutoBuild:raw.enableBranchAutoBuild});
}

async function readBody(response,max,signal) {
  const reader = response.body?.getReader();
  if (!reader) throw fail('malformed');
  const decoder = new TextDecoder('utf-8',{fatal:true}), parts = [];
  let bytes = 0;
  try {
    for (;;) {
      const {done,value} = await reader.read();
      signal.throwIfAborted();
      if (done) break;
      bytes += value.byteLength;
      if (bytes > max) throw fail('malformed');
      parts.push(decoder.decode(value,{stream:true}));
    }
    parts.push(decoder.decode());
    return parts.join('');
  } catch {
    void reader.cancel().catch(()=>{});
    signal.throwIfAborted();
    throw fail('malformed');
  } finally { reader.releaseLock(); }
}

export function amplifyAppsClient({request,capabilities,authenticationRequired,region,principal,origin} = {}) {
  if (typeof request !== 'function' || !amplifyAppsAvailable(capabilities,authenticationRequired,region,principal,origin)) return null;
  let generation = 0, detailSequence = 0, listed = new WeakSet(), account;
  async function read(path,native,max,signal) {
    signal.throwIfAborted();
    let response;
    try {
      response = await request(path,{method:'GET', credentials:'same-origin', mode:'same-origin', redirect:'error', cache:'no-store',
        ...(native && {headers:{'X-Simulator-Service':model,'X-Simulator-Region':region}}),signal});
    } catch (cause) {
      signal.throwIfAborted();
      throw refusal(Number(/^(401|403|404):/.exec(cause?.message ?? '')?.[1]));
    }
    signal.throwIfAborted();
    if (response?.redirected || response?.status !== 200 || !response.ok) throw refusal(response?.redirected ? 0 : response?.status);
    if (response.headers.get('content-type')?.split(';')[0].trim().toLowerCase() !== 'application/json') throw fail('malformed');
    const length = Number(response.headers.get('content-length') ?? 0);
    if (!Number.isSafeInteger(length) || length < 0 || length > max) throw fail('malformed');
    const body = await readBody(response,max,signal);
    signal.throwIfAborted();
    let value;
    try { value = JSON.parse(body); } catch { throw fail('malformed'); }
    if (!record(value)) throw fail('malformed');
    return value;
  }
  function current(revision,signal,detail) {
    signal.throwIfAborted();
    if (revision !== generation || (detail !== undefined && detail !== detailSequence)) throw fail('stale');
  }
  return {
    async list(signal = new AbortController().signal) {
      signal.throwIfAborted();
      const revision = ++generation;
      listed = new WeakSet(); account = undefined;
      const descriptor = await read(descriptors,false,descriptorLimit,signal);
      current(revision,signal);
      const scope = amplifyAppsDescriptor(descriptor,capabilities);
      if (!scope) throw fail('unavailable');
      const rows = [], ids = new Set(), tokens = new Set();
      let cursor;
      for (let i=0;i<Math.ceil(appLimit/pageSize);i++) {
        const query = new URLSearchParams({maxResults:String(pageSize)});
        if (cursor) query.set('nextToken',cursor);
        const result = await read(apps + '?' + query,true,appBodyLimit,signal);
        current(revision,signal);
        if (!Array.isArray(result.apps) || result.apps.length > pageSize ||
            rows.length + result.apps.length > appLimit || (cursor && !result.apps.length)) throw fail('malformed');
        for (const raw of result.apps) {
          const item = projectApp(raw,region,scope.account);
          if (ids.has(item.id)) throw fail('malformed');
          rows.push(item); ids.add(item.id);
        }
        cursor = result.nextToken;
        if (cursor === undefined) break;
        if (typeof cursor !== 'string' || cursor.length < 1 || cursor.length > 2000 ||
            !result.apps.length || tokens.has(cursor)) throw fail('malformed');
        tokens.add(cursor);
      }
      if (cursor !== undefined) throw fail('malformed');
      current(revision,signal);
      listed = new WeakSet(rows); account = scope.account;
      return rows;
    },
    async detail(selected,signal = new AbortController().signal) {
      signal.throwIfAborted();
      if (!account || !listed.has(selected)) throw fail('stale');
      const revision = generation, sequence = ++detailSequence, selectedAccount = account;
      const result = await read(apps + '/' + selected.id,true,appBodyLimit,signal);
      current(revision,signal,sequence);
      const item = projectApp(result.app,region,selectedAccount);
      if (item.arn !== selected.arn || item.createdAt !== selected.createdAt) throw fail('stale');
      return item;
    }
  };
}
