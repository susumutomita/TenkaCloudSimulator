// Pure helpers of the AWS Elemental MediaTailor playback panel. The panel
// sends the same REST requests an SDK sends, and opens playback sessions on
// the endpoint prefixes the configuration returns.

export const mtPageLimit = 50;
export const mtOperations = ['ListPlaybackConfigurations', 'GetPlaybackConfiguration'];
export const mtEndpointBase = '/_simulator/providers/aws';

function headers(region, json) {
  return {'X-Simulator-Service': 'mediatailor', 'X-Simulator-Region': region, ...(json && {'Content-Type': 'application/json'})};
}

async function parse(response) {
  const text = await response.text();
  let body = null;
  try { body = text ? JSON.parse(text) : null; } catch { body = null; }
  return {text, body};
}

// mtList reads every page of ListPlaybackConfigurations. A list that still
// has a token after mtPageLimit pages is reported as truncated.
export async function mtList(request, region, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < mtPageLimit; page += 1) {
    const query = new URLSearchParams({MaxResults: '100', ...(token && {NextToken: token})});
    const response = await request('/playbackConfigurations?' + query, {method: 'GET', redirect: 'error', headers: headers(region), signal});
    const {body} = await parse(response);
    if (!response.ok) throw Error(body?.Message || body?.message || 'MediaTailor returned HTTP ' + response.status + '.');
    if (!Array.isArray(body?.Items)) throw Error('Invalid MediaTailor response: Items is missing.');
    items.push(...body.Items);
    token = body.NextToken || '';
    if (!token) return {rows: mtRows(items), truncated: false};
  }
  return {rows: mtRows(items), truncated: true};
}

export function mtRows(items) {
  return items.map(item => {
    if (typeof item?.Name !== 'string' || typeof item?.PlaybackConfigurationArn !== 'string') throw Error('Invalid playback configuration.');
    return {name: item.Name, arn: item.PlaybackConfigurationArn, origin: item.VideoContentSourceUrl || '',
      hls: item.HlsConfiguration?.ManifestEndpointPrefix || '', session: item.SessionInitializationEndpointPrefix || ''};
  });
}

// mtLocalPath turns an endpoint prefix the simulator returned into the path
// the console request function takes. Anything else is refused.
export function mtLocalPath(prefix) {
  if (typeof prefix !== 'string' || !prefix.startsWith(mtEndpointBase + '/v1/')) throw Error('The configuration has no local playback endpoint.');
  return prefix.slice(mtEndpointBase.length);
}

// mtAssetPath checks the asset path a player appends to a prefix.
export function mtAssetPath(asset) {
  const value = String(asset || '').trim();
  if (!value.endsWith('.m3u8') || value.startsWith('/') || value.split('/').some(part => part === '' || part === '.' || part === '..')) {
    throw Error('Enter a relative HLS manifest path such as index.m3u8.');
  }
  return value.split('/').map(encodeURIComponent).join('/');
}

// mtSessionManifest reports whether a URL is a session manifest of this
// simulator: same origin, under the local endpoint prefix.
export function mtSessionManifest(address, origin) {
  let parsed;
  try { parsed = new URL(address, origin); } catch { return false; }
  return parsed.origin === origin && parsed.pathname.startsWith(mtEndpointBase + '/v1/manifest/');
}

// mtPlay starts a server-side session on the HLS prefix and returns the
// rewritten playlist. A media playlist asset answers with a redirect to its
// session manifest; the panel follows only a redirect to such a manifest of
// this simulator, so reloads would reuse that session.
export async function mtPlay(request, region, row, asset, signal, origin = globalThis.location?.origin) {
  const path = mtLocalPath(row.hls) + mtAssetPath(asset);
  const response = await request(path, {method: 'GET', redirect: 'follow', headers: headers(region), signal});
  if (response.redirected && !mtSessionManifest(response.url, origin)) {
    throw Error('MediaTailor redirected playback away from a local session manifest.');
  }
  const {text, body} = await parse(response);
  if (!response.ok) throw Error(body?.message || 'MediaTailor returned HTTP ' + response.status + '.');
  return text;
}

// mtInitialize starts a client-side session and returns its URLs.
export async function mtInitialize(request, region, row, asset, signal) {
  const path = mtLocalPath(row.session) + mtAssetPath(asset);
  const response = await request(path, {method: 'POST', redirect: 'error', headers: headers(region, true), body: JSON.stringify({reportingMode: 'client'}), signal});
  const {body} = await parse(response);
  if (!response.ok) throw Error(body?.message || 'MediaTailor returned HTTP ' + response.status + '.');
  if (typeof body?.manifestUrl !== 'string') throw Error('Invalid MediaTailor response: manifestUrl is missing.');
  return {manifestUrl: body.manifestUrl, trackingUrl: body.trackingUrl || ''};
}

export const mtKeep = (rows, chosen) => rows.some(row => row.name === chosen) ? chosen : rows[0]?.name || '';

export const mtErrorSources = ['configurations', 'playback'];

export function mtErrorState(errors, source, message) {
  if (!mtErrorSources.includes(source)) throw Error('Unknown error source ' + source + '.');
  const next = {...errors};
  if (message) next[source] = message;
  else delete next[source];
  return next;
}

export function mtErrorMessages(errors) {
  const labels = {configurations: ['Playback configurations', '再生設定'], playback: ['Playback', '再生']};
  return mtErrorSources.filter(source => errors[source]).map(source => ({source, label: labels[source], message: errors[source]}));
}
