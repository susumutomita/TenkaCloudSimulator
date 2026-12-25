// Native Amazon Elastic VMware Service calls. A self-deployed environment has
// its VLAN subnets and is CREATED; one with a VCF version is never deployed, so it
// stays CREATING and its hosts and VLANs cannot be listed. Environments are
// created with an SDK because the request needs at least ten VLAN CIDR blocks.
export const evsTarget = 'AmazonElasticVMwareService';
export const evsOperations = ['ListEnvironments', 'GetEnvironment', 'DeleteEnvironment', 'ListEnvironmentHosts', 'ListEnvironmentVlans', 'DeleteEnvironmentHost'];
const maxPages = 200;

// Whether the selected service is the one this panel drives.
export function evsPanel(service) {
  return service?.model === 'evs' && evsOperations.every(operation => service.operations?.includes(operation));
}

// An empty body is a valid answer (HTTP 200 without content or 204). A body
// that is not JSON is marked so the caller reports the status, not a parser error.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  const message = body && !body.unreadable && (body.message || body.Message);
  const code = body && !body.unreadable && String(body.__type || '').split('#').pop();
  return message ? (code ? code + ': ' + message : message) : 'HTTP ' + status;
}

// One operation, returning its decoded output.
export async function evsCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': evsTarget + '.' + operation, 'X-Simulator-Service': 'evs', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) {
    const failure = Error(errorMessage(response.status, body));
    if (!body.unreadable && body.__type) failure.code = String(body.__type).split('#').pop();
    if (!body.unreadable && typeof body.reason === 'string') failure.reason = body.reason;
    throw failure;
  }
  return body;
}

// Follows nextToken until the list ends, so the console shows what the API
// lists. The first request carries no token; each later one carries the token
// the previous page returned.
export async function listEnvironments(request, region, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await evsCall(request, region, 'ListEnvironments', token ? {nextToken: token} : {}, signal);
    if (!Array.isArray(output.environmentSummaries)) throw Error('Unexpected ListEnvironments response.');
    items.push(...output.environmentSummaries);
    token = output.nextToken;
    if (!token) return items;
  }
  throw Error('ListEnvironments did not finish within ' + maxPages + ' pages.');
}

export function formatTime(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '';
}

// The rows of the detail view, in a fixed order; absent members are left out.
export function detailRows(environment) {
  if (!environment) return [];
  const rows = [
    ['ID', environment.environmentId], ['ARN', environment.environmentArn], ['Name', environment.environmentName],
    ['State', environment.environmentState], ['Status', environment.environmentStatus], ['State details', environment.stateDetails], ['VCF version', environment.vcfVersion],
    ['VPC', environment.vpcId], ['Service access subnet', environment.serviceAccessSubnetId],
    ['Security groups', environment.serviceAccessSecurityGroups?.securityGroups?.join(', ')],
    ['Route server peers', environment.connectivityInfo?.privateRouteServerPeerings?.join(', ')],
    ['KMS key', environment.kmsKeyId], ['Broadcom site ID', environment.siteId],
    ['vCenter', environment.vcfHostnames?.vCenter], ['SDDC Manager', environment.vcfHostnames?.sddcManager],
    ['Created', formatTime(environment.createdAt)], ['Modified', formatTime(environment.modifiedAt)],
  ];
  return rows.filter(([, value]) => value !== undefined && value !== '').map(([label, value]) => ({label, value: String(value)}));
}

// Loads the detail of the selected environment. Selecting another environment
// aborts the earlier load, and an answer for an environment that is no longer
// selected is dropped, so a detail is never shown under another selection.
export function detailLoader(request) {
  let current = null;
  return {
    select(region, id) {
      current?.controller.abort();
      if (!id) {current = null; return Promise.resolve(null);}
      const mine = {id, controller: new AbortController()};
      current = mine;
      return evsCall(request, region, 'GetEnvironment', {environmentId: id}, mine.controller.signal).then(
        output => current === mine ? {id, environment: output.environment} : null,
        error => {if (current !== mine) return null; throw error;});
    },
    cancel() {current?.controller.abort(); current = null;},
  };
}

// The hosts and VLANs of an environment, which fit in one page each.
// The documented ValidationException for a list on an environment that is
// still initializing (reason other, the simulator's state refusal); the panel
// shows it as a notice instead of an empty host list. Any other failure (an
// input refusal such as a malformed ID, access denied, a missing environment,
// a server or transport error) is thrown so the panel reports it as an error.
// The shared console request sets code from X-Amzn-ErrorType and reason from
// the body; evsCall sets both from the body.
export async function hostsAnswer(request, region, id, signal) {
  try {
    const {environmentHosts = []} = await evsCall(request, region, 'ListEnvironmentHosts', {environmentId: id}, signal);
    const {environmentVlans = []} = await evsCall(request, region, 'ListEnvironmentVlans', {environmentId: id}, signal);
    return {hosts: environmentHosts, vlans: environmentVlans};
  } catch (error) {
    if (error.code === 'ValidationException' && error.reason === 'other') return {refused: error.message};
    throw error;
  }
}
