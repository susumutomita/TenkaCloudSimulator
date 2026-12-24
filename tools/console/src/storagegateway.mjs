// Pure helpers for the AWS Storage Gateway panel. The panel calls the same JSON API as SDKs and Scalar.

export const GIB = 1024 ** 3;

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Storage Gateway response.');
  return value;
}

/** Error text of a failure, with the ErrorCode the service names. */
export function errorText(status, body) {
  const text = body.message || body.Message || 'HTTP ' + status;
  const code = body.error && body.error.errorCode;
  return code ? text + ' (' + code + ')' : text;
}

/** The request of one operation, signed for the console's Region. */
export function operationRequest(operation, region, input) {
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': 'StorageGateway_20130630.' + operation, 'X-Simulator-Region': region}, body: JSON.stringify(input || {})}};
}

/** The appliance endpoint that issues an activation key for a Region. */
export function activationPath(region) {
  return '/_simulator/v1/storagegateway/activation?activationRegion=' + encodeURIComponent(region);
}

/** The activation key of the URL the appliance redirected to, or ''. */
export function activationKeyFrom(url) {
  try {
    return new URL(url, 'http://local').searchParams.get('activationKey') || '';
  } catch {
    return '';
  }
}

/**
 * Read every page of a marker-paged list: no marker first, then each returned marker
 * (Marker, or NextMarker for ListFileShares). A repeated marker or more than 40 pages is an error.
 */
export async function collect(call, operation, input, member) {
  const items = [];
  const seen = new Set();
  let marker;
  for (let page = 0; page < 40; page++) {
    const body = await call(operation, marker ? {...input, Marker: marker} : {...input});
    items.push(...(body[member] || []));
    marker = operation === 'ListFileShares' ? body.NextMarker : body.Marker;
    if (!marker) return items;
    if (seen.has(marker)) throw Error('The service repeated a page marker.');
    seen.add(marker);
  }
  throw Error('The list has more than 40 pages.');
}

/** The simulator's list of open local ports. It is not an AWS API. */
export const PORTS_PATH = '/_simulator/v1/local-ports';

/** The command that mounts a file share, or '' while it has no port or when its path would need quoting in a shell. */
export function mountCommand(share, ports) {
  const open = ports.find(p => p.protocol === 'nfs' && p.resource === share.FileShareARN);
  if (!open || !/^\/[A-Za-z0-9._-]+$/.test(share.Path || '')) return '';
  return `sudo mount -t nfs -o vers=3,proto=tcp,mountproto=tcp,port=${open.port},mountport=${open.port},nolock,hard ${open.address}:${share.Path} /mnt/share`;
}

/** Split a list into batches, for DescribeNFSFileShares (at most 10 ARNs). */
export function batches(list, size) {
  const out = [];
  for (let i = 0; i < list.length; i += size) out.push(list.slice(i, i + size));
  return out;
}

export function gatewayRows(gateways) {
  return gateways.map(g => ({arn: g.GatewayARN, id: g.GatewayId, name: g.GatewayName || '', type: g.GatewayType || ''}));
}

export function stateType(state) {
  if (state === 'RUNNING' || state === 'AVAILABLE' || state === 'ATTACHED') return 'success';
  if (state === 'SHUTDOWN') return 'stopped';
  return state ? 'info' : 'pending';
}

export function sizeGiB(bytes) {
  return typeof bytes === 'number' ? Math.round(bytes / GIB) : '';
}

/** A whole number of GiB between min and max, as bytes; NaN when the text is not one. */
export function bytesOfGiB(text, min, max) {
  const value = String(text).trim();
  if (!/^[0-9]+$/.test(value)) return NaN;
  const gib = Number(value);
  return gib >= min && gib <= max ? gib * GIB : NaN;
}

/** Disk IDs that are not yet allocated. */
export function freeDisks(disks) {
  return disks.filter(d => !d.DiskAllocationType).map(d => d.DiskId);
}

/** Barcodes are 5 to 16 of A-Z and 0-9, as the model requires. */
export function validBarcode(text) {
  return /^[A-Z0-9]{5,16}$/.test(text);
}

/** iSCSI target names are 1 to 200 of a-z, 0-9, -, . and ;. */
export function validTarget(text) {
  return /^[-.;a-z0-9]{1,200}$/.test(text);
}

export function clientToken() {
  return 'console-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
}

/**
 * Track the current selection. begin() returns a ticket; current(ticket) is true only while no later
 * begin() happened, so a response for an older selection is dropped.
 */
export function selectionGuard() {
  let latest = 0;
  return {
    begin() { latest += 1; return latest; },
    current(ticket) { return ticket === latest; },
  };
}
