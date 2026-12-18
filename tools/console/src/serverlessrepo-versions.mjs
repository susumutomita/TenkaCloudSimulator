// Native Serverless Application Repository calls for the versions of one
// application. Every value shown comes from a response of the simulator's own
// REST API and is checked against the application it was asked for.
export const serverlessRepoVersionOperations = ['ListApplicationVersions'];

const applicationId = /^arn:aws:serverlessrepo:([a-z0-9-]+):([0-9]{12}):applications\/[a-zA-Z0-9-]{1,140}$/;
const semver = /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$/;
// An application holds at most 100 local versions, listed 100 per page.
const maxPages = 5;

// The application of a GetApplication detail row, or null when the row is not
// an application of the selected Region that this panel can address.
export function serverlessRepoApplication(service, resource, detail, region) {
  if (service?.model !== 'serverlessrepo' || resource?.kind !== 'application' ||
      !serverlessRepoVersionOperations.every(operation => service.operations?.includes(operation))) return null;
  const id = detail?.applicationId, match = typeof id === 'string' ? applicationId.exec(id) : null;
  if (!match || match[1] !== region || typeof detail.name !== 'string' || !id.endsWith('/' + detail.name)) return null;
  return {id, name: detail.name};
}

export function versionRow(application, item) {
  if (!item || typeof item !== 'object' || item.applicationId !== application.id || typeof item.semanticVersion !== 'string' ||
      item.semanticVersion.length > 255 || !semver.test(item.semanticVersion) || typeof item.creationTime !== 'string' || !item.creationTime ||
      (item.sourceCodeUrl !== undefined && typeof item.sourceCodeUrl !== 'string')) throw Error('Invalid application version.');
  return {version: item.semanticVersion, created: item.creationTime, source: item.sourceCodeUrl || ''};
}

async function get(request, region, path, signal) {
  const response = await request(path, {method: 'GET', signal, redirect: 'error', headers: {'X-Simulator-Service': 'serverlessrepo', 'X-Simulator-Region': region}});
  let body = null;
  // A 204 or any other empty body is read as no document, never as a list.
  try { const text = await response.text(); body = text ? JSON.parse(text) : null; } catch { body = null; }
  if (response.ok === false) throw Error(typeof body?.message === 'string' && body.message ? body.message : 'Serverless Application Repository returned HTTP ' + response.status + '.');
  return body;
}

// Reads every page of ListApplicationVersions, following each token once.
export async function listVersions(request, region, application, signal) {
  const rows = [], tokens = new Set(), base = '/applications/' + encodeURIComponent(application.id) + '/versions';
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('The application returned more pages than it can hold.');
    const output = await get(request, region, token ? base + '?nextToken=' + encodeURIComponent(token) : base, signal);
    if (!Array.isArray(output?.versions)) throw Error('Invalid application version list.');
    for (const item of output.versions) rows.push(versionRow(application, item));
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.versions.length) throw Error('Invalid application version page token.');
    tokens.add(token);
  }
}

// Nested applications of the latest version, from ListApplicationDependencies.
export const serverlessRepoDependencyOperation = 'ListApplicationDependencies';
const nestedApplicationId = /^arn:aws(-[a-z]+)*:serverlessrepo:[a-z]{2}(-[a-z]+)+-[0-9]:[0-9]{12}:applications\/[a-zA-Z0-9-]{1,140}$/;
// A version holds at most 500 resources, listed 100 per page.
const maxDependencyPages = 6;

export function dependencyRow(item) {
  if (!item || typeof item !== 'object' || typeof item.applicationId !== 'string' || !nestedApplicationId.test(item.applicationId) ||
      typeof item.semanticVersion !== 'string' || !item.semanticVersion || item.semanticVersion.length > 255) throw Error('Invalid nested application.');
  return {key: item.applicationId + '@' + item.semanticVersion, application: item.applicationId, version: item.semanticVersion};
}

// Reads every page of ListApplicationDependencies for the latest version,
// following each token once.
export async function listDependencies(request, region, application, signal) {
  const rows = [], tokens = new Set(), base = '/applications/' + encodeURIComponent(application.id) + '/dependencies';
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxDependencyPages) throw Error('The version returned more pages than it can hold.');
    const output = await get(request, region, token ? base + '?nextToken=' + encodeURIComponent(token) : base, signal);
    if (!Array.isArray(output?.dependencies)) throw Error('Invalid nested application list.');
    for (const item of output.dependencies) rows.push(dependencyRow(item));
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.dependencies.length) throw Error('Invalid nested application page token.');
    tokens.add(token);
  }
}
