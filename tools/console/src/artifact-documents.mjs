// Pure helpers of the AWS Artifact panel. Every report and customer agreement
// it shows comes from the operator-supplied synthetic file; nothing here is an
// AWS compliance report or an agreement with AWS.

export const SERVICE = 'artifact';
// The simulator serves AWS Artifact as one global scope.
export const REGION = 'us-east-1';
export const PAGE_SIZE = 25;
export const REPORT_ID = /^report-[a-zA-Z0-9]{16}$/;

const LISTS = {
  reports: {path: '/v1/report/list', member: 'reports'},
  customerAgreements: {path: '/v1/customer-agreement/list', member: 'customerAgreements'}
};

// tokens[i] is the token that fetches page i; page 0 is fetched without one.
export function listPath(kind, tokens, index, maxResults = PAGE_SIZE) {
  const list = LISTS[kind];
  if (!list) throw new Error('Unknown AWS Artifact list.');
  const query = new URLSearchParams({maxResults: String(maxResults)});
  if (index > 0) {
    if (typeof tokens[index] !== 'string' || !tokens[index]) throw new Error('This page has no token yet.');
    query.set('nextToken', tokens[index]);
  }
  return list.path + '?' + query;
}

export function storeNextToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (typeof next === 'string' && next) out[index + 1] = next;
  return out;
}

export function hasNext(tokens, index) {
  return typeof tokens[index + 1] === 'string' && tokens[index + 1] !== '';
}

export function metadataPath(id, version) {
  if (!REPORT_ID.test(String(id))) throw new Error('A report ID is report- followed by 16 letters or digits.');
  const query = new URLSearchParams({reportId: id});
  if (Number.isSafeInteger(version) && version >= 1 || /^\d{16,}$/.test(version)) query.set('reportVersion', String(version));
  return '/v1/report/getMetadata?' + query;
}

export function requestOptions(signal) {
  return {method: 'GET', signal, headers: {'X-Simulator-Service': SERVICE, 'X-Simulator-Region': REGION}};
}

// An empty body is a valid answer; a body that is not a JSON object is
// marked, never thrown, so the caller reports the HTTP status instead.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

// version and sequenceNumber are 64-bit on the wire. JSON.parse rounds an
// integer above 2^53, so a long digit run of either member is kept as text.
// Inside a JSON string a quote is written \", so the pattern cannot match
// text that only looks like a member.
export function exactIntegers(text) {
  return text.replace(/"(version|sequenceNumber)"(\s*:\s*)(\d{16,})(?=\s*[,}])/g, '"$1"$2"$3"');
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && typeof body.message === 'string' && body.message) || 'HTTP ' + status;
}

// call sends one read and returns the decoded body, or throws the service message.
export async function call(request, path, signal) {
  const response = await request(path, requestOptions(signal));
  const body = readBody(exactIntegers(await response.text()));
  if (!response.ok || body.unreadable) throw new Error(errorMessage(response.status, body));
  return body;
}

// loadPage fetches page `index` and returns its rows with the token list
// that knows how to reach the page after it.
export async function loadPage(request, kind, tokens, index, signal) {
  const body = await call(request, listPath(kind, tokens, index), signal);
  const items = body[LISTS[kind].member];
  if (!Array.isArray(items)) throw new Error('The list answer has no ' + LISTS[kind].member + ' member.');
  const rows = kind === 'reports' ? items.map(reportRow) : items.map(agreementRow);
  return {rows, index, tokens: storeNextToken(tokens, index, body.nextToken)};
}

const text = value => typeof value === 'string' ? value : '';

export function reportRow(item) {
  return {
    id: text(item?.id), name: text(item?.name), version: Number.isSafeInteger(item?.version) || /^\d{16,}$/.test(item?.version) ? item.version : null,
    state: text(item?.state), category: text(item?.category), series: text(item?.series),
    periodStart: text(item?.periodStart), periodEnd: text(item?.periodEnd), arn: text(item?.arn)
  };
}

export function agreementRow(item) {
  return {
    id: text(item?.id), name: text(item?.name), state: text(item?.state), type: text(item?.type),
    effectiveStart: text(item?.effectiveStart), arn: text(item?.arn), agreementArn: text(item?.agreementArn)
  };
}

// Members of GetReportMetadata in the order the detail view shows them.
export const DETAIL_MEMBERS = ['id', 'name', 'version', 'arn', 'state', 'uploadState', 'statusMessage', 'description', 'category', 'series',
  'companyName', 'productName', 'acceptanceType', 'termArn', 'periodStart', 'periodEnd', 'createdAt', 'lastModifiedAt', 'sequenceNumber'];

export function detailPairs(body) {
  const detail = body?.reportDetails;
  if (!detail || typeof detail !== 'object') throw new Error('The answer has no reportDetails member.');
  return DETAIL_MEMBERS.filter(name => detail[name] !== undefined && detail[name] !== null).map(name => ({label: name, value: String(detail[name])}));
}

// latest hands out one turn at a time: starting a new turn aborts the one
// before it, and a finished turn is current only if no later one started.
// A response for an earlier selection that resolves last is therefore dropped.
export function latest() {
  let turn = 0, controller = null;
  return {
    begin() {
      controller?.abort();
      controller = new AbortController();
      const mine = ++turn, signal = controller.signal;
      return {signal, isCurrent: () => mine === turn && !signal.aborted};
    },
    cancel() {
      controller?.abort();
      controller = null;
      turn++;
    }
  };
}
