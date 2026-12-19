// Requests and response checks of the AWS IoT certificate panel. The panel
// sends the same rest-json requests an SDK sends and shows only what they
// return.

export const iotPageLimit = 50;
export const iotCertificateOperations = ['CreateKeysAndCertificate', 'DescribeCertificate', 'ListCertificates',
  'UpdateCertificate', 'DeleteCertificate', 'AttachPolicy', 'DetachPolicy', 'ListAttachedPolicies', 'ListPrincipalThings'];

const certificateId = /^[a-f0-9]{64}$/;
const certificateARN = /^arn:aws:iot:[a-z0-9-]+:[0-9]{12}:cert\/[a-f0-9]{64}$/;
const enc = encodeURIComponent;

function query(values) {
  const pairs = Object.entries(values).filter(([, value]) => value !== undefined && value !== '');
  return pairs.length ? '?' + pairs.map(([key, value]) => enc(key) + '=' + enc(String(value))).join('&') : '';
}

// iotRequest maps one operation to its official method, path and headers.
export function iotRequest(operation, region, input = {}) {
  const headers = {'X-Simulator-Service': 'iot', 'X-Simulator-Region': region};
  const json = {...headers, 'Content-Type': 'application/json'};
  switch (operation) {
    case 'ListCertificates':
      return {path: '/certificates' + query({pageSize: input.pageSize, marker: input.marker, isAscendingOrder: input.ascendingOrder}), method: 'GET', headers};
    case 'CreateKeysAndCertificate':
      return {path: '/keys-and-certificate' + query({setAsActive: input.setAsActive}), method: 'POST', headers};
    case 'DescribeCertificate':
      return {path: '/certificates/' + enc(input.certificateId), method: 'GET', headers};
    case 'UpdateCertificate':
      return {path: '/certificates/' + enc(input.certificateId) + query({newStatus: input.newStatus}), method: 'PUT', headers};
    case 'DeleteCertificate':
      return {path: '/certificates/' + enc(input.certificateId) + query({forceDelete: input.forceDelete}), method: 'DELETE', headers};
    case 'AttachPolicy':
      return {path: '/target-policies/' + enc(input.policyName), method: 'PUT', headers: json, body: JSON.stringify({target: input.target})};
    case 'DetachPolicy':
      return {path: '/target-policies/' + enc(input.policyName), method: 'POST', headers: json, body: JSON.stringify({target: input.target})};
    case 'ListAttachedPolicies':
      return {path: '/attached-policies/' + enc(input.target) + query({marker: input.marker, pageSize: input.pageSize}), method: 'POST', headers};
    case 'ListPrincipalThings':
      return {path: '/principals/things' + query({nextToken: input.nextToken, maxResults: input.maxResults}), method: 'GET',
        headers: {...headers, 'x-amzn-principal': input.principal}};
  }
  throw Error('Unsupported AWS IoT operation ' + operation + '.');
}

// iotCall sends one operation and returns its parsed output. An empty body
// (UpdateCertificate, DeleteCertificate and the attachment calls) is {}.
export async function iotCall(request, region, operation, input, signal) {
  const {path, method, headers, body} = iotRequest(operation, region, input);
  const response = await request(path, {method, headers, body, signal});
  const text = await response.text();
  return text ? JSON.parse(text) : {};
}

// iotAll follows the operation's token until the service stops sending one.
// The first request carries no token; each returned token is sent with the
// next request. A list still continuing after iotPageLimit pages is
// reported as truncated.
export async function iotAll(request, region, operation, member, tokenIn, tokenOut, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < iotPageLimit; page += 1) {
    const output = await iotCall(request, region, operation, token ? {...input, [tokenIn]: token} : input, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS IoT ' + operation + ' response.');
    items.push(...output[member]);
    token = output[tokenOut] || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

const instant = seconds => typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(seconds * 1000).toISOString() : '-';

export function certificateRows(items) {
  return items.map(item => {
    if (!certificateId.test(item?.certificateId) || !certificateARN.test(item.certificateArn) || typeof item.status !== 'string')
      throw Error('Invalid AWS IoT certificate summary.');
    return {id: item.certificateId, arn: item.certificateArn, status: item.status, mode: item.certificateMode || '-', created: instant(item.creationDate)};
  });
}

export function certificateDetail(output) {
  const d = output?.certificateDescription;
  if (!certificateId.test(d?.certificateId) || !certificateARN.test(d.certificateArn) || typeof d.status !== 'string')
    throw Error('Invalid AWS IoT certificate description.');
  return {id: d.certificateId, arn: d.certificateArn, status: d.status, mode: d.certificateMode || '-',
    created: instant(d.creationDate), modified: instant(d.lastModifiedDate),
    notBefore: instant(d.validity?.notBefore), notAfter: instant(d.validity?.notAfter), pem: d.certificatePem || ''};
}

export function policyRows(items) {
  return items.map(item => {
    if (typeof item?.policyName !== 'string' || typeof item.policyArn !== 'string') throw Error('Invalid AWS IoT attached policy.');
    return {name: item.policyName, arn: item.policyArn};
  });
}

export function thingRows(items) {
  return items.map(item => {
    if (typeof item !== 'string') throw Error('Invalid AWS IoT thing name.');
    return {name: item};
  });
}

// The status changes UpdateCertificate accepts from each status. REVOKED is
// final.
export function statusActions(status) {
  return {ACTIVE: ['INACTIVE', 'REVOKED'], INACTIVE: ['ACTIVE', 'REVOKED']}[status] || [];
}

// latestSelection hands out one ticket per load. Starting a load aborts the
// previous one, and only the ticket of the latest load is current, so a late
// answer for an earlier selection is dropped.
export function latestSelection() {
  let latest = null;
  return {
    begin(key) {
      latest?.controller.abort();
      latest = {key, controller: new AbortController()};
      return latest;
    },
    current(ticket) { return ticket === latest && !ticket.controller.signal.aborted; },
    clear() { latest?.controller.abort(); latest = null; },
  };
}
