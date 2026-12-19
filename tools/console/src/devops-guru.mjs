// Pure helpers for the Amazon DevOps Guru panel. The panel calls the same REST API as SDKs and Scalar.

export const devopsGuruOperations = ['ListInsights', 'DescribeInsight', 'GetResourceCollection', 'UpdateResourceCollection'];

/** The panel is offered only where the list and the collection operations are bound. */
export function devopsGuruPanel(service) {
  return service?.model === 'devops-guru' && devopsGuruOperations.every(op => (service.operations || []).includes(op));
}

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected DevOps Guru response.');
  return value;
}

/** Error text of a failure; the service sends Message. */
export function errorText(status, body) {
  return body.Message || body.message || 'HTTP ' + status;
}

/** The request of one REST operation in a Region. */
export function guruRequest(region, method, path, input) {
  const options = {method, headers: {'X-Simulator-Service': 'devops-guru', 'X-Simulator-Region': region}};
  if (input !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(input);
  }
  return {path, options};
}

/** The GetResourceCollection path of one page; the first page carries no token. */
export function collectionPath(kind, token) {
  return '/resource-collections/' + encodeURIComponent(kind) + (token ? '?NextToken=' + encodeURIComponent(token) : '');
}

/**
 * Read every page of a NextToken list. The first request carries no token; each returned token is
 * sent with the next request. Stops after maxPages and reports that more results exist.
 */
export async function collectPages(fetchPage, maxPages = 10) {
  const pages = [];
  let token;
  do {
    const page = await fetchPage(token);
    pages.push(page);
    token = page.NextToken || undefined;
  } while (token && pages.length < maxPages);
  return {pages, truncated: Boolean(token)};
}

/** Stack names, or the tag key and its values, of GetResourceCollection pages. */
export function collectionContent(pages) {
  const stacks = [], values = [];
  let key = '';
  for (const page of pages) {
    const collection = page.ResourceCollection || {};
    stacks.push(...(collection.CloudFormation?.StackNames || []));
    for (const tag of collection.Tags || []) {
      key = tag.AppBoundaryKey;
      values.push(...(tag.TagValues || []));
    }
  }
  return {stacks, key, values};
}

/** Names typed as a comma- or line-separated list, without blanks or repeats. */
export function splitNames(text) {
  return [...new Set(String(text || '').split(/[,\n]/).map(s => s.trim()).filter(Boolean))];
}

/** The UpdateResourceCollection input for stacks or for one tag key. */
export function collectionUpdate(action, kind, names, key) {
  if (kind === 'stacks') return {Action: action, ResourceCollection: {CloudFormation: {StackNames: names}}};
  return {Action: action, ResourceCollection: {Tags: [{AppBoundaryKey: key, TagValues: names}]}};
}

/** The ListInsights input of an insight type and status; Any covers every start time. */
export function insightQuery(type, status, token, size = 20) {
  const filter = status === 'ONGOING' ? {Ongoing: {Type: type}}
    : status === 'CLOSED' ? {Closed: {Type: type, EndTimeRange: {}}}
      : {Any: {Type: type, StartTimeRange: {FromTime: 0}}};
  return {StatusFilter: filter, MaxResults: size, ...(token ? {NextToken: token} : {})};
}

/** Insight rows of a ListInsights page. */
export function insightRows(page) {
  return [...(page.ReactiveInsights || []), ...(page.ProactiveInsights || [])].map(item => ({
    id: item.Id, name: item.Name, severity: item.Severity, status: item.Status,
    start: when(item.InsightTimeRange?.StartTime), end: when(item.InsightTimeRange?.EndTime)
  }));
}

/** An epoch-seconds timestamp as UTC text; absent stays empty. */
export function when(seconds) {
  if (typeof seconds !== 'number') return '';
  return new Date(seconds * 1000).toISOString();
}

/**
 * Page tokens of a NextToken list shown one page at a time: index 0 is the tokenless first page and
 * the token a page returned is kept at the next index.
 */
export function pageTokens(tokens, index, returned) {
  const next = tokens.slice(0, index + 1);
  if (returned) next[index + 1] = returned;
  return next;
}

export function severityType(severity) {
  return severity === 'HIGH' ? 'error' : severity === 'MEDIUM' ? 'warning' : 'info';
}

export function statusType(status) {
  return status === 'CLOSED' ? 'stopped' : 'in-progress';
}

/**
 * The detail of one selected item. Selecting another item aborts the previous load and its result is
 * dropped even when it answers last; apply runs only for the current selection.
 */
export function detailLoader(load) {
  let current = null;
  let controller = null;
  return {
    current: () => current,
    async select(id, apply) {
      if (controller) controller.abort();
      current = id;
      controller = id ? new AbortController() : null;
      if (!id) return false;
      const mine = controller;
      let result;
      try {
        result = await load(id, mine.signal);
      } catch (error) {
        if (current !== id || mine.signal.aborted) return false;
        throw error;
      }
      if (current !== id || mine.signal.aborted) return false;
      apply(result);
      return true;
    }
  };
}

/** A write for the selection uses the id only when the loaded detail belongs to it. */
export function writeTarget(selectedId, detail) {
  return selectedId && detail && detail.id === selectedId ? selectedId : null;
}

export const feedbackOptions = ['VALID_COLLECTION', 'RECOMMENDATION_USEFUL', 'ALERT_TOO_SENSITIVE', 'DATA_NOISY_ANOMALY', 'DATA_INCORRECT'];
