// Pure helpers for the Amazon Security Lake panel. The panel calls the same REST API as SDKs and Scalar.

export const securityLakeOperations = ['CreateDataLake', 'DeleteDataLake', 'ListDataLakes', 'CreateAwsLogSource', 'DeleteAwsLogSource',
  'DeleteCustomLogSource', 'ListLogSources', 'GetDataLakeSources', 'CreateSubscriber', 'GetSubscriber', 'DeleteSubscriber', 'ListSubscribers'];

// AWS log sources and the versions the Security Lake User Guide documents for each.
export const awsSources = {
  ROUTE53: ['1.0', '2.0'], VPC_FLOW: ['1.0', '2.0'], SH_FINDINGS: ['1.0', '2.0'], CLOUD_TRAIL_MGMT: ['1.0', '2.0'],
  LAMBDA_EXECUTION: ['1.0', '2.0'], S3_DATA: ['1.0', '2.0'], EKS_AUDIT: ['2.0'], WAF: ['2.0'],
};

const uuid = /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/;
const customName = /^[\w\-_:.]{1,20}$/;

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Security Lake response.');
  return value;
}

export function errorText(status, body) {
  return body.message || body.Message || body.__type || 'HTTP ' + status;
}

/** The REST request of one operation. Identifiers are checked before they enter a path. */
export function operationRequest(operation, region, input = {}) {
  const json = body => ({method: 'POST', body: JSON.stringify(body)});
  let path, init;
  switch (operation) {
  case 'CreateDataLake': path = '/v1/datalake'; init = json(input); break;
  case 'DeleteDataLake': path = '/v1/datalake/delete'; init = json(input); break;
  case 'ListDataLakes': path = '/v1/datalakes?regions=' + encodeURIComponent(region); init = {method: 'GET'}; break;
  case 'CreateAwsLogSource': path = '/v1/datalake/logsources/aws'; init = json(input); break;
  case 'DeleteAwsLogSource': path = '/v1/datalake/logsources/aws/delete'; init = json(input); break;
  case 'ListLogSources': path = '/v1/datalake/logsources/list'; init = json(input); break;
  case 'GetDataLakeSources': path = '/v1/datalake/sources'; init = json(input); break;
  case 'CreateSubscriber': path = '/v1/subscribers'; init = json(input); break;
  case 'DeleteCustomLogSource':
    if (!customName.test(input.sourceName || '')) throw Error('Invalid custom source name.');
    path = '/v1/datalake/logsources/custom/' + encodeURIComponent(input.sourceName); init = {method: 'DELETE'}; break;
  case 'GetSubscriber':
  case 'DeleteSubscriber':
    if (!uuid.test(input.subscriberId || '')) throw Error('Invalid subscriber ID.');
    path = '/v1/subscribers/' + input.subscriberId; init = {method: operation === 'GetSubscriber' ? 'GET' : 'DELETE'}; break;
  case 'ListSubscribers': {
    const query = new URLSearchParams({maxResults: String(input.maxResults || 25)});
    if (input.nextToken) query.set('nextToken', input.nextToken);
    path = '/v1/subscribers?' + query; init = {method: 'GET'}; break;
  }
  default: throw Error('Unknown Security Lake operation ' + operation + '.');
  }
  const headers = {'X-Simulator-Service': 'securitylake', 'X-Simulator-Region': region};
  if (init.body !== undefined) headers['Content-Type'] = 'application/json';
  return {path, options: {...init, headers, redirect: 'error'}};
}

/**
 * Read every page of a nextToken list. The first request carries no token; each returned token is
 * sent with the next request. Stops after maxPages and reports that more results exist.
 */
export async function collectPages(fetchPage, maxPages = 20) {
  const pages = [];
  let token;
  do {
    const page = await fetchPage(token);
    pages.push(page);
    token = page.nextToken || undefined;
  } while (token && pages.length < maxPages);
  return {pages, truncated: Boolean(token)};
}

/** One row per log source of the Region, from ListLogSources pages. */
export function sourceRows(pages, region) {
  const rows = [];
  for (const page of pages) for (const group of page.sources || []) {
    if (group.region !== region) continue;
    for (const source of group.sources || []) {
      const kind = source.awsLogSource ? 'aws' : 'custom';
      const item = source.awsLogSource || source.customLogSource || {};
      rows.push({key: kind + ':' + item.sourceName, kind, name: item.sourceName, version: item.sourceVersion || '', account: group.account});
    }
  }
  return rows;
}

/** The collection status of each source name, from GetDataLakeSources pages. */
export function sourceStatuses(pages) {
  return Object.fromEntries(pages.flatMap(page => page.dataLakeSources || []).map(item => [item.sourceName, item.sourceStatuses?.[0]?.status]));
}

/** The LogSourceResource list a subscriber is created with. */
export function subscriberSources(rows, keys) {
  return rows.filter(row => keys.includes(row.key)).map(row =>
    row.kind === 'aws' ? {awsLogSource: {sourceName: row.name}} : {customLogSource: {sourceName: row.name}});
}

/** A short label for a subscriber's sources. */
export function sourcesLabel(sources) {
  return (sources || []).map(s => (s.awsLogSource || s.customLogSource || {}).sourceName).filter(Boolean).join(', ');
}

/**
 * Page state of a token-paged table: the first page has no token, and each returned token is
 * stored at the index of the page it opens.
 */
export function firstPage() {
  return {tokens: [undefined], index: 0};
}

export function pageLoaded(state, index, nextToken) {
  const tokens = state.tokens.slice(0, index + 1);
  if (nextToken) tokens[index + 1] = nextToken;
  return {tokens, index};
}

export function hasNext(state) {
  return state.tokens.length > state.index + 1;
}

/** Problems of the create-subscriber form, or '' when it can be sent. */
export function subscriberProblem(name, principal, externalId, keys) {
  if (!/^[\\\w\-_:/.@=+]{1,64}$/.test(name)) return 'name';
  if (!/^([0-9]{12}|[a-z0-9.-]*\.(amazonaws|amazon)\.com)$/.test(principal)) return 'principal';
  if (!/^[\w+=,.@:/-]{2,1224}$/.test(externalId)) return 'externalId';
  if (keys.length > 10) return 'sources';
  return '';
}

/**
 * Loads the detail of the selected subscriber. A new selection aborts the previous load and clears
 * its detail, and a result that arrives for a selection that is no longer current is dropped, so
 * one subscriber's detail is never shown, or acted on, under another.
 */
export function detailLoader(fetchDetail, apply) {
  let controller = null;
  let current = '';
  return {
    select(id) {
      controller?.abort();
      controller = null;
      current = id || '';
      apply({id: current, detail: null, error: null, loading: Boolean(id)});
      if (!id) return Promise.resolve();
      const mine = new AbortController();
      controller = mine;
      const live = () => !mine.signal.aborted && current === id;
      return fetchDetail(id, mine.signal).then(
        detail => {if (live()) apply({id, detail, error: null, loading: false});},
        error => {if (live()) apply({id, detail: null, error: error.message, loading: false});});
    },
    current: () => current,
    abort() {controller?.abort(); controller = null;},
  };
}
