// Pure helpers of the Neptune Analytics panel. They call the simulator's
// neptune-graph API through the console's request function and invent no data.
export const neptuneGraphOperations = ['CreateGraph', 'ListGraphs', 'GetGraph', 'UpdateGraph', 'DeleteGraph', 'StartGraph', 'StopGraph',
  'ResetGraph', 'CreateGraphSnapshot', 'ListGraphSnapshots', 'DeleteGraphSnapshot', 'RestoreGraphFromSnapshot', 'ExecuteQuery'];
export const PAGE_LIMIT = 50;
const NAME = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/;

export function headers(region, graph) {
  const out = {'Content-Type': 'application/json', 'X-Simulator-Service': 'neptune-graph', 'X-Simulator-Region': region};
  if (graph) out.graphIdentifier = graph;
  return out;
}

// A response body may be empty; an empty body is {}.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

function failure(response, body) {
  const reason = body.reason ? ' (' + body.reason + ')' : '';
  return new Error((body.message || body.Message || 'HTTP ' + response.status) + reason);
}

export async function send(request, region, path, method, body, signal, graph) {
  const response = await request(path, {method, headers: headers(region, graph), signal, body: body === undefined ? undefined : JSON.stringify(body)});
  const parsed = parseBody(await response.text());
  if (!response.ok) throw failure(response, parsed);
  return parsed;
}

export function listPath(base, nextToken, extra = {}) {
  const query = new URLSearchParams(extra);
  if (nextToken) query.set('nextToken', nextToken);
  const text = query.toString();
  return text ? base + '?' + text : base;
}

// Reads one page; the first page is requested without a token.
export async function fetchPage(request, region, base, member, nextToken, extra, signal) {
  const body = await send(request, region, listPath(base, nextToken, extra), 'GET', undefined, signal);
  return {items: Array.isArray(body[member]) ? body[member] : [], next: typeof body.nextToken === 'string' ? body.nextToken : ''};
}

// Page bookkeeping: tokens[i] fetches page i, and page 0 has no token.
export function nextPage(tokens, index, next) {
  const result = tokens.slice(0, index + 1);
  if (next) result[index + 1] = next;
  return result;
}

// Follows nextToken to the end, or stops after PAGE_LIMIT pages and says so.
export async function collectPages(fetch) {
  const items = [];
  let token = '';
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetch(token);
    items.push(...result.items);
    token = result.next;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// The documented graph and snapshot name rule, without the reserved prefix.
export function validName(value, reserved) {
  const text = String(value ?? '');
  return text.length >= 1 && text.length <= 63 && NAME.test(text) && !text.startsWith(reserved);
}

export function validMemory(value) {
  const text = String(value ?? '').trim();
  return /^\d{1,5}$/.test(text) && Number(text) >= 16 && Number(text) <= 24576;
}

export function graphBody(form) {
  return {graphName: form.name.trim(), provisionedMemory: Number(form.memory), deletionProtection: !!form.protection};
}

// Runs one openCypher query; the payload is the documented {"results": [...]}.
export async function runQuery(request, region, graph, text, signal) {
  const body = await send(request, region, '/queries', 'POST', {query: text, language: 'OPEN_CYPHER'}, signal, graph);
  return Array.isArray(body.results) ? body.results : [];
}

export function resultColumns(rows) {
  const names = [];
  for (const row of rows) for (const key of Object.keys(row)) if (!names.includes(key)) names.push(key);
  return names;
}

export function cellText(value) {
  if (value === undefined) return '';
  if (value === null) return 'null';
  return typeof value === 'object' ? JSON.stringify(value) : String(value);
}

export function formatTime(seconds) {
  return seconds ? new Date(Number(seconds) * 1000).toISOString() : '';
}

// Only the latest started piece of work may publish. start() aborts the work
// started before it; cancel() aborts it without starting another.
export function latestOnly() {
  let generation = 0;
  let controller = null;
  return {
    start() {
      controller?.abort();
      const mine = ++generation;
      controller = new AbortController();
      const signal = controller.signal;
      return {signal, current: () => mine === generation && !signal.aborted};
    },
    cancel() {
      controller?.abort();
      controller = null;
      generation++;
    },
  };
}
