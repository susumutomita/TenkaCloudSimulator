// Pure helpers of the AWS User Notifications panel. Paths follow the official
// REST routes; every list is read page by page with the returned nextToken.
const page = (path, token, extra = {}) => {
  const query = new URLSearchParams({...extra, ...(token ? {nextToken: token} : {})}).toString();
  return path + (query ? '?' + query : '');
};

export const configsPath = token => page('/notification-configurations', token);
export const configPath = arn => '/notification-configurations/' + encodeURIComponent(arn);
export const rulesPath = (config, token) => page('/event-rules', token, {notificationConfigurationArn: config});
export const rulePath = arn => '/event-rules/' + encodeURIComponent(arn);
export const channelsPath = (config, token) => page('/channels', token, {notificationConfigurationArn: config});
export const channelPath = (action, arn) => '/channels/' + action + '/' + encodeURIComponent(arn);
export const eventsPath = token => page('/notification-events', token);
export const eventPath = arn => '/notification-events/' + encodeURIComponent(arn);

// A 200 or 201 with an empty body (Delete, Associate, Disassociate) is valid.
export function parseBody(text) {
  if (!text) return {};
  const value = JSON.parse(text);
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw Error('Invalid response body.');
  return value;
}

export const errorText = (status, body) => (body.message || body.Message || 'HTTP ' + status) + (body.__type ? ' (' + body.__type + ')' : '');

// Pager: the first page is tokenless; each returned nextToken is stored at
// the index of the page it opens.
export const firstPage = () => ({tokens: [''], index: 0});
export function loaded(pager, nextToken) {
  const tokens = pager.tokens.slice(0, pager.index + 1);
  if (nextToken) tokens[pager.index + 1] = nextToken;
  return {tokens, index: pager.index};
}
export const hasNext = pager => pager.index + 1 < pager.tokens.length;
export const nextPage = pager => hasNext(pager) ? {tokens: pager.tokens, index: pager.index + 1} : pager;
export const previousPage = pager => ({tokens: pager.tokens, index: Math.max(0, pager.index - 1)});
export const currentToken = pager => pager.tokens[pager.index];

const text = value => typeof value === 'string';

function list(data, member) {
  if (!Array.isArray(data?.[member])) throw Error('Invalid ' + member + ' response.');
  return data[member];
}

export function configRows(data) {
  return list(data, 'notificationConfigurations').map(item => {
    if (!['arn', 'name', 'status', 'creationTime'].every(name => text(item?.[name]))) throw Error('Invalid notification configuration.');
    return {arn: item.arn, name: item.name, description: item.description || '', status: item.status,
      aggregation: item.aggregationDuration || '', created: item.creationTime};
  });
}

export function regionStatuses(summary) {
  return Object.entries(summary || {}).sort(([a], [b]) => a.localeCompare(b))
    .map(([region, value]) => ({region, status: value?.status || '', reason: value?.reason || ''}));
}

export function ruleRows(data) {
  return list(data, 'eventRules').map(item => {
    if (!['arn', 'source', 'eventType'].every(name => text(item?.[name])) || !Array.isArray(item.regions)) throw Error('Invalid event rule.');
    return {arn: item.arn, source: item.source, eventType: item.eventType, pattern: item.eventPattern || '', regions: regionStatuses(item.statusSummaryByRegion)};
  });
}

export function channelRows(data) {
  return list(data, 'channels').map(arn => {
    if (!text(arn)) throw Error('Invalid channel.');
    return {arn};
  });
}

export function eventRows(data) {
  return list(data, 'notificationEvents').map(item => {
    const summary = item?.notificationEvent;
    if (!text(item?.arn) || !text(item.creationTime) || !text(summary?.messageComponents?.headline)) throw Error('Invalid notification event.');
    return {arn: item.arn, config: item.notificationConfigurationArn, created: item.creationTime, headline: summary.messageComponents.headline,
      source: summary.sourceEventMetadata?.source || '', type: summary.notificationType || '', status: summary.eventStatus || ''};
  });
}

// The en_US text of a text part referenced by a message component.
export function eventText(content, reference) {
  return content?.textParts?.[reference]?.textByLocale?.en_US || '';
}

export function eventDetail(data) {
  const content = data?.content;
  if (!text(data?.arn) || !content?.messageComponents) throw Error('Invalid notification event.');
  const parts = content.messageComponents;
  return {arn: data.arn, headline: eventText(content, parts.headline), description: eventText(content, parts.completeDescription),
    dimensions: (parts.dimensions || []).map(d => ({name: eventText(content, d.name), value: eventText(content, d.value)})),
    occurred: content.sourceEventMetadata?.eventOccurrenceTime || '', region: content.sourceEventMetadata?.eventOriginRegion || ''};
}

export const splitRegions = value => value.split(/[\s,]+/).filter(Boolean);
