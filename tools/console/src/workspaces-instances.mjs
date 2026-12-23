// Native Amazon WorkSpaces Instances (WorkSpaces Core Managed Instances) calls.
// The simulator keeps control-plane records only: no EC2 instance or EBS
// volume exists, so an instance is created with an empty ManagedInstance and
// a volume with an Availability Zone only.
export const wsiTarget = 'EUCMIFrontendAPIService';
export const wsiOperations = ['ListWorkspaceInstances', 'GetWorkspaceInstance', 'CreateWorkspaceInstance', 'DeleteWorkspaceInstance',
  'ListTagsForResource', 'CreateVolume', 'DeleteVolume', 'AssociateVolume', 'DisassociateVolume'];
const maxPages = 200;

// Whether the selected service is the one this panel drives.
export function wsiPanel(service) {
  return service?.model === 'workspaces-instances' && wsiOperations.every(operation => service.operations?.includes(operation));
}

// An empty body is a valid answer (HTTP 200 without content). A body that is
// not a JSON object is marked so the caller reports the status instead.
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
  const message = body && !body.unreadable && (body.Message || body.message);
  const code = body && !body.unreadable && String(body.__type || '').split('#').pop();
  return message ? (code ? code + ': ' + message : message) : 'HTTP ' + status;
}

// The console's shared request throws "<status>: <body>" for a refusal and
// reads only a lowercase message; this API's errors carry Message, so the
// body is read again for the code and message.
export function readFailure(error) {
  const match = /^(\d{3}): ([\s\S]*)$/.exec(error?.message || '');
  if (!match || error.name === 'AbortError') return error;
  const body = readBody(match[2]);
  if (body.unreadable || !body.__type) return error;
  const failure = Error(errorMessage(Number(match[1]), body));
  failure.code = String(body.__type).split('#').pop();
  return failure;
}

// One operation, returning its decoded output.
export async function wsiCall(request, region, operation, input, signal) {
  let response;
  try {
    response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
      headers: {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': wsiTarget + '.' + operation,
        'X-Simulator-Service': 'workspaces-instances', 'X-Simulator-Region': region}});
  } catch (error) {
    throw readFailure(error);
  }
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) {
    const failure = Error(errorMessage(response.status, body));
    if (!body.unreadable && body.__type) failure.code = String(body.__type).split('#').pop();
    throw failure;
  }
  return body;
}

// Follows NextToken until the list ends, so the console shows what the API
// lists. The first request carries no token; each later one carries the token
// the previous page returned.
export async function listInstances(request, region, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await wsiCall(request, region, 'ListWorkspaceInstances', token ? {NextToken: token} : {}, signal);
    if (!Array.isArray(output.WorkspaceInstances)) throw Error('Unexpected ListWorkspaceInstances response.');
    items.push(...output.WorkspaceInstances);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error('ListWorkspaceInstances did not finish within ' + maxPages + ' pages.');
}

// "key=value" per line; a line without "=" is a key without a value. Blank
// lines are skipped.
export function parseTags(text) {
  return String(text || '').split('\n').map(line => line.trim()).filter(Boolean).map(line => {
    const at = line.indexOf('=');
    return at < 0 ? {Key: line} : {Key: line.slice(0, at).trim(), Value: line.slice(at + 1).trim()};
  });
}

export function formatTags(tags) {
  return (tags || []).map(tag => tag.Value === undefined ? tag.Key : tag.Key + '=' + tag.Value).join(', ');
}

// Loads the state and tags of the selected instance. Selecting another
// instance aborts the earlier load, and an answer for an instance that is no
// longer selected is dropped, so a detail is never shown under another
// selection.
export function detailLoader(request) {
  let current = null;
  return {
    select(region, id) {
      current?.controller.abort();
      if (!id) {current = null; return Promise.resolve(null);}
      const mine = {id, controller: new AbortController()};
      current = mine;
      const signal = mine.controller.signal;
      return Promise.all([
        wsiCall(request, region, 'GetWorkspaceInstance', {WorkspaceInstanceId: id}, signal),
        wsiCall(request, region, 'ListTagsForResource', {WorkspaceInstanceId: id}, signal),
      ]).then(
        ([instance, tags]) => current === mine ? {id, state: instance.ProvisionState, tags: tags.Tags || []} : null,
        error => {if (current !== mine) return null; throw error;});
    },
    current() {return current?.id || '';},
    cancel() {current?.controller.abort(); current = null;},
  };
}
