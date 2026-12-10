// Pure helpers for the AWS End User Messaging Social panel.
export const SIGNING_NAME = 'social-messaging';
export const PAGE_LIMIT = 50;

export function listPath(token) {
  return '/v1/whatsapp/waba/list' + (token ? '?nextToken=' + encodeURIComponent(token) : '');
}

export function detailPath(id) {
  return '/v1/whatsapp/waba/details?id=' + encodeURIComponent(id);
}

// A body may be empty (204 or an empty 200); an empty body is {}.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

export function errorMessage(body, status) {
  return body.message || body.Message || body.__type || 'HTTP ' + status;
}

// Follows nextToken until it is absent: the first request carries no token and
// each later request carries the token the previous page returned. It stops at
// PAGE_LIMIT pages and reports the list as truncated rather than complete.
export async function collectPages(fetchPage) {
  const items = [];
  let token;
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetchPage(token);
    items.push(...(result.linkedAccounts || []));
    token = result.nextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// linkDate is epoch seconds on the rest-json wire.
export function formatTime(seconds) {
  return seconds === undefined || seconds === null ? '' : new Date(Number(seconds) * 1000).toISOString();
}

function destinations(list) {
  return (list || []).map(d => d.eventDestinationArn).join(', ');
}

export function accountRows(accounts) {
  return accounts.map(a => ({id: a.id, arn: a.arn, metaId: a.wabaId, status: a.registrationStatus,
    linked: formatTime(a.linkDate), destination: destinations(a.eventDestinations)}));
}

export function phoneRows(account) {
  return (account?.phoneNumbers || []).map(p => ({id: p.phoneNumberId, number: p.phoneNumber,
    display: p.displayPhoneNumber || '', metaId: p.metaPhoneNumberId, localization: p.dataLocalizationRegion || ''}));
}

// After the list reloads, the selection stays only if its account is still
// listed; a disassociated account's phone numbers must not stay on screen.
export function keptSelection(rows, selected) {
  return selected && rows.some(row => row.id === selected) ? selected : '';
}

// Tracks the latest request of one section. A response is applied only when
// it answers the request that is still current, so a slow answer for an
// earlier selection never overwrites the newer one.
export function latestOnly() {
  let current = 0;
  let controller = null;
  return {
    begin() {
      if (controller) controller.abort();
      controller = typeof AbortController === 'function' ? new AbortController() : null;
      current += 1;
      return {id: current, signal: controller?.signal};
    },
    isCurrent(ticket) {
      return ticket.id === current;
    },
    cancel() {
      if (controller) controller.abort();
      controller = null;
      current += 1;
    },
  };
}
