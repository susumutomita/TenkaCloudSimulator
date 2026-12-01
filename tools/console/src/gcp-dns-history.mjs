// Local projection of Cloud DNS v1 changes.list. Only the configured project
// and the immutable numeric ID of the selected zone may enter this path.
// https://docs.cloud.google.com/dns/docs/reference/rest/v1/changes/list
const projectName = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const resourceID = /^[1-9][0-9]{0,18}$/;
const utcTime = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/;
const pageSize = 10;
const allowedType = new Set(['A','AAAA','CNAME','MX','NS','PTR','SRV','TXT']);
const isAbsolute = value => typeof value === 'string' && value.length <= 253 && value.endsWith('.') &&
  value.slice(0, -1).split('.').every(label => /^[a-z0-9_][a-z0-9_-]{0,62}$/.test(label) && !label.endsWith('-'));
const validCursor = value => typeof value === 'string' && value.length <= 4096;
const validRecord = (record, domain) => record?.kind === 'dns#resourceRecordSet' && isAbsolute(record.name) &&
  (record.name === domain || record.name.endsWith('.' + domain)) && allowedType.has(record.type) &&
  Number.isSafeInteger(record.ttl) && record.ttl >= 0 && record.ttl <= 2147483647 &&
  Array.isArray(record.rrdatas) && record.rrdatas.length > 0 && record.rrdatas.length <= 32 &&
  record.rrdatas.every(value => typeof value === 'string' && value.length > 0 && value.length <= 1024);

export class DNSHistoryError extends Error {
  constructor(code) { super(code); this.code = code; }
}

export async function readDNSHistory(request, project, zone, cursor = '', signal) {
  if (typeof project !== 'string' || !projectName.test(project) ||
      typeof zone?.id !== 'string' || !resourceID.test(zone.id) || !isAbsolute(zone.dnsName)) {
    throw new DNSHistoryError('scope');
  }
  if (!validCursor(cursor)) throw new DNSHistoryError('page');
  signal?.throwIfAborted();
  const path = '/_simulator/providers/gcp/dns/v1/projects/' + project + '/managedZones/' + zone.id + '/changes';
  const query = new URLSearchParams({maxResults: String(pageSize), sortBy: 'changeSequence', sortOrder: 'descending'});
  if (cursor) query.set('pageToken', cursor);
  let response;
  try {
    response = await request(path + '?' + query, {method: 'GET', redirect: 'error', signal});
  } catch (cause) {
    if (/^403:/.test(cause?.message ?? '')) throw new DNSHistoryError('denied');
    throw cause;
  }
  signal?.throwIfAborted();
  if (response?.status === 403) throw new DNSHistoryError('denied');
  if (!response?.ok) throw new DNSHistoryError('read');
  const page = await response.json();
  signal?.throwIfAborted();
  const {changes, nextPageToken = ''} = page ?? {};
  if (!Array.isArray(changes) || changes.length > pageSize || !validCursor(nextPageToken) ||
      nextPageToken && (!changes.length || nextPageToken === cursor)) throw new DNSHistoryError('page');
  let newer;
  for (const change of changes) {
    const {kind, id, startTime, status, isServing, additions, deletions} = change ?? {};
    if (kind !== 'dns#change' || typeof id !== 'string' || !resourceID.test(id) ||
        !utcTime.test(startTime) || !Number.isFinite(Date.parse(startTime)) || status !== 'done' || isServing !== false ||
        !Array.isArray(additions) || !Array.isArray(deletions) ||
        additions.length + deletions.length < 1 || additions.length + deletions.length > 64 ||
        !additions.every(record => validRecord(record, zone.dnsName)) ||
        !deletions.every(record => validRecord(record, zone.dnsName))) throw new DNSHistoryError('page');
    const sequence = BigInt(id);
    if (newer !== undefined && sequence >= newer) throw new DNSHistoryError('page');
    newer = sequence;
  }
  return {changes, next: nextPageToken};
}
