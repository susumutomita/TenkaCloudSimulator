// Native AWS Network Security Manager reads: what the published policies do to
// the web ACLs of the API Gateway stages, and the versions of a resource.
// Resources are created and published on the page of the service, with an SDK or
// in the API reference.
export const nsmKinds = {policy: 'policies', deployment: 'deployments', scope: 'scopes', template: 'templates', rule: 'rules'};
// A longer chain of tokens than this is a broken server, not a long list.
const maxPages = 50;

const capital = text => text[0].toUpperCase() + text.slice(1);
export const nsmOperations = ['ListAggregateResourceSynchronizationStatuses',
  ...Object.entries(nsmKinds).flatMap(([kind, plural]) => ['List' + capital(plural), 'List' + capital(kind) + 'Snapshots'])];

// Whether the selected service is the one this panel reads.
export function nsmPanel(service) {
  return service?.model === 'network-security-manager' && nsmOperations.every(operation => service.operations?.includes(operation));
}

// Follows nextToken until the list ends, keeping the order of the API.
async function pages(request, region, path, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const response = await request(path + (token ? '?nextToken=' + encodeURIComponent(token) : ''), {method: 'GET', signal, redirect: 'error',
      headers: {'X-Simulator-Service': 'network-security-manager', 'X-Simulator-Region': region}});
    const text = await response.text();
    let body = null;
    try { body = JSON.parse(text); } catch { /* reported below with the status */ }
    if (!response.ok) throw Error(body?.message || body?.Message || 'HTTP ' + response.status);
    if (!Array.isArray(body?.[member])) throw Error('Unexpected Network Security Manager response.');
    items.push(...body[member]);
    token = body.nextToken;
    if (!token) return items;
  }
  throw Error('Network Security Manager returned more pages than the console reads.');
}

// What differs on a stage and why the service could not correct it, as text.
export function statusRow(item) {
  const reason = item.outOfSyncReasons?.reasons?.WAF, issue = item.remediationIssues?.issues?.WAF;
  const wrong = reason?.invalidFirewall?.incorrectSingleValueConfigurations || [];
  return {resource: item.resourceArn, status: item.synchronizationStatus,
    reasons: reason?.missingFirewall ? [reason.missingFirewall] : wrong.map(value => value.configurationName + ': ' + value.actualValue + ' → ' + value.expectedValue),
    issue: issue ? issue.issueType + ': ' + issue.message : ''};
}

export const listStatuses = async (request, region, signal) =>
  (await pages(request, region, '/aggregate-sync-statuses', 'resourceSynchronizationStatuses', signal)).map(statusRow);

export const listResources = async (request, region, kind, signal) =>
  (await pages(request, region, '/' + nsmKinds[kind], nsmKinds[kind], signal)).map(item => ({value: item[kind + 'Arn'], label: item[kind + 'Name'], description: item.status}));

export const listVersions = async (request, region, kind, arn, signal) =>
  (await pages(request, region, '/' + nsmKinds[kind] + '/' + encodeURIComponent(arn) + '/snapshots', 'snapshots', signal))
    .map(item => ({arn: item[kind + 'Arn'], version: item.version, created: item.updatedAt}));
