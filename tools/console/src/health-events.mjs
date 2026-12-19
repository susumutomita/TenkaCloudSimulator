// Pure helpers of the AWS Health panel. Every event it shows is
// operator-supplied synthetic data, never an AWS event.

export const PREFIX = 'AWSHealth_20160804';
// The service is global; the simulator serves it for requests signed for us-east-1.
export const REGION = 'us-east-1';
export const PAGE = 10; // the model's minimum maxResults

export function targetFor(operation) {
  return PREFIX + '.' + operation;
}

export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

// tokens[i] is the token that fetches page i; page 0 is fetched without one.
export function storeNextToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export function pageRequest(tokens, index, maxResults) {
  const input = {maxResults};
  if (index > 0) input.nextToken = tokens[index];
  return input;
}

export function hasNext(tokens, index) {
  return typeof tokens[index + 1] === 'string' && tokens[index + 1] !== '';
}

// Timestamps arrive as epoch seconds on the JSON wire.
export function formatTime(seconds) {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds)) return '';
  return new Date(Math.round(seconds * 1000)).toISOString();
}

export function statusType(status) {
  return {open: 'warning', upcoming: 'pending', closed: 'stopped', IMPAIRED: 'error', UNIMPAIRED: 'success', RESOLVED: 'success', PENDING: 'pending', UNKNOWN: 'info'}[status] || 'info';
}

export function eventRows(response) {
  return (response?.events || []).map(e => ({
    arn: e.arn, code: e.eventTypeCode, service: e.service, region: e.region, zone: e.availabilityZone || '',
    category: e.eventTypeCategory, status: e.statusCode, scope: e.eventScopeCode,
    start: formatTime(e.startTime), end: formatTime(e.endTime), updated: formatTime(e.lastUpdatedTime)
  }));
}

export function entityRows(entities) {
  return (entities || []).map(e => ({
    arn: e.entityArn, value: e.entityValue, account: e.awsAccountId, status: e.statusCode,
    updated: formatTime(e.lastUpdatedTime), url: e.entityUrl || ''
  }));
}

// The detail of one event, or the error DescribeEventDetails reported for it.
export function detailOf(response, arn) {
  const ok = (response?.successfulSet || []).find(d => d?.event?.arn === arn);
  if (ok) {
    return {detail: {description: ok.eventDescription?.latestDescription || '',
      metadata: Object.entries(ok.eventMetadata || {}).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)}};
  }
  const failed = (response?.failedSet || []).find(f => f?.eventArn === arn);
  return {error: failed ? (failed.errorName + ': ' + failed.errorMessage) : 'The event was not returned.'};
}

// collectPages follows nextToken until the last page.
export async function collectPages(fetchPage, itemsOf, limit = 100) {
  const items = [];
  let token;
  for (let page = 0; page < limit; page++) {
    const response = await fetchPage(token);
    items.push(...(itemsOf(response) || []));
    token = response?.nextToken;
    if (!token) return items;
  }
  throw Error('Too many pages.');
}

// selectionLoader keeps one load in flight: a new selection aborts the
// previous load, and only the current load may deliver a result.
export function selectionLoader() {
  let controller = null;
  return {
    start() {
      if (controller) controller.abort();
      const mine = new AbortController();
      controller = mine;
      return {signal: mine.signal, current: () => controller === mine && !mine.signal.aborted};
    },
    stop() {
      if (controller) controller.abort();
      controller = null;
    }
  };
}

// loadEvent clears the previous detail at once, then loads the detail and the
// entities of one event with their own errors. A result of a load that a
// newer selection replaced is dropped.
export async function loadEvent(loader, arn, call, update) {
  const run = loader.start();
  update({arn, detail: null, detailError: null, entities: [], entitiesError: null, loading: true});
  const detail = call('DescribeEventDetails', {eventArns: [arn]}, run.signal)
    .then(response => {
      const found = detailOf(response, arn);
      return {detail: found.detail || null, detailError: found.error || null};
    }, error => ({detail: null, detailError: error.message}));
  const entities = collectPages(token => call('DescribeAffectedEntities', {filter: {eventArns: [arn]}, ...(token ? {nextToken: token} : {})}, run.signal), r => r.entities)
    .then(items => ({entities: entityRows(items), entitiesError: null}), error => ({entities: [], entitiesError: error.message}));
  const [a, b] = await Promise.all([detail, entities]);
  if (!run.current()) return false;
  update({arn, ...a, ...b, loading: false});
  return true;
}
