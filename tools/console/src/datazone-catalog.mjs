// Pure helpers for the Amazon DataZone catalog panel. The panel calls the same REST API as SDKs
// and Scalar: it lists domains and projects, publishes assets, searches listings and records
// subscription requests, decisions and subscriptions. Nothing is granted by a subscription.

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Amazon DataZone response.');
  return value;
}

/** Error text of a failure: the error type header and the message, or the status. */
export function errorText(status, body, type) {
  const message = body.message || body.Message || 'HTTP ' + status;
  const code = (type || '').split(':')[0];
  return code ? code + ': ' + message : message;
}

/** The request of one call. Query members without a value are left out. */
export function dzRequest(method, path, region, {query, body} = {}) {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query || {})) if (value !== undefined && value !== '') params.append(key, value);
  const text = params.toString();
  const headers = {'X-Simulator-Service': 'datazone', 'X-Simulator-Region': region};
  const options = {method, headers};
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  return {path: path + (text ? '?' + text : ''), options};
}

export const domainPath = domain => '/v2/domains/' + encodeURIComponent(domain);

/**
 * Read every page of a list. The first request carries no token; the nextToken a page returns is
 * sent with the next request. Stops after maxPages and reports that more exist.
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

const items = pages => pages.flatMap(page => Array.isArray(page.items) ? page.items : []);

export const domainOptions = pages => items(pages).map(d => ({value: d.id, label: d.name + ' (' + d.id + ')'}));

export const projectOptions = pages => items(pages).map(p => ({value: p.id, label: p.name + ' (' + p.id + ')', description: p.createdBy}));

export function listingRows(pages) {
  return items(pages).map(item => item.assetListing).filter(Boolean).map(l => ({
    id: l.listingId, revision: l.listingRevision, name: l.name, description: l.description || '', asset: l.entityId,
    assetRevision: l.entityRevision, type: l.entityType, owner: l.owningProjectId
  }));
}

export function requestRows(pages) {
  return items(pages).map(r => {
    const listing = (r.subscribedListings || [])[0] || {};
    const principal = ((r.subscribedPrincipals || [])[0] || {}).project || {};
    return {id: r.id, status: r.status, reason: r.requestReason, listing: listing.name || listing.id, listingRevision: listing.revision,
      publisher: listing.ownerProjectName || listing.ownerProjectId, subscriber: principal.name || principal.id,
      comment: r.decisionComment || '', requester: r.createdBy};
  });
}

export function subscriptionRows(pages) {
  return items(pages).map(s => ({
    id: s.id, status: s.status, listing: s.subscribedListing?.name || s.subscribedListing?.id, listingRevision: s.subscribedListing?.revision,
    publisher: s.subscribedListing?.ownerProjectName || s.subscribedListing?.ownerProjectId,
    subscriber: s.subscribedPrincipal?.project?.name || s.subscribedPrincipal?.project?.id, request: s.subscriptionRequestId
  }));
}

export function statusType(status) {
  if (status === 'ACCEPTED' || status === 'APPROVED' || status === 'ACTIVE') return 'success';
  if (status === 'REJECTED' || status === 'REVOKED') return 'stopped';
  if (status === 'PENDING') return 'pending';
  return 'info';
}

/** CreateAssetType input: a custom type without forms, owned by the project. */
export const assetTypeInput = (project, name, description) =>
  description ? {name, owningProjectIdentifier: project, formsInput: {}, description} : {name, owningProjectIdentifier: project, formsInput: {}};

/** CreateAsset input of a custom type in the project. */
export function assetInput(project, name, type, description, token) {
  const input = {name, owningProjectIdentifier: project, typeIdentifier: type, clientToken: token};
  if (description) input.description = description;
  return input;
}

/** CreateListingChangeSet input; PUBLISH lists the latest revision. */
export const changeSetInput = (action, asset, token) => ({action, entityType: 'ASSET', entityIdentifier: asset, clientToken: token});

/** CreateSubscriptionRequest input for one listing and one project. */
export const subscriptionRequestInput = (listing, project, reason, token) => ({requestReason: reason, clientToken: token,
  subscribedListings: [{identifier: listing}], subscribedPrincipals: [{project: {identifier: project}}]});

/** Accept or reject input; an empty comment is left out. */
export const decisionInput = comment => comment ? {decisionComment: comment} : {};

/** A random client token, unique enough for one console request. */
export function newToken() {
  return 'console-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
}

/**
 * Tracks the selection a load belongs to. begin() starts a load for a key and aborts the previous
 * one; current(load) is true only while that load is the latest for the selected key.
 */
export function latestGuard() {
  let latest = null;
  return {
    begin(key) {
      if (latest) latest.controller.abort();
      latest = {key, controller: new AbortController()};
      return latest;
    },
    current(load) {
      return latest === load && !load.controller.signal.aborted;
    },
    clear() {
      if (latest) latest.controller.abort();
      latest = null;
    },
    key() {
      return latest ? latest.key : null;
    }
  };
}

/**
 * Load one list of the selected domain and project into its own sink ({loading, rows, error}).
 * A failure of one list neither stops nor hides another; isCurrent drops a superseded result.
 */
export async function loadInto(read, isCurrent, sink) {
  sink.error(null); sink.loading(true);
  try {
    const result = await read();
    if (isCurrent()) sink.rows(result);
  } catch (error) {
    if (isCurrent()) sink.error(error.message);
  } finally {
    if (isCurrent()) sink.loading(false);
  }
}
