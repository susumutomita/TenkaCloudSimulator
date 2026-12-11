// Pure helpers of the AWS Clean Rooms panel. They call the actual Clean Rooms
// API through the console's request function and invent no data.
export const cleanRoomsOperations = ['ListMemberships', 'ListConfiguredTableAssociations', 'ListProtectedQueries', 'StartProtectedQuery', 'GetProtectedQuery'];

export function headers(region) {
  return {'Content-Type': 'application/json', 'X-Simulator-Service': 'cleanrooms', 'X-Simulator-Region': region};
}

// A response body may be empty (a delete answers 204 with no body).
export function parseBody(text) { return text ? JSON.parse(text) : {}; }

export function listPath(base, nextToken, extra = {}) {
  const query = new URLSearchParams(extra);
  if (nextToken) query.set('nextToken', nextToken);
  const text = query.toString();
  return text ? base + '?' + text : base;
}

export async function send(request, region, path, method, body, signal) {
  const response = await request(path, {method, headers: headers(region), signal, body: body === undefined ? undefined : JSON.stringify(body)});
  const parsed = parseBody(await response.text());
  if (!response.ok) throw new Error(parsed.message || parsed.Message || 'HTTP ' + response.status);
  return parsed;
}

// Reads one page of a list; the first page is requested without a token.
export async function fetchPage(request, region, base, member, nextToken, extra, signal) {
  const body = await send(request, region, listPath(base, nextToken, extra), 'GET', undefined, signal);
  return {items: Array.isArray(body[member]) ? body[member] : [], next: typeof body.nextToken === 'string' ? body.nextToken : ''};
}

// Reads every page, following each nextToken the service returns.
export async function fetchAll(request, region, base, member, signal) {
  const all = [];
  let cursor = '';
  do {
    const page = await fetchPage(request, region, base, member, cursor, {}, signal);
    all.push(...page.items);
    cursor = page.next;
  } while (cursor);
  return all;
}

// Page bookkeeping: tokens[i] is the token that fetches page i (page 0 has none).
export function nextPage(tokens, index, next) {
  const result = tokens.slice(0, index + 1);
  if (next) result[index + 1] = next;
  return result;
}

export function queryBody(sql) {
  return {type: 'SQL', sqlParameters: {queryString: sql}};
}

// The outcome line of a protected query as the API reports it.
export function outcome(query) {
  if (!query) return '';
  if (query.status === 'SUCCESS') return query.result?.output?.s3?.location || '';
  if (query.error) return query.error.code + ': ' + query.error.message;
  return '';
}

// Loads that belong to one selection. Starting the load of another selection
// aborts the previous one, and a result is published only while its ticket is
// still the current one, so a late answer for an old selection is dropped.
export class SelectionLoads {
  constructor() { this.ticket = null; }
  begin(key) {
    if (this.ticket) this.ticket.controller.abort();
    const ticket = {key, controller: new AbortController()};
    this.ticket = ticket;
    return ticket;
  }
  current(ticket) { return this.ticket === ticket && !ticket.controller.signal.aborted; }
  clear() {
    if (this.ticket) this.ticket.controller.abort();
    this.ticket = null;
  }
}
