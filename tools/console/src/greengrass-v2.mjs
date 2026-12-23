// Pure helpers of the AWS IoT Greengrass V2 panel. They talk to the actual
// control plane through the console's request function and invent no data.
export const greengrassOperations = ['CreateComponentVersion', 'ListComponents', 'ListComponentVersions', 'DeleteComponent',
  'CreateDeployment', 'ListDeployments', 'CancelDeployment', 'DeleteDeployment', 'ListCoreDevices'];

export function headers(region) {
  return {'Content-Type': 'application/json', 'X-Simulator-Service': 'greengrass', 'X-Simulator-Region': region};
}

// Deletes answer 204 with an empty body.
export function parseBody(text) { return text ? JSON.parse(text) : {}; }

export function listPath(base, nextToken, extra = {}) {
  const query = new URLSearchParams(extra);
  if (nextToken) query.set('nextToken', nextToken);
  const text = query.toString();
  return text ? base + '?' + text : base;
}

function failure(response, body) {
  return new Error(body.message || body.Message || 'HTTP ' + response.status);
}

// Reads one page; the first page is requested without a token.
export async function fetchPage(request, region, base, member, nextToken, extra, signal) {
  const response = await request(listPath(base, nextToken, extra), {method: 'GET', headers: headers(region), signal});
  const body = parseBody(await response.text());
  if (!response.ok) throw failure(response, body);
  return {items: Array.isArray(body[member]) ? body[member] : [], next: typeof body.nextToken === 'string' ? body.nextToken : ''};
}

// tokens[i] fetches page i; page 0 has none.
export function nextPage(tokens, index, next) {
  const result = tokens.slice(0, index + 1);
  if (next) result[index + 1] = next;
  return result;
}

// Follows every nextToken so a list shows everything the API lists.
export async function collect(request, region, base, member, extra, signal) {
  const all = [];
  let cursor = '';
  do {
    const page = await fetchPage(request, region, base, member, cursor, extra, signal);
    all.push(...page.items);
    cursor = page.next;
  } while (cursor);
  return all;
}

export async function send(request, region, path, method, body, signal) {
  const response = await request(path, {method, headers: headers(region), signal, body: body === undefined ? undefined : JSON.stringify(body)});
  const parsed = parseBody(await response.text());
  if (!response.ok) throw failure(response, parsed);
  return parsed;
}

export const componentPath = (arn, suffix = '') => '/greengrass/v2/components/' + encodeURIComponent(arn) + suffix;
export const deploymentPath = (id, suffix = '') => '/greengrass/v2/deployments/' + encodeURIComponent(id) + suffix;

// The recipe blob travels as base64 of its UTF-8 bytes.
export function recipeBody(text) {
  const bytes = new TextEncoder().encode(text);
  let binary = '';
  for (const b of bytes) binary += String.fromCharCode(b);
  return {inlineRecipe: btoa(binary)};
}

// One component per line, written name=version.
export function deploymentBody(form) {
  const components = {};
  for (const raw of form.components.split('\n')) {
    const line = raw.trim();
    if (!line) continue;
    const at = line.indexOf('=');
    const name = at > 0 ? line.slice(0, at).trim() : '', version = at > 0 ? line.slice(at + 1).trim() : '';
    if (!name || !version) throw new Error('Write each component as name=version: ' + line);
    if (components[name]) throw new Error('The component ' + name + ' is listed twice.');
    components[name] = {componentVersion: version};
  }
  const body = {targetArn: form.target.trim(), components};
  if (form.name.trim()) body.deploymentName = form.name.trim();
  return body;
}

// versionLoader loads the versions of the selected component. Selecting
// another component aborts the earlier load, and a result that arrives
// after another selection is dropped, so one component's versions never
// show under another.
export function versionLoader(request, region, publish) {
  let current = null;
  return {
    select(arn) {
      if (current) current.controller.abort();
      if (!arn) {current = null; publish(null, [], null); return Promise.resolve();}
      const mine = {arn, controller: new AbortController()};
      current = mine;
      publish(arn, [], null);
      return collect(request, region, componentPath(arn, '/versions'), 'componentVersions', {}, mine.controller.signal)
        .then(items => {if (current === mine) publish(arn, items, null);},
          error => {if (current === mine && !mine.controller.signal.aborted) publish(arn, [], error.message);});
    },
    selected() { return current?.arn ?? null; },
    abort() { if (current) current.controller.abort(); current = null; }
  };
}
