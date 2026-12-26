// Request and response helpers for the Incident Manager panel. They only shape
// calls to the native API and check what it returned. No call built here starts
// an incident, so none engages a contact.
export const pageCap = 10;

const impacts = {1: 'Critical', 2: 'High', 3: 'Medium', 4: 'Low', 5: 'No impact'};
const text = value => typeof value === 'string';
const optional = (value, check) => value === undefined || check(value);
const seconds = value => typeof value === 'number' && Number.isFinite(value) && value >= 0;

export function impactLabel(value) {
  return impacts[value] ? value + ' ' + impacts[value] : '-';
}

// Response timestamps are epoch seconds.
export function epochText(value) {
  return seconds(value) ? new Date(value * 1000).toISOString() : '-';
}

// Descriptors: GET operations carry their members in the query string.
export function describe(operation, input = {}) {
  const query = new URLSearchParams(input);
  const path = '/' + operation[0].toLowerCase() + operation.slice(1);
  if (['GetIncidentRecord', 'GetReplicationSet', 'GetTimelineEvent'].includes(operation)) {
    return {path: path + '?' + query, method: 'GET'};
  }
  return {path, method: 'POST', body: JSON.stringify(input)};
}

export function resolveRequest(arn) {
  return describe('UpdateIncidentRecord', {arn, status: 'RESOLVED'});
}

export function noteRequest(arn, data, nowMs) {
  return describe('CreateTimelineEvent', {incidentRecordArn: arn, eventType: 'Note', eventData: data, eventTime: new Date(nowMs).toISOString()});
}

// followPages reads pages with fetchPage(token) until the token ends or the
// cap is reached; reaching the cap with a token left is reported as truncated.
export async function followPages(fetchPage, cap = pageCap) {
  const items = [];
  let token = '', pages = 0;
  do {
    const page = await fetchPage(token);
    items.push(...page.items);
    token = page.next;
    pages += 1;
  } while (token && pages < cap);
  return {items, truncated: Boolean(token)};
}

export function incidentRows(data) {
  if (!Array.isArray(data?.incidentRecordSummaries) || !optional(data.nextToken, text)) throw Error('Invalid incident records response.');
  const items = data.incidentRecordSummaries.map(item => {
    if (!item || !text(item.arn) || !text(item.title) || !['OPEN', 'RESOLVED'].includes(item.status)
        || !Number.isInteger(item.impact) || !seconds(item.creationTime) || !optional(item.resolvedTime, seconds)) throw Error('Invalid incident record.');
    return {arn: item.arn, title: item.title, status: item.status, impact: item.impact, created: epochText(item.creationTime), resolved: epochText(item.resolvedTime)};
  });
  return {items, next: data.nextToken || ''};
}

export function eventRows(data) {
  if (!Array.isArray(data?.eventSummaries) || !optional(data.nextToken, text)) throw Error('Invalid timeline events response.');
  const items = data.eventSummaries.map(item => {
    if (!item || !text(item.eventId) || !text(item.eventType) || !seconds(item.eventTime)) throw Error('Invalid timeline event.');
    return {id: item.eventId, type: item.eventType, time: epochText(item.eventTime), updated: epochText(item.eventUpdatedTime)};
  });
  return {items, next: data.nextToken || ''};
}

export function relatedRows(data) {
  if (!Array.isArray(data?.relatedItems) || !optional(data.nextToken, text)) throw Error('Invalid related items response.');
  const items = data.relatedItems.map(item => {
    const value = item?.identifier?.value;
    if (!text(item?.generatedId) || !text(item.identifier.type) || !value || typeof value !== 'object') throw Error('Invalid related item.');
    const [kind, target] = Object.entries(value)[0] || [];
    return {id: item.generatedId, type: item.identifier.type, title: item.title || '', kind: kind || '-', target: text(target) ? target : '-'};
  });
  return {items, next: data.nextToken || ''};
}

export function replicationRow(data) {
  const set = data?.replicationSet;
  if (!set || !text(set.status) || typeof set.deletionProtected !== 'boolean' || !set.regionMap || typeof set.regionMap !== 'object') throw Error('Invalid replication set.');
  return {status: set.status, protected: set.deletionProtected, regions: Object.entries(set.regionMap).map(([name, info]) => ({name, status: info?.status, key: info?.sseKmsKeyId || ''}))};
}

export function detailRows(data) {
  const record = data?.incidentRecord;
  if (!record || !text(record.arn) || !text(record.title) || !['OPEN', 'RESOLVED'].includes(record.status) || !Number.isInteger(record.impact)) throw Error('Invalid incident record.');
  return {arn: record.arn, title: record.title, summary: record.summary || '', status: record.status, impact: record.impact,
    created: epochText(record.creationTime), resolved: epochText(record.resolvedTime), modifiedBy: record.lastModifiedBy || '-',
    dedupe: record.dedupeString || '-', source: record.incidentRecordSource?.source || '-'};
}

// readData parses a reply body. Several operations answer 204 with no body.
export async function readData(response) {
  const body = await response.text();
  return body.trim() ? JSON.parse(body) : {};
}

// callApi sends one descriptor through the console's shared request function,
// which throws for non-2xx replies, and returns the parsed body ({} when empty).
export async function callApi(request, descriptor, {region, signal}) {
  const response = await request(descriptor.path, {method: descriptor.method, signal, body: descriptor.body,
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'ssm-incidents', 'X-Simulator-Region': region}});
  const data = await readData(response);
  if (response.ok === false) throw Error(data?.message || 'Request failed.');
  return data;
}
