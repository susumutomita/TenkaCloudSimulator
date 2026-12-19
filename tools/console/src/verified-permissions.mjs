// Pure helpers for the Verified Permissions authorization check panel.
// The panel sends the same IsAuthorized request an SDK would send.

const maxText = 200;
const maxContext = 4000;

// Convert a JSON value into the AttributeValue union. Only boolean, long,
// string, set and record values are supported by the simulator.
export function toAttributeValue(value, depth = 0) {
  if (depth > 8) throw Error('The context is nested too deeply.');
  if (typeof value === 'boolean') return {boolean: value};
  if (typeof value === 'string') return {string: value};
  if (typeof value === 'number') {
    if (!Number.isSafeInteger(value)) throw Error('Context numbers must be integers.');
    return {long: value};
  }
  if (Array.isArray(value)) return {set: value.map(item => toAttributeValue(item, depth + 1))};
  if (value && typeof value === 'object') {
    return {record: Object.fromEntries(Object.entries(value).map(([key, item]) => [key, toAttributeValue(item, depth + 1)]))};
  }
  throw Error('Context values must be booleans, integers, strings, arrays or objects.');
}

export function parseContext(text) {
  const trimmed = (text ?? '').trim();
  if (!trimmed) return undefined;
  if (trimmed.length > maxContext) throw Error('The context is too long.');
  let parsed;
  try { parsed = JSON.parse(trimmed); } catch { throw Error('The context must be valid JSON.'); }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw Error('The context must be a JSON object.');
  return {contextMap: Object.fromEntries(Object.entries(parsed).map(([key, item]) => [key, toAttributeValue(item)]))};
}

export function buildAuthorizationRequest(policyStoreId, form) {
  const need = (value, label) => {
    const text = (value ?? '').trim();
    if (!text) throw Error(label + ' is required.');
    if (text.length > maxText) throw Error(label + ' is too long.');
    return text;
  };
  const request = {
    policyStoreId: need(policyStoreId, 'Policy store'),
    principal: {entityType: need(form.principalType, 'Principal type'), entityId: need(form.principalId, 'Principal ID')},
    action: {actionType: need(form.actionType, 'Action type'), actionId: need(form.actionId, 'Action ID')},
    resource: {entityType: need(form.resourceType, 'Resource type'), entityId: need(form.resourceId, 'Resource ID')},
  };
  const context = parseContext(form.context);
  if (context) request.context = context;
  return request;
}

export function readDecision(output) {
  if (!output || !['ALLOW', 'DENY'].includes(output.decision) || !Array.isArray(output.determiningPolicies) || !Array.isArray(output.errors))
    throw Error('Invalid IsAuthorized response.');
  return {
    decision: output.decision,
    determining: output.determiningPolicies.map(item => String(item.policyId)),
    errors: output.errors.map(item => String(item.errorDescription)),
  };
}

export async function isAuthorized(request, region, policyStoreId, form, signal) {
  const body = buildAuthorizationRequest(policyStoreId, form);
  const response = await request('/', {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.0', 'X-Simulator-Region': region,
      'X-Amz-Target': 'VerifiedPermissions.IsAuthorized'},
    body: JSON.stringify(body),
  });
  const output = await response.json();
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  return readDecision(output);
}
