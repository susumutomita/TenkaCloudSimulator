// Pure helpers for the Resource Explorer search panel. The simulator answers a
// search from the resources stored at request time and refuses queries outside
// its documented subset; the panel shows exactly what the API returned.
export const SEARCH_PAGE = 25;
const record = value => !!value && typeof value === 'object' && !Array.isArray(value);

// Search input as the official API takes it. Empty optional members are left out
// so the default view of the Region is used when no view ARN is typed.
export function searchInput({query = '', viewArn = '', nextToken = ''} = {}) {
  if (typeof query !== 'string' || query.length > 1280) throw new RangeError('QueryString must be at most 1280 characters.');
  const input = {QueryString: query, MaxResults: SEARCH_PAGE};
  const view = viewArn.trim();
  if (view) input.ViewArn = view;
  if (nextToken) input.NextToken = nextToken;
  return input;
}

// A search page is shown only when every member has the official shape.
export function searchPage(body) {
  if (!record(body) || !Array.isArray(body.Resources) || typeof body.ViewArn !== 'string' || !record(body.Count) ||
      !Number.isInteger(body.Count.TotalResources) || typeof body.Count.Complete !== 'boolean') {
    throw new TypeError('Unexpected Resource Explorer search page.');
  }
  const rows = body.Resources.map(item => {
    if (!record(item) || ['Arn', 'Region', 'ResourceType', 'Service'].some(key => typeof item[key] !== 'string')) {
      throw new TypeError('Unexpected Resource Explorer resource.');
    }
    return {arn: item.Arn, region: item.Region, type: item.ResourceType, service: item.Service, tags: tagText(item)};
  });
  return {rows, viewArn: body.ViewArn, total: body.Count.TotalResources, complete: body.Count.Complete, next: typeof body.NextToken === 'string' ? body.NextToken : ''};
}

// Tags come only from a view that includes the tags property.
export function tagText(item) {
  const property = Array.isArray(item.Properties) ? item.Properties.find(p => record(p) && p.Name === 'tags') : null;
  if (!property || !Array.isArray(property.Data)) return '';
  return property.Data.filter(tag => record(tag) && typeof tag.Key === 'string').map(tag => tag.Key + '=' + String(tag.Value ?? '')).sort().join(', ');
}

export function countLabel(page) {
  return page.total + (page.complete ? '' : '+');
}

// Page tokens of the panel: tokens[i] is the NextToken that fetches page i,
// so the first page has none. pageToken is the token to send for a page, and
// pageTokens keeps the tokens up to the page just shown and stores the token
// that page returned at index + 1, where Next reads it.
export function pageToken(tokens, index) {
  return index > 0 && typeof tokens[index] === 'string' ? tokens[index] : '';
}

export function pageTokens(tokens, index, next) {
  const kept = ['', ...tokens.slice(1, index + 1)];
  return next ? [...kept, next] : kept;
}
