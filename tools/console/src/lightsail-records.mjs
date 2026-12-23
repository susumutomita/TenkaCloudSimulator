// Pure helpers for the Amazon Lightsail panel. The panel calls the same HTTP API as SDKs and Scalar.
export const NAME = /^\w[\w-]*\w$/;
export const MIN_GB = 8;
export const MAX_GB = 16000;
const MAX_PAGES = 40;

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Lightsail response.');
  return value;
}

export function errorText(status, body) {
  return body.message || body.Message || 'HTTP ' + status;
}

export function validName(value) {
  return NAME.test(String(value || '').trim());
}

export function validSize(value) {
  const n = Number(value);
  return Number.isInteger(n) && n >= MIN_GB && n <= MAX_GB;
}

/** The first Availability Zone letter is the simulator's default for the Region. */
export function defaultZone(region) {
  return region + 'a';
}

export function diskInput(name, zone, size) {
  return {diskName: String(name).trim(), availabilityZone: String(zone).trim(), sizeInGb: Number(size)};
}

export function instanceInput(name, zone, blueprint, bundle) {
  return {instanceNames: [String(name).trim()], availabilityZone: String(zone).trim(), blueprintId: blueprint, bundleId: bundle};
}

/**
 * Read every page of a list operation. The first request carries no token, each
 * later one carries the token the previous page returned; a token that repeats
 * or more than MAX_PAGES pages end the read with an error instead of looping.
 */
export async function collect(call, operation, member) {
  const items = [];
  const seen = new Set();
  let token = '';
  for (let pages = 0; pages < MAX_PAGES; pages++) {
    const page = await call(operation, token ? {pageToken: token} : {});
    if (Array.isArray(page[member])) items.push(...page[member]);
    token = page.nextPageToken || '';
    if (!token) return items;
    if (seen.has(token)) throw Error('The page token repeated.');
    seen.add(token);
  }
  throw Error('The list has more than ' + MAX_PAGES + ' pages.');
}

export function diskRows(disks) {
  return disks.map(d => ({name: d.name, size: d.sizeInGb, zone: d.location?.availabilityZone || '', state: d.state || '', attached: d.attachedTo || ''}));
}

export function addressRows(ips) {
  return ips.map(i => ({name: i.name, address: i.ipAddress || '', attached: i.attachedTo || ''}));
}

export function instanceRows(instances) {
  return instances.map(i => ({name: i.name, state: i.state?.name || '', blueprint: i.blueprintName || '', bundle: i.bundleId || '',
    zone: i.location?.availabilityZone || '', address: i.publicIpAddress || ''}));
}
