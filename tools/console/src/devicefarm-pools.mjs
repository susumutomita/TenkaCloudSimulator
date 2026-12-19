// Pure helpers of the AWS Device Farm device pool panel. The panel sends the
// same JSON 1.1 operations an SDK sends and shows only what they return.

export const dfTarget = 'DeviceFarm_20150623';
// AWS serves the Device Farm API from US West (Oregon) only.
export const dfRegion = 'us-west-2';
export const dfPageLimit = 50;
export const dfOperations = ['ListProjects', 'ListDevicePools', 'CreateDevicePool', 'DeleteDevicePool'];

// Operators the pinned model documents for each rule attribute.
export const dfRuleOperators = {
  APPIUM_VERSION: ['CONTAINS'], ARN: ['EQUALS', 'IN', 'NOT_IN'], AVAILABILITY: ['EQUALS'], FLEET_TYPE: ['EQUALS'],
  FORM_FACTOR: ['EQUALS', 'IN', 'NOT_IN'], INSTANCE_ARN: ['IN', 'NOT_IN'], INSTANCE_LABELS: ['CONTAINS'],
  MANUFACTURER: ['EQUALS', 'IN', 'NOT_IN'], MODEL: ['CONTAINS', 'EQUALS', 'IN', 'NOT_IN'],
  OS_VERSION: ['EQUALS', 'GREATER_THAN', 'GREATER_THAN_OR_EQUALS', 'IN', 'LESS_THAN', 'LESS_THAN_OR_EQUALS', 'NOT_IN'],
  PLATFORM: ['EQUALS', 'IN', 'NOT_IN'], REMOTE_ACCESS_ENABLED: ['EQUALS'], REMOTE_DEBUG_ENABLED: ['EQUALS'],
};

export function dfRequest(operation, input = {}) {
  return {path: '/', options: {method: 'POST', redirect: 'error', headers: {
    'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': dfTarget + '.' + operation,
    'X-Simulator-Service': 'devicefarm', 'X-Simulator-Region': dfRegion}, body: JSON.stringify(input)}};
}

// dfCall sends one operation and returns its parsed output. An empty body is
// an empty output; an error response is thrown with the service's message.
export async function dfCall(request, operation, input, signal) {
  const {path, options} = dfRequest(operation, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// dfAll follows nextToken until the service stops sending one. A list that
// still has a token after dfPageLimit pages is reported as truncated.
export async function dfAll(request, operation, member, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < dfPageLimit; page += 1) {
    const output = await dfCall(request, operation, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS Device Farm ' + operation + ' response.');
    items.push(...output[member]);
    token = output.nextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function projectRows(items) {
  return items.map(item => {
    if (typeof item?.arn !== 'string') throw Error('Invalid project.');
    return {arn: item.arn, name: item.name ?? ''};
  });
}

export function poolRows(items) {
  return items.map(item => {
    if (typeof item?.arn !== 'string' || !Array.isArray(item.rules)) throw Error('Invalid device pool.');
    return {arn: item.arn, name: item.name ?? '', type: item.type || '', description: item.description ?? '',
      maxDevices: item.maxDevices ?? null, rules: item.rules.map(rule => [rule.attribute, rule.operator, rule.value].join(' '))};
  });
}

// dfPoolInput builds a CreateDevicePool input with one rule. The value is
// sent as typed; Device Farm documents it as a stringified JSON value.
export function dfPoolInput(project, name, attribute, operator, value, maxDevices) {
  if (!project) throw Error('Choose a project.');
  if (!(dfRuleOperators[attribute] || []).includes(operator)) throw Error('The ' + attribute + ' attribute does not support ' + operator + '.');
  const input = {projectArn: project, name, rules: [{attribute, operator, value}]};
  const text = String(maxDevices ?? '').trim();
  if (text) {
    if (!/^[0-9]{1,9}$/.test(text)) throw Error('Maximum devices must be a whole number.');
    input.maxDevices = Number(text);
  }
  return input;
}

export const dfLists = {
  projects: {operation: 'ListProjects', member: 'projects', input: () => ({}), rows: projectRows},
  pools: {operation: 'ListDevicePools', member: 'devicePools', input: parent => ({arn: parent}), rows: poolRows, parent: true},
};

// dfLoadList reads one list and reports under that list's own error source:
// it clears the list's error, reads nothing when the list's parent is not
// chosen, publishes {parent, rows, truncated} on success and the message on
// failure. An aborted read publishes and reports nothing.
export async function dfLoadList(request, source, parent, signal, {report, publish}) {
  const list = dfLists[source];
  if (!list) throw Error('Unknown list ' + source + '.');
  report(source, '');
  if (list.parent && !parent) return;
  try {
    const found = await dfAll(request, list.operation, list.member, list.input(parent), signal);
    if (signal?.aborted) return;
    publish({parent, rows: list.rows(found.items), truncated: found.truncated});
  } catch (cause) {
    if (!signal?.aborted) report(source, cause.message);
  }
}

// dfPoolsFor shows a pool list only under the project it was read for, so a
// late answer for an earlier project never appears under another.
export const dfPoolsFor = (pools, project) => pools && pools.parent === project ? pools : null;

export const dfKeep = (rows, chosen) => rows.some(row => row.arn === chosen) ? chosen : rows[0]?.arn || '';

export const dfErrorSources = ['projects', 'pools', 'change'];

export function dfErrorState(errors, source, message) {
  if (!dfErrorSources.includes(source)) throw Error('Unknown error source ' + source + '.');
  const next = {...errors};
  if (message) next[source] = message;
  else delete next[source];
  return next;
}

export function dfErrorMessages(errors) {
  const labels = {projects: ['Projects', 'プロジェクト'], pools: ['Device pools', 'デバイスプール'], change: ['Change', '変更']};
  return dfErrorSources.filter(source => errors[source]).map(source => ({source, label: labels[source], message: errors[source]}));
}
