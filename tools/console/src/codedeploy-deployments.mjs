// Native AWS CodeDeploy calls for deployment groups and deployments. The
// simulator deploys to no instance: a deployment ends Failed with NO_INSTANCES
// unless it is stopped first, and a rollback request only records a message.
export const codeDeployTarget = 'CodeDeploy_20141006';
export const codeDeployOperations = ['ListApplications', 'ListDeploymentGroups', 'CreateDeploymentGroup', 'DeleteDeploymentGroup',
  'ListDeployments', 'BatchGetDeployments', 'CreateDeployment', 'StopDeployment'];
export const bundleTypes = ['zip', 'tar', 'tgz'];
const roleArn = /^arn:aws:iam::[0-9]{12}:role\/[A-Za-z0-9+=,.@_/-]{1,576}$/;
const maxPages = 200;
const batchSize = 25;

// Whether the selected service is the one this panel drives.
export function codeDeployPanel(service) {
  return service?.model === 'codedeploy' && codeDeployOperations.every(operation => service.operations?.includes(operation));
}

// Lengths are counted in Unicode characters, as the API counts them.
const characters = text => [...text].length;

// A deployment group name is 1 to 100 characters without a forward slash,
// asterisk or question mark.
export function validGroupName(value) {
  const text = String(value ?? '');
  return characters(text) >= 1 && characters(text) <= 100 && !/[/*?]/.test(text);
}

export function validRole(value) {
  return roleArn.test(String(value ?? ''));
}

export function validRevision(bucket, key) {
  const b = String(bucket ?? ''), k = String(key ?? '');
  return characters(b) >= 1 && characters(b) <= 63 && characters(k) >= 1 && characters(k) <= 1024;
}

// An empty body is a valid answer (HTTP 200 without content or 204). A body
// that is not a JSON object is marked so the caller reports the status.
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
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

// One operation, returning its decoded output.
export async function codeDeployCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': codeDeployTarget + '.' + operation, 'X-Simulator-Service': 'codedeploy', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows nextToken until the list ends, so the console shows what the API lists.
export async function codeDeployPages(request, region, operation, input, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await codeDeployCall(request, region, operation, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output[member]);
    token = output.nextToken;
    if (!token) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

// One page of a deployment group's deployments, newest first: the IDs of
// ListDeployments and their details from BatchGetDeployments, 25 at a time.
export async function deploymentPage(request, region, application, group, token, signal) {
  const input = {applicationName: application, deploymentGroupName: group};
  const listed = await codeDeployCall(request, region, 'ListDeployments', token ? {...input, nextToken: token} : input, signal);
  if (!Array.isArray(listed.deployments)) throw Error('Unexpected ListDeployments response.');
  const byId = new Map();
  for (let start = 0; start < listed.deployments.length; start += batchSize) {
    const output = await codeDeployCall(request, region, 'BatchGetDeployments', {deploymentIds: listed.deployments.slice(start, start + batchSize)}, signal);
    if (!Array.isArray(output.deploymentsInfo)) throw Error('Unexpected BatchGetDeployments response.');
    for (const info of output.deploymentsInfo) byId.set(info.deploymentId, info);
  }
  // A deployment deleted between the two calls is left out.
  return {items: listed.deployments.filter(id => byId.has(id)).map(id => deploymentRow(byId.get(id))), nextToken: listed.nextToken || ''};
}

// The wire sends epoch seconds; anything else is shown as absent.
export function timeText(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(Math.round(seconds * 1000)).toISOString() : '';
}

export function deploymentRow(info) {
  const status = String(info?.status ?? '');
  return {id: String(info?.deploymentId ?? ''), status, created: timeText(info?.createTime), completed: timeText(info?.completeTime),
    error: info?.errorInformation?.code ?? '', rollback: info?.rollbackInfo?.rollbackMessage ?? '',
    stoppable: status === 'Created' || status === 'InProgress'};
}

// Page tokens of a list: the first page has no token, and the token a page
// returns is stored at the index of the page after it.
export function pagerAdvance(tokens, index, nextToken) {
  const next = tokens.slice(0, index + 1);
  if (nextToken) next[index + 1] = nextToken;
  return next;
}

export function groupInput(application, name, role) {
  if (!validGroupName(name)) throw Error('Invalid deployment group name.');
  if (!validRole(role)) throw Error('Invalid service role ARN.');
  return {applicationName: application, deploymentGroupName: name, serviceRoleArn: role};
}

export function deploymentInput(application, group, bucket, key, bundleType) {
  if (!validRevision(bucket, key)) throw Error('Invalid revision location.');
  if (!bundleTypes.includes(bundleType)) throw Error('Unknown bundle type.');
  return {applicationName: application, deploymentGroupName: group, revision: {revisionType: 'S3', s3Location: {bucket, key, bundleType}}};
}

export function stopInput(id, rollback) {
  return rollback ? {deploymentId: id, autoRollbackEnabled: true} : {deploymentId: id};
}

// Only the newest load of a section may report: beginning a load aborts the
// one before it, and a load that is no longer current drops its result.
export function createLatest() {
  let active = null;
  return {
    begin() {
      active?.abort();
      const controller = new AbortController();
      active = controller;
      return {signal: controller.signal, current: () => active === controller};
    },
    cancel() {
      active?.abort();
      active = null;
    },
  };
}

// Loads one section for a selection key. The section is cleared at once, so
// nothing loaded for the previous selection stays visible, and it keeps its
// own error: a later success elsewhere never hides it.
export async function loadSection(latest, key, fetch, apply) {
  const turn = latest.begin();
  apply({key, loading: true, items: [], nextToken: '', error: ''});
  try {
    const result = await fetch(turn.signal);
    if (turn.current()) apply({key, loading: false, items: result.items, nextToken: result.nextToken || '', error: ''});
  } catch (error) {
    if (turn.current()) apply({key, loading: false, items: [], nextToken: '', error: error.message});
  }
}

// A write is sent for the selection it was started for; when the selection
// changed meanwhile, its result is not reported against the new one.
export async function runWrite(selection, key, work, report) {
  report({key, busy: true, error: '', done: ''});
  try {
    const done = await work();
    if (selection() === key) report({key, busy: false, error: '', done});
    return selection() === key;
  } catch (error) {
    if (selection() === key) report({key, busy: false, error: error.message, done: ''});
    return false;
  }
}
