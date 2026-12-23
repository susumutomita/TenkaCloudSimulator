// Pure helpers for the IVS channels panel. The simulator serves the IVS
// REST JSON API on POST /<Operation>. No ingest or playback server exists:
// channels never broadcast, and stream keys are shown masked.
export const ivsOperations = ['CreateChannel', 'ListChannels', 'GetChannel', 'DeleteChannel', 'ListStreamKeys', 'DeleteStreamKey', 'CreateStreamKey', 'GetStream'];
export const ivsPlaybackKeyOperations = ['ImportPlaybackKeyPair', 'GetPlaybackKeyPair', 'ListPlaybackKeyPairs', 'DeletePlaybackKeyPair'];
const channelArn = /^arn:aws:ivs:[a-z0-9-]+:[0-9]{12}:channel\/[A-Za-z0-9-]+$/;
const keyArn = /^arn:aws:ivs:[a-z0-9-]+:[0-9]{12}:stream-key\/[A-Za-z0-9-]+$/;
const playbackKeyArn = /^arn:aws:ivs:[a-z0-9-]+:[0-9]{12}:playback-key\/[A-Za-z0-9-]+$/;
export const ivsTypes = ['STANDARD', 'BASIC', 'ADVANCED_SD', 'ADVANCED_HD'];

export function ivsRequest(region, operation, input, signal) {
  if (!ivsOperations.includes(operation) && !ivsPlaybackKeyOperations.includes(operation)) throw Error('Unknown IVS operation.');
  return {path: '/' + operation, options: {method: 'POST', redirect: 'error', signal,
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'ivs', 'X-Simulator-Region': region},
    body: JSON.stringify(input)}};
}

// An empty body (a 204 from a delete) is an empty answer, never a parse error.
export async function ivsCall(request, region, operation, input, signal) {
  const {path, options} = ivsRequest(region, operation, input, signal);
  const response = await request(path, options);
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) {
    const code = String(response.headers?.get?.('x-amzn-errortype') || output.__type || '').split(':')[0];
    const error = Error(output.message || output.exceptionMessage || code || 'HTTP ' + response.status);
    error.status = response.status;
    error.code = code;
    throw error;
  }
  return output;
}

// Follows nextToken from a tokenless first page; a repeated token is an error
// and a list still continuing after maxPages is reported as truncated.
export async function ivsPages(request, region, operation, input, member, signal, maxPages = 20) {
  const items = [], seen = new Set();
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await ivsCall(request, region, operation, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Invalid ' + member + ' list.');
    items.push(...output[member]);
    token = output.nextToken;
    if (!token) return {items, truncated: false};
    if (seen.has(token)) throw Error('Repeated page token.');
    seen.add(token);
  }
  return {items, truncated: true};
}

export function ivsChannelRows(channels) {
  return channels.map(c => {
    if (!channelArn.test(c?.arn)) throw Error('Invalid channel entry.');
    return {arn: c.arn, id: c.arn.split('/').pop(), name: c.name || '', type: c.type || '', latency: c.latencyMode || '',
      authorized: c.authorized === true, recording: c.recordingConfigurationArn ? c.recordingConfigurationArn.split('/').pop() : ''};
  });
}

export function ivsKeyRows(keys) {
  return keys.map(k => {
    if (!keyArn.test(k?.arn)) throw Error('Invalid stream key entry.');
    return {arn: k.arn, id: k.arn.split('/').pop()};
  });
}

// Playback key pairs, from a list (no fingerprint) or from a single read.
export function ivsPlaybackKeyRows(keys) {
  return keys.map(k => {
    if (!playbackKeyArn.test(k?.arn)) throw Error('Invalid playback key entry.');
    return {arn: k.arn, id: k.arn.split('/').pop(), name: k.name || '', fingerprint: k.fingerprint || '',
      tags: Object.entries(k.tags || {}).map(([key, value]) => value ? key + '=' + value : key).join(', ')};
  });
}

// A pasted private key is refused here, so it never leaves the browser.
export function ivsImportInput({name, material}) {
  const trimmed = String(name || '').trim(), pem = String(material || '').trim();
  if (!/^[a-zA-Z0-9-_]{0,128}$/.test(trimmed)) throw Error('Key names contain up to 128 letters, numbers, hyphens and underscores.');
  if (/PRIVATE KEY/i.test(pem)) throw Error('This is a private key. Import the public key only.');
  if (!pem) throw Error('Paste a public key in PEM format.');
  return trimmed ? {name: trimmed, publicKeyMaterial: pem} : {publicKeyMaterial: pem};
}

// Shows the first characters of a stream key value and masks the rest.
export function ivsMask(value) {
  const text = String(value || '');
  return text.length <= 8 ? '•'.repeat(text.length) : text.slice(0, 8) + '•'.repeat(text.length - 8);
}

export function ivsCreateInput({name, type, latency, authorized}) {
  const trimmed = String(name || '').trim();
  if (!/^[a-zA-Z0-9-_]{0,128}$/.test(trimmed)) throw Error('Channel names contain up to 128 letters, numbers, hyphens and underscores.');
  if (!ivsTypes.includes(type)) throw Error('Unknown channel type.');
  const input = {type, latencyMode: latency === 'NORMAL' ? 'NORMAL' : 'LOW', authorized: authorized === true};
  if (trimmed) input.name = trimmed;
  return input;
}

// Reads a channel's stream state. ChannelNotBroadcasting (404) is the normal
// answer: no stream is ever live in the simulator.
export async function ivsStreamState(request, region, arn, signal) {
  try {
    await ivsCall(request, region, 'GetStream', {channelArn: arn}, signal);
    return 'LIVE';
  } catch (error) {
    if (error.code === 'ChannelNotBroadcasting') return 'OFFLINE';
    throw error;
  }
}

// latest() hands out a ticket per load; only the newest may apply its result.
export function latest() {
  let current = 0;
  return {begin: () => ++current, current: ticket => ticket === current};
}
