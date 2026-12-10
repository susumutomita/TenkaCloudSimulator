// Native CodeArtifact calls for the generic packages of one repository. Every
// value shown comes from a response of the simulator's own REST API and is
// checked against the repository it was asked for before it is displayed.
export const codeArtifactPackageOperations = ['ListPackages', 'ListPackageVersions'];

const domainName = /^[a-z][a-z0-9-]{0,48}[a-z0-9]$/;
const repositoryName = /^[A-Za-z0-9][A-Za-z0-9._-]{1,99}$/;
const part = /^[^#/\s]{1,255}$/;
const revision = /^\S{1,50}$/;
const isPart = value => typeof value === 'string' && part.test(value);
const statuses = ['Published', 'Unfinished', 'Unlisted', 'Archived', 'Disposed'];
// A repository holds at most 50 local packages and a package 50 versions.
const maxPages = 20;

// The repository of a DescribeRepository detail row, or null when the row is
// not a repository of the selected Region that this panel can address.
export function codeArtifactRepository(service, resource, detail, region) {
  if (service?.model !== 'codeartifact' || resource?.kind !== 'repository' ||
      !codeArtifactPackageOperations.every(operation => service.operations?.includes(operation))) return null;
  const name = detail?.name, domain = detail?.domainName, arn = detail?.arn;
  if (typeof name !== 'string' || !repositoryName.test(name) || typeof domain !== 'string' || !domainName.test(domain) ||
      typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'codeartifact' || parts[3] !== region ||
      !/^[0-9]{12}$/.test(parts[4]) || parts[5] !== 'repository/' + domain + '/' + name) return null;
  return {name, domain, arn};
}

async function post(request, region, path, query, signal) {
  const response = await request(path + '?' + new URLSearchParams(query).toString(),
    {method: 'POST', signal, redirect: 'error', headers: {'X-Simulator-Service': 'codeartifact', 'X-Simulator-Region': region}});
  let body;
  try { body = await response.json(); } catch { body = null; }
  // An API error is shown as the service reported it, not as a malformed list.
  if (response.ok === false) throw Error(typeof body?.message === 'string' && body.message ? body.message : 'CodeArtifact returned HTTP ' + response.status + '.');
  return body;
}

// Reads every page of one list, following each token once.
async function pages(request, region, path, query, member, row, signal) {
  const rows = [], tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('CodeArtifact returned more pages than a repository can hold.');
    const output = await post(request, region, path, token ? {...query, 'next-token': token} : query, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid CodeArtifact list.');
    for (const item of output[member]) rows.push(row(item));
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output[member].length) throw Error('Invalid CodeArtifact page token.');
    tokens.add(token);
  }
}

export function packageRow(item) {
  if (!item || typeof item !== 'object' || item.format !== 'generic' || !isPart(item.namespace) || !isPart(item.package))
    throw Error('Invalid CodeArtifact package.');
  return {key: item.namespace + '/' + item.package, namespace: item.namespace, name: item.package};
}

export function versionRow(item) {
  if (!item || typeof item !== 'object' || !isPart(item.version) || !statuses.includes(item.status) || typeof item.revision !== 'string' || !revision.test(item.revision))
    throw Error('Invalid CodeArtifact package version.');
  return {version: item.version, status: item.status, revision: item.revision};
}

export function listPackages(request, region, repository, signal) {
  return pages(request, region, '/v1/packages', {domain: repository.domain, repository: repository.name}, 'packages', packageRow, signal);
}

export function listVersions(request, region, repository, pkg, signal) {
  return pages(request, region, '/v1/package/versions', {domain: repository.domain, repository: repository.name,
    format: 'generic', namespace: pkg.namespace, package: pkg.name}, 'versions', versionRow, signal);
}
