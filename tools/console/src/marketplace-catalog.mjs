// Pure helpers for the AWS Marketplace Catalog panel.
// The Catalog API endpoint is in us-east-1 only.
export const SERVICE = 'aws-marketplace';
export const REGION = 'us-east-1';
export const CATALOG = 'AWSMarketplace';
export const PAGE_LIMIT = 50;
const CONTROL = /[\u0000-\u0008\u000b-\u001f]/;

// Void operations may answer with an empty or 204 body; an empty body is {}.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

// Follows NextToken until it is absent. The first request carries no token
// and each later request carries the token the previous page returned. It stops
// at PAGE_LIMIT pages and says so rather than looking complete.
export async function collectPages(fetchPage, pick) {
  const items = [];
  let token;
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetchPage(token);
    items.push(...(pick(result) || []));
    token = result.NextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function listEntitiesInput(token) {
  return {Catalog: CATALOG, EntityType: 'SaaSProduct', MaxResults: 50, ...(token ? {NextToken: token} : {})};
}

export function listChangeSetsInput(token) {
  return {Catalog: CATALOG, MaxResults: 20, ...(token ? {NextToken: token} : {})};
}

export function productRows(summaries) {
  return summaries.map(s => ({id: s.EntityId, title: s.SaaSProductSummary?.ProductTitle || s.Name || '',
    visibility: s.Visibility || s.SaaSProductSummary?.Visibility || '', modified: s.LastModifiedDate || ''}));
}

export function changeSetRows(summaries) {
  return summaries.map(s => ({id: s.ChangeSetId, name: s.ChangeSetName || '', status: s.Status, started: s.StartTime || '',
    ended: s.EndTime || '', entities: (s.EntityIdList || []).join(', '), failure: s.FailureCode || ''}));
}

// The CreateProduct title is optional, at most 72 characters and free of
// control characters.
export function titleProblem(title) {
  const text = String(title ?? '');
  if ([...text].length > 72) return 'length';
  if (CONTROL.test(text)) return 'control';
  return '';
}

export function createInput(title) {
  const document = title ? {ProductTitle: title} : {};
  return {Catalog: CATALOG, ChangeSet: [{ChangeType: 'CreateProduct', Entity: {Type: 'SaaSProduct@1.0'}, DetailsDocument: document}]};
}

export function cancelPath(id) {
  return '/CancelChangeSet?catalog=' + CATALOG + '&changeSetId=' + encodeURIComponent(id);
}

export function cancellable(row) {
  return row?.status === 'PREPARING';
}
