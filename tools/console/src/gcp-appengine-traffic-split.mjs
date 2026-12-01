// Only the existing authenticated local App Engine Admin v1 path.
const endpoint = '/_simulator/providers/gcp/appengine/';
const methods = ['apps.services.get', 'apps.services.patch', 'apps.services.versions.list'];
export const shardMethods = ['IP', 'COOKIE', 'RANDOM'];
const invalidReply = () => new Error('Invalid local App Engine traffic-split response.');
const own = (value, name) => Object.hasOwn(value, name);
const record = value => !!value && typeof value === 'object' && !Array.isArray(value);
const validID = value => typeof value === 'string' && !/[^a-z0-9-]/.test(value)
  && /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(value);
const serviceID = value => validID(value) && !value.includes('-dot-');
const versionID = value => serviceID(value) && value !== 'default' && value !== 'latest' && !value.startsWith('ah-');

function versionInventory(name, versions) {
  if (!Array.isArray(versions) || versions.length > 20) return null;
  const eligible = new Map();
  for (const version of versions) {
    const versionKey = version?.id;
    if (!versionID(versionKey) || version.name !== name + '/versions/' + versionKey || eligible.has(versionKey)
        || version.runtime !== 'python312' || version.env !== 'standard'
        || !['SERVING', 'STOPPED'].includes(version.servingStatus)) return null;
    eligible.set(versionKey, version.servingStatus === 'SERVING');
  }
  return eligible;
}

// Bind the editor to the actual service and a complete BASIC native version list.
export function trafficSplitScope(capability, service, versions) {
  const project = capability?.project, id = service?.id;
  if (capability?.endpoint !== endpoint || !validID(project) || !serviceID(id)
      || !Array.isArray(capability.methods) || !methods.every(m => capability.methods.includes(m))) return null;
  const name = 'apps/' + project + '/services/' + id;
  if (service.name !== name) return null;
  const eligible = versionInventory(name, versions);
  if (!eligible) return null;
  if ([...eligible.values()].filter(Boolean).length < 2) return null;
  return {project, service: id, name, path: endpoint + 'v1/' + name,
    versions: [...eligible.entries()].sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)};
}

function nativeSplit(value, scope) {
  if (!record(value) || !record(value.allocations)) throw invalidReply();
  const shardBy = own(value, 'shardBy') ? value.shardBy : 'IP';
  if (!shardMethods.includes(shardBy)) throw invalidReply();
  const entries = Object.entries(value.allocations), allowed = new Map(scope.versions);
  if (!entries.length || entries.length > allowed.size) throw invalidReply();
  const shares = new Map();
  for (const [id, fraction] of entries) {
    if (!allowed.has(id) || typeof fraction !== 'number' || !Number.isFinite(fraction)) throw invalidReply();
    const scaled = fraction * 1000, units = Math.round(scaled);
    if (units < 1 || units > 1000 || Math.abs(units - scaled) > 1e-6 || (shardBy === 'IP' && units % 10)) {
      throw invalidReply();
    }
    shares.set(id, units);
  }
  if ([...shares.values()].reduce((sum, n) => sum + n, 0) !== 1000) throw invalidReply();
  return {shardBy, shares};
}

function serviceSplit(reply, scope) {
  if (!record(reply) || reply.name !== scope.name || reply.id !== scope.service) throw invalidReply();
  return nativeSplit(reply.split, scope);
}

export function splitMatches(a, b) {
  return a.shardBy === b.shardBy && a.shares.size === b.shares.size
    && [...a.shares].every(([id, value]) => b.shares.get(id) === value);
}

export function splitDraft(saved, scope) {
  return {shardBy: saved.shardBy, percents: Object.fromEntries(
    scope.versions.map(([id]) => [id, String((saved.shares.get(id) ?? 0) / 10)]))};
}

export function splitPlan(draft, scope) {
  const {shardBy, percents} = draft ?? {};
  if (!shardMethods.includes(shardBy) || !record(percents)
      || Object.keys(percents).length !== scope.versions.length) return null;
  const shares = new Map();
  let total = 0;
  for (const [id, serving] of scope.versions) {
    const percent = own(percents, id) && percents[id];
    const value = typeof percent === 'string' && /^(\d{1,3})(?:\.(\d))?$/.exec(percent);
    if (!value || value[0] !== percent) return null;
    const units = Number(value[1]) * 10 + Number(value[2] || '0');
    if (units > 1000 || (!serving && units > 0) || (shardBy === 'IP' && units % 10)) return null;
    if (units) shares.set(id, units);
    total += units;
  }
  return total === 1000 ? {shardBy, shares} : null;
}

async function json(request, path, options) {
  options.signal?.throwIfAborted();
  const response = await request(path, {...options, credentials: 'same-origin', redirect: 'error', cache: 'no-store'});
  if (response.status !== 200) throw invalidReply();
  const value = await response.json();
  options.signal?.throwIfAborted();
  return value;
}

export async function readServiceSplit(request, scope, signal) {
  return serviceSplit(await json(request, scope.path, {method: 'GET', signal}), scope);
}

export async function eligibleSplitVersions(request, scope, plan, signal) {
  const page = await json(request, scope.path + '/versions?pageSize=100', {method: 'GET', signal});
  const versions = page && !page.nextPageToken && versionInventory(scope.name, page.versions);
  if (!versions) throw invalidReply();
  return [...plan.shares.keys()].every(id => versions.get(id) === true);
}

export async function writeServiceSplit(request, scope, plan, signal) {
  const response = await json(request, scope.path + '?updateMask=split', {
    method: 'PATCH', signal, headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({split: {shardBy: plan.shardBy, allocations: Object.fromEntries(
      [...plan.shares].map(([id, units]) => [id, units / 1000]))}}),
  });
  const prefix = 'apps/' + scope.project + '/operations/';
  if (!record(response) || typeof response.name !== 'string' || !response.name.startsWith(prefix)
      || !/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(response.name.slice(prefix.length))
      || response.name.length !== prefix.length + 36 || response.done !== true || own(response, 'error')
      || response.metadata?.method !== 'google.appengine.v1.Services.UpdateService'
      || response.metadata?.target !== scope.name || response.response?.['@type'] !== 'type.googleapis.com/google.appengine.v1.Service'
      || !splitMatches(serviceSplit(response.response, scope), plan)) {
    throw invalidReply();
  }
}
