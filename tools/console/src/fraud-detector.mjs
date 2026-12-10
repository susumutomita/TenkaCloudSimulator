// Native Amazon Fraud Detector calls for the panels under a detector and an
// event type. Every value shown comes from a response of the simulator's own
// JSON API. Nothing here evaluates a rule: predictions are GetEventPrediction.
export const fraudDetectorOperations = ['DescribeDetector', 'GetRules', 'GetEventPrediction'];
export const fraudModelOperations = ['GetModels'];

const identifier = /^[0-9a-z_-]{1,64}$/;
const version = /^[1-9][0-9]{0,4}$/;
const entityId = /^[0-9A-Za-z_.@+-]{1,256}$/;
// The largest listing is 99999 versions at 1000 per page.
const maxPages = 200;

function named(service, resource, detail, region, kind, path, member, operations) {
  if (service?.model !== 'frauddetector' || resource?.kind !== kind || !operations.every(operation => service.operations?.includes(operation))) return null;
  const name = detail?.[member], arn = detail?.arn;
  if (typeof name !== 'string' || !identifier.test(name) || typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'frauddetector' || parts[3] !== region || parts[5] !== path + '/' + name) return null;
  return name;
}

// The detector of a GetDetectors row of the selected Region, or null.
export function fraudDetector(service, resource, detail, region) {
  const id = named(service, resource, detail, region, 'detector', 'detector', 'detectorId', fraudDetectorOperations);
  if (id === null || typeof detail.eventTypeName !== 'string' || !identifier.test(detail.eventTypeName)) return null;
  return {id, eventType: detail.eventTypeName};
}

// The name of a GetEventTypes row of the selected Region, or null.
export function fraudEventType(service, resource, detail, region) {
  return named(service, resource, detail, region, 'eventType', 'event-type', 'name', fraudModelOperations);
}

// One JSON 1.1 call. A successful answer may have an empty body; an error is
// shown as the service reported it.
export async function fraudCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Service': 'frauddetector', 'X-Simulator-Region': region,
      'X-Amz-Target': 'AWSHawksNestServiceFacade.' + operation},
    body: JSON.stringify(input)});
  const text = (await response.text()).trim();
  let body = {};
  if (text) {
    try { body = JSON.parse(text); } catch { body = null; }
  }
  if (response.ok === false) {
    throw Error(typeof body?.message === 'string' && body.message ? body.message : 'Amazon Fraud Detector returned HTTP ' + response.status + '.');
  }
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Invalid Amazon Fraud Detector response.');
  return body;
}

// Reads every page: the first request carries no token and each later one the
// token the previous page returned. A repeated or malformed token is an error.
export async function fraudPages(fetchPage, member) {
  const items = [], tokens = new Set();
  let token;
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('Amazon Fraud Detector returned more pages than it can hold.');
    const output = await fetchPage(token);
    if (!Array.isArray(output?.[member])) throw Error('Invalid Amazon Fraud Detector list.');
    items.push(...output[member]);
    token = output.nextToken;
    if (token === undefined || token === null) return items;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output[member].length) throw Error('Invalid Amazon Fraud Detector page token.');
    tokens.add(token);
  }
}

const text = value => typeof value === 'string' ? value : '';

export async function listVersions(request, region, detector, signal) {
  const items = await fraudPages(token => fraudCall(request, region, 'DescribeDetector', {detectorId: detector.id, ...(token ? {nextToken: token} : {})}, signal), 'detectorVersionSummaries');
  return items.map(item => {
    if (typeof item?.detectorVersionId !== 'string' || !version.test(item.detectorVersionId) || !['DRAFT', 'ACTIVE', 'INACTIVE'].includes(item.status)) throw Error('Invalid detector version.');
    return {id: item.detectorVersionId, status: item.status, description: text(item.description), updated: text(item.lastUpdatedTime)};
  });
}

export async function listRules(request, region, detector, signal) {
  const items = await fraudPages(token => fraudCall(request, region, 'GetRules', {detectorId: detector.id, ...(token ? {nextToken: token} : {})}, signal), 'ruleDetails');
  return items.map(item => {
    if (item?.detectorId !== detector.id || typeof item.ruleId !== 'string' || !identifier.test(item.ruleId) || typeof item.ruleVersion !== 'string' || !version.test(item.ruleVersion) ||
        typeof item.expression !== 'string' || !Array.isArray(item.outcomes) || item.outcomes.some(outcome => typeof outcome !== 'string')) throw Error('Invalid rule version.');
    return {key: item.ruleId + '/' + item.ruleVersion, id: item.ruleId, version: item.ruleVersion, expression: item.expression, outcomes: item.outcomes.join(', '), description: text(item.description)};
  });
}

// Models are listed for the whole Region; the panel keeps those of one event type.
export async function listModels(request, region, eventType, signal) {
  const items = await fraudPages(token => fraudCall(request, region, 'GetModels', token ? {nextToken: token} : {}, signal), 'models');
  return items.map(item => {
    if (typeof item?.modelId !== 'string' || typeof item.modelType !== 'string' || typeof item.eventTypeName !== 'string') throw Error('Invalid model.');
    return {key: item.modelType + '/' + item.modelId, id: item.modelId, type: item.modelType, eventType: item.eventTypeName, description: text(item.description), updated: text(item.lastUpdatedTime)};
  }).filter(row => row.eventType === eventType);
}

// The GetEventPrediction input of the form, or the name of the first field
// that cannot be sent. An empty version means the ACTIVE version.
export function predictionInput(detector, form, now) {
  if (form.version !== '' && !version.test(form.version)) return {problem: 'version'};
  if (!identifier.test(form.entityType.trim())) return {problem: 'entityType'};
  if (!entityId.test(form.entityId.trim())) return {problem: 'entityId'};
  let variables;
  try { variables = JSON.parse(form.variables); } catch { return {problem: 'variables'}; }
  if (variables === null || typeof variables !== 'object' || Array.isArray(variables)) return {problem: 'variables'};
  const names = Object.keys(variables);
  if (!names.length || names.some(name => !name || name.length > 64 || typeof variables[name] !== 'string' || !variables[name] || variables[name].length > 8192)) return {problem: 'variables'};
  const input = {detectorId: detector.id, eventTypeName: detector.eventType, eventId: 'console-' + now.getTime(),
    eventTimestamp: now.toISOString(), entities: [{entityType: form.entityType.trim(), entityId: form.entityId.trim()}], eventVariables: variables};
  if (form.version !== '') input.detectorVersionId = form.version;
  return {input};
}

// The matched rules of a GetEventPrediction answer.
export function predictionRows(output) {
  if (!Array.isArray(output?.ruleResults)) throw Error('Invalid prediction.');
  return output.ruleResults.map(result => {
    if (typeof result?.ruleId !== 'string' || !Array.isArray(result.outcomes) || result.outcomes.some(outcome => typeof outcome !== 'string')) throw Error('Invalid prediction.');
    return {id: result.ruleId, outcomes: result.outcomes.join(', ')};
  });
}

// Only the newest started request may show its answer: begin() returns a check
// that turns false once a later request begins or the form changes (cancel).
export function latestOnly() {
  let current = 0;
  return {begin() { const mine = ++current; return () => mine === current; }, cancel() { current++; }};
}
