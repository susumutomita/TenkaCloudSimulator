// Pure helpers for the AWS IoT SiteWise assets panel. The panel sends the same
// rest-json requests an SDK sends and shows what they return. Nothing here
// runs or reaches a service.

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

export function swRequest(region, path) {
  return {path, options: {method: 'GET', redirect: 'error', headers: {'X-Simulator-Service': 'iotsitewise', 'X-Simulator-Region': region}}};
}

/** Parse a response body; an empty body is an empty object, never an error. */
export function swParse(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected AWS IoT SiteWise response.');
  return value;
}

/** Send one GET; a failure throws the service's error code and message. */
export async function swCall(request, region, path, signal) {
  const {options} = swRequest(region, path);
  const response = await request(path, {...options, signal});
  const body = swParse(await response.text());
  if (!response.ok) {
    const code = String(response.headers?.get?.('x-amzn-errortype') || body.__type || '').split(':')[0].split('#').pop();
    throw Error((code ? code + ': ' : '') + (body.message || body.Message || 'HTTP ' + response.status));
  }
  return body;
}

function withToken(path, token) {
  if (!token) return path;
  return path + (path.includes('?') ? '&' : '?') + 'nextToken=' + encodeURIComponent(token);
}

/**
 * Read every page of a list operation: the first request carries no token
 * and each later one the token the previous page returned. A repeated token
 * would loop forever and is refused.
 */
export async function swListAll(request, region, path, member, signal) {
  const items = [], seen = new Set();
  let token = '';
  do {
    const page = await swCall(request, region, withToken(path, token), signal);
    if (!Array.isArray(page[member])) throw Error('Invalid AWS IoT SiteWise list response.');
    items.push(...page[member]);
    token = typeof page.nextToken === 'string' ? page.nextToken : '';
    if (token && seen.has(token)) throw Error('AWS IoT SiteWise returned the same nextToken twice.');
    seen.add(token);
  } while (token);
  return items;
}

/** Timestamps arrive as epoch seconds. */
export function swTime(value) {
  return typeof value === 'number' && Number.isFinite(value) ? new Date(Math.round(value * 1000)).toISOString() : '';
}

export function swModelRows(summaries) {
  return summaries.map(m => ({id: String(m?.id || ''), name: String(m?.name || ''), status: String(m?.status?.state || ''), created: swTime(m?.creationDate)}));
}

export function swAssetRows(summaries) {
  return summaries.map(a => ({id: String(a?.id || ''), name: String(a?.name || ''), status: String(a?.status?.state || ''), created: swTime(a?.creationDate)}));
}

/** The text of a Variant: one of its typed members, or the null type. */
export function swValueText(value) {
  if (!value || typeof value !== 'object') return '';
  for (const member of ['stringValue', 'integerValue', 'doubleValue', 'booleanValue']) {
    if (member in value) return String(value[member]);
  }
  if (value.nullValue) return 'null (' + String(value.nullValue.valueType || '') + ')';
  return '';
}

export function swPropertyRows(asset, latest) {
  const properties = Array.isArray(asset?.assetProperties) ? asset.assetProperties : [];
  return properties.map(p => {
    const point = latest[p.id];
    const time = point?.timestamp ? swTime(point.timestamp.timeInSeconds + (point.timestamp.offsetInNanos || 0) / 1e9) : '';
    return {id: String(p.id), name: String(p.name || ''), dataType: String(p.dataType || ''), unit: String(p.unit || ''),
      value: point ? swValueText(point.value) : '', quality: point ? String(point.quality || 'GOOD') : '', time};
  });
}

/** Read an asset and the current value of each of its properties. */
export async function swAssetDetail(request, region, assetId, signal) {
  if (!uuid.test(assetId)) throw Error('Invalid asset ID.');
  const asset = await swCall(request, region, '/assets/' + assetId, signal);
  const latest = {};
  for (const p of Array.isArray(asset.assetProperties) ? asset.assetProperties : []) {
    const out = await swCall(request, region, '/properties/latest?assetId=' + assetId + '&propertyId=' + encodeURIComponent(p.id), signal);
    if (out.propertyValue) latest[p.id] = out.propertyValue;
  }
  return {asset, rows: swPropertyRows(asset, latest)};
}

export function swStatusType(state) {
  if (state === 'ACTIVE') return 'success';
  if (state === 'FAILED') return 'error';
  return state ? 'in-progress' : 'pending';
}

/**
 * A loader that keeps only the newest request of one section: starting a
 * load aborts the one in flight, and a result or failure of an older load
 * is dropped even when it arrives last.
 */
export function swLatestLoader() {
  let current = null;
  return {
    async run(load, apply, fail) {
      current?.abort();
      const controller = new AbortController();
      current = controller;
      try {
        const value = await load(controller.signal);
        if (current === controller) apply(value);
      } catch (error) {
        if (current === controller) fail(error);
      }
    },
    abort() {current?.abort(); current = null;},
  };
}
