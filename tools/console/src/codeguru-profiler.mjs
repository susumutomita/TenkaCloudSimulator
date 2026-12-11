// Pure helpers for the CodeGuru Profiler panel. The panel calls the same rest-json API as SDKs and Scalar.

export const periods = ['PT5M', 'PT1H', 'P1D'];

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected CodeGuru Profiler response.');
  return value;
}

/** Error text of a failure; the service sends message or Message. */
export function errorText(status, body) {
  return body.message || body.Message || 'HTTP ' + status;
}

/** One rest-json request routed to CodeGuru Profiler in a Region. */
export function serviceRequest(path, region, extraHeaders = {}) {
  return {path, options: {method: 'GET', headers: {'X-Simulator-Service': 'codeguru-profiler', 'X-Simulator-Region': region, ...extraHeaders}}};
}

function query(params) {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) if (value !== undefined && value !== null && value !== '') search.set(key, String(value));
  const text = search.toString();
  return text ? '?' + text : '';
}

/** ListProfilingGroups page; the first page carries no token. */
export function groupsPath(token) {
  return '/profilingGroups' + query({nextToken: token});
}

export function groupPath(name) {
  return '/profilingGroups/' + encodeURIComponent(name);
}

/** ListProfileTimes over [from, to) for one period; the token of the requested page if it has one. */
export function timesPath(name, period, from, to, maxResults, token) {
  return groupPath(name) + '/profileTimes' + query({period, startTime: from.toISOString(), endTime: to.toISOString(),
    orderBy: 'TimestampDescending', maxResults, nextToken: token});
}

/** GetProfile for the aggregate that starts at start and lasts one period. */
export function profilePath(name, start, period) {
  return groupPath(name) + '/profile' + query({startTime: start, period});
}

/**
 * Read every page of a nextToken-paged list. The first request carries no token; each returned token
 * is sent with the next request. Stops after maxPages and reports that more results exist.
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

export function groupNames(pages) {
  return pages.flatMap(page => Array.isArray(page.profilingGroupNames) ? page.profilingGroupNames : []);
}

/**
 * Page tokens of a paged table: index 0 is the tokenless first page, and the token a page returns is
 * stored at the next page's index. A page without a token drops every later index.
 */
export function storePageToken(tokens, index, nextToken) {
  const out = tokens.slice(0, index + 1);
  if (out.length === 0) out.push(undefined);
  if (nextToken) out[index + 1] = nextToken;
  return out;
}

export const timesPageSize = 20;
export const timesSpan = 7 * 24 * 3600 * 1000;

/**
 * The profile-time listing of one group and period. Its window is fixed when the group or period is
 * chosen: every later page, Previous included, is requested with the same startTime and endTime,
 * because the service binds a page token to the request that issued it.
 */
export function openListing(name, period, nowMs) {
  const to = new Date(nowMs + 3600 * 1000);
  return {name, period, from: new Date(to.getTime() - timesSpan), to, tokens: [undefined], index: 0};
}

/** Read page index of a listing; returns the listing with the page's token stored and the rows. */
export async function readListingPage(call, listing, index, signal) {
  const body = await call(timesPath(listing.name, listing.period, listing.from, listing.to, timesPageSize, listing.tokens[index]), signal);
  return {listing: {...listing, tokens: storePageToken(listing.tokens, index, body.nextToken), index},
    items: (body.profileTimes || []).map(item => ({start: item.start}))};
}

export function canPrevious(listing) {
  return Boolean(listing) && listing.index > 0;
}

export function canNext(listing) {
  return Boolean(listing) && Boolean(listing.tokens[listing.index + 1]);
}

/** The ISO 8601 wire timestamp of a profile time; the service sends ISO 8601 text. */
export function timeText(value) {
  if (value === undefined || value === null || value === '') return '-';
  const date = typeof value === 'number' ? new Date(value * 1000) : new Date(value);
  return Number.isNaN(date.getTime()) ? String(value) : date.toISOString().replace('.000Z', 'Z');
}

/** Rows of an aggregated call graph: every frame path with its own and its inclusive sample counts. */
export function frameRows(callgraph, limit = 50) {
  const rows = [];
  const visit = (node, path) => {
    let total = 0;
    const self = Object.values(node.counts || {}).reduce((sum, n) => sum + (Number.isFinite(n) ? n : 0), 0);
    total += self;
    for (const [frame, child] of Object.entries(node.children || {}).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)) {
      total += visit(child || {}, path.concat(frame));
    }
    if (path.length) rows.push({path: path.join(' > '), frame: path[path.length - 1], self, total, depth: path.length});
    return total;
  };
  visit(callgraph || {}, []);
  rows.sort((a, b) => b.total - a.total || b.self - a.self || (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
  return rows.slice(0, limit);
}

/**
 * One in-flight load per section. start() aborts the previous load and returns its own signal and a
 * live() check, so a response for an earlier selection is never applied after a later one began.
 */
export function latestOnly() {
  let sequence = 0;
  let controller = null;
  return {
    start() {
      if (controller) controller.abort();
      const own = new AbortController();
      controller = own;
      const id = ++sequence;
      return {signal: own.signal, live: () => id === sequence};
    },
    stop() {
      if (controller) controller.abort();
      controller = null;
      sequence++;
    }
  };
}
