// Presentation helpers for the OpenSearch index panel. They only read what
// the service returned and build the requests the panel sends.
export const PAGE = 10;

export const validDomainName = name => /^[a-z][a-z0-9-]{2,27}$/.test(name);
export const validFieldName = name => /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(name);
// The official IndexName pattern, plus the control characters the service refuses.
export const validIndexName = name => name.length <= 255 && name !== '.' && name !== '..'
  && /^[^_ ,:"+/*\\|?#><A-Z\p{Cc}-][^ ,:"+/*\\|?#><A-Z\p{Cc}]*$/u.test(name);

// failureMessage reads the three error bodies the service can answer with:
// a control plane error, an IAM or simulator refusal of the endpoint, and an
// OpenSearch error object. An empty or unreadable body shows the status.
export function failureMessage(status, source, type = '') {
  try {
    const body = JSON.parse(source);
    if (typeof body?.error?.reason === 'string') return body.error.type + ': ' + body.error.reason;
    const message = body?.message ?? body?.Message;
    if (typeof message === 'string' && message) return (type ? type.split(':')[0] + ': ' : '') + message;
  } catch { /* fall through to the status */ }
  return 'HTTP ' + status;
}

// domainSummary reads DescribeDomain. The endpoint is used by its path only,
// because the console talks to the origin it was loaded from.
export function domainSummary(body) {
  const status = body?.DomainStatus;
  if (typeof status?.DomainName !== 'string') return null;
  let path = null;
  try {
    const url = new URL(status.Endpoint);
    if (url.pathname.startsWith('/_opensearch/')) path = url.pathname;
  } catch { /* no usable endpoint */ }
  return {name: status.DomainName, version: status.EngineVersion ?? null, endpoint: path ? status.Endpoint : null, path};
}

export function indexFields(body) {
  const properties = body?.IndexSchema?.mappings?.properties;
  if (!properties || typeof properties !== 'object') return [];
  return Object.keys(properties).sort().map(name => ({name, type: String(properties[name]?.type)}));
}

export const fieldSchema = (name, keyword) => ({mappings: {properties: {[name]: {type: keyword ? 'keyword' : 'text'}}}});
export const emptySchema = () => ({mappings: {properties: {}}});
export const indexPath = (domain, index) => '/2021-01-01/opensearch/domain/' + encodeURIComponent(domain) + '/index' + (index === undefined ? '' : '/' + encodeURIComponent(index));
export const searchPath = (endpointPath, index) => endpointPath + '/' + encodeURIComponent(index) + '/_search';
export const searchBody = from => JSON.stringify({query: {match_all: {}}, from, size: PAGE});

// documentPage reads one search response into rows and paging facts.
export function documentPage(body, from) {
  const hits = body?.hits;
  if (!Array.isArray(hits?.hits) || !Number.isSafeInteger(hits?.total?.value)) throw Error('Unexpected search response');
  const total = hits.total.value;
  return {from, total, rows: hits.hits.map(hit => ({id: String(hit._id), source: JSON.stringify(hit._source)})),
    previous: from > 0, next: from + PAGE < total};
}
