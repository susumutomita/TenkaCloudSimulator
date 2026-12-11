// Pure helpers for the Amazon Personalize panel. The panel calls the same
// JSON control plane (AmazonPersonalize) and the personalize-runtime REST API
// as SDKs and Scalar.

export const MAX_RESULTS = 500;
export const PAGE_LIMIT = 50;

/** Parse a response body; an empty body (204 or no content) is an empty object. */
export function parseBody(text) {
  if (!text || !String(text).trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Amazon Personalize response.');
  return value;
}

/** Error text of a failure: the service message, else the status. */
export function errorText(status, body) {
  return (body && (body.message || body.Message)) || 'HTTP ' + status;
}

/** One control-plane operation as the signed JSON 1.1 target, with its Region. */
export function controlRequest(operation, region, input) {
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': 'AmazonPersonalize.' + operation, 'X-Simulator-Region': region}, body: JSON.stringify(input || {})}};
}

/** GetRecommendations: POST /recommendations signed for personalize. numResults is sent only when given. */
export function recommendRequest(region, campaignArn, userId, numResults) {
  const body = {campaignArn, userId};
  if (numResults !== undefined) body.numResults = numResults;
  return {path: '/recommendations', options: {method: 'POST', headers: {'Content-Type': 'application/json',
    'X-Simulator-Service': 'personalize', 'X-Simulator-Region': region}, body: JSON.stringify(body)}};
}

/**
 * Read every page of a nextToken list. The first request carries no token; each
 * returned token is sent with the next request. A list that does not end after
 * maxPages is an error instead of a silent truncation.
 */
export async function collectPages(fetchPage, member, maxPages = PAGE_LIMIT) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const body = await fetchPage(token);
    items.push(...(body[member] || []));
    token = body.nextToken || undefined;
    if (!token) return items;
  }
  throw Error('The list did not end after ' + maxPages + ' pages.');
}

/**
 * The numResults of a request: empty means the service default (25);
 * otherwise a whole number from 1 to 500.
 */
export function numResultsValue(text) {
  const value = String(text ?? '').trim();
  if (!value) return {value: undefined};
  if (!/^\d+$/.test(value) || Number(value) < 1 || Number(value) > MAX_RESULTS) return {error: true};
  return {value: Number(value)};
}

/** Table rows of a GetRecommendations response, ranked from 1. */
export function itemRows(body) {
  return (body?.itemList || []).map((item, index) => ({rank: index + 1, itemId: item.itemId}));
}

/** The status indicator of a Personalize status. */
export function statusType(status) {
  if (status === 'ACTIVE') return 'success';
  if (status === 'CREATE FAILED') return 'error';
  if (!status) return 'pending';
  return 'in-progress';
}

/**
 * Keeps only the latest request of one panel section. begin(key) aborts the
 * previous request and returns a ticket; current(ticket) is true only while no
 * later request began and the section still shows the same key, so a slow
 * answer for an earlier selection is never shown under a later one.
 */
export function latestRequest() {
  let last = null;
  return {
    begin(key) {
      if (last) last.controller.abort();
      last = {key, controller: new AbortController()};
      return last;
    },
    current(ticket, key) {
      return ticket === last && ticket.key === key && !ticket.controller.signal.aborted;
    },
    cancel() {
      if (last) last.controller.abort();
      last = null;
    },
  };
}
