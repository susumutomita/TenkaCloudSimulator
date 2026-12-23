// Pure helpers for the AWS Elemental MediaPackage origin endpoint and
// MediaPackage VOD packaging configuration panels (REST JSON, camelCase wire).
export const PAGE = 10;
const CONTROL = /[\u0000-\u001f\u007f]/;
const text = value => String(value ?? '').trim();

// An empty body (DELETE answers 202 with none) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export async function call(request, service, region, method, path, input, signal) {
  const options = {method, signal, headers: {'X-Simulator-Service': service, 'X-Simulator-Region': region}};
  if (input !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(input);
  }
  const response = await request(path, options);
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// An ID is used in request paths: not empty, no slash, no control character.
function idError(value, label) {
  const id = String(value ?? '');
  if (!id.trim() || id.includes('/') || CONTROL.test(id)) return label + ' must not be empty or contain a slash or control character.';
  return '';
}

// Returns {body} for an HLS CreateOriginEndpoint, or {error}.
export function endpointBody(form) {
  const error = idError(form.id, 'Endpoint ID') || idError(form.channel, 'Channel ID');
  if (error) return {error};
  const body = {id: text(form.id), channelId: text(form.channel), hlsPackage: {}};
  const segment = text(form.segment);
  if (segment) {
    if (!/^[1-9][0-9]{0,3}$/.test(segment)) return {error: 'Enter the segment duration as whole seconds.'};
    body.hlsPackage.segmentDurationSeconds = Number(segment);
  }
  const description = String(form.description ?? '');
  if (CONTROL.test(description)) return {error: 'The description cannot contain control characters.'};
  if (description.trim()) body.description = description.trim();
  return {body};
}

// Returns {body} for an HLS CreatePackagingConfiguration, or {error}.
export function configurationBody(form) {
  const error = idError(form.id, 'Configuration ID') || idError(form.group, 'Packaging group ID');
  if (error) return {error};
  const manifest = text(form.manifest) || 'index';
  if (CONTROL.test(manifest) || manifest.includes('/')) return {error: 'The manifest name cannot contain a slash or control character.'};
  return {body: {id: text(form.id), packagingGroupId: text(form.group), hlsPackage: {hlsManifests: [{manifestName: manifest}]}}};
}

// Paged list path. tokens[0] is always undefined (the first page has no
// token); a returned nextToken is stored at the next page's index.
export const emptyPages = Object.freeze({items: [], tokens: [undefined], page: 0});

export function pagePath(base, filter, pages, index, limit = PAGE) {
  const query = new URLSearchParams({maxResults: String(limit)});
  for (const [key, value] of Object.entries(filter)) if (value) query.set(key, value);
  if (pages.tokens[index]) query.set('nextToken', pages.tokens[index]);
  return base + '?' + query.toString();
}

export function acceptPage(pages, index, items, next) {
  const tokens = pages.tokens.slice(0, index + 1);
  if (next) tokens[index + 1] = next;
  return {items, page: index, tokens};
}

// A response applies only to the filter it was requested for; a new filter
// starts a new epoch and drops the previous filter's rows and tokens.
export function switchFilter(view, filter) {
  return {filter, pages: emptyPages, epoch: view.epoch + 1};
}

export function acceptFor(view, epoch, index, items, next) {
  if (view.epoch !== epoch) return view;
  return {...view, pages: acceptPage(view.pages, index, items, next)};
}

export function packageType(item) {
  return ['hlsPackage', 'dashPackage', 'mssPackage', 'cmafPackage'].find(name => item[name]) || '';
}
