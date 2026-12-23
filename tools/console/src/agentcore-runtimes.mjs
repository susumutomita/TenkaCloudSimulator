// Native Amazon Bedrock AgentCore Runtime calls (REST JSON, signing name
// bedrock-agentcore). The simulator stores runtimes, versions and endpoints;
// it runs no agent, so there is no invocation or session here.
export const agentCoreOperations = ['CreateAgentRuntime', 'GetAgentRuntime', 'UpdateAgentRuntime', 'DeleteAgentRuntime', 'ListAgentRuntimes',
  'ListAgentRuntimeVersions', 'CreateAgentRuntimeEndpoint', 'GetAgentRuntimeEndpoint', 'UpdateAgentRuntimeEndpoint', 'DeleteAgentRuntimeEndpoint', 'ListAgentRuntimeEndpoints'];
const maxPages = 200;
// The pinned model's patterns.
const runtimeName = /^[a-zA-Z][a-zA-Z0-9_]{0,47}$/;
const containerUri = /^([0-9]{12})\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com\/((?:[a-z0-9]+(?:[._-][a-z0-9]+)*\/)*[a-z0-9]+(?:[._-][a-z0-9]+)*)(?::([^:@]{1,300}))?(?:@(.+))?$/;
const role = /^arn:aws(-[^:]+)?:iam::([0-9]{12})?:role\/.+$/;

export function agentCorePanel(service) {
  return service?.model === 'bedrock-agentcore-control' && agentCoreOperations.every(op => service.operations?.includes(op));
}

export function validRuntimeName(value) { return runtimeName.test(String(value ?? '')); }
export function validContainerUri(value) { const text = String(value ?? ''); return text.length <= 1024 && containerUri.test(text); }
export function validRole(value) { const text = String(value ?? ''); return text.length <= 2048 && role.test(text); }

export async function agentCoreCall(request, region, method, path, body, signal) {
  const options = {method, signal, redirect: 'error', headers: {'X-Simulator-Service': 'bedrock-agentcore', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const response = await request(path, options);
  const text = await response.text();
  let output = {};
  if (text.trim()) {
    try { output = JSON.parse(text); } catch { throw Error('HTTP ' + response.status + ': unreadable response'); }
  }
  if (!response.ok) throw Error(output.message || output.Message || 'HTTP ' + response.status);
  return output;
}

export function runtimePath(id, rest = '') {
  return '/runtimes/' + encodeURIComponent(id) + '/' + rest;
}

// listAll follows every nextToken of one list; the first page has none.
export async function listAll(request, region, path, field, signal) {
  const items = [];
  const seen = new Set();
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await agentCoreCall(request, region, 'POST', path + (token ? '?nextToken=' + encodeURIComponent(token) : ''), undefined, signal);
    if (!Array.isArray(output[field])) throw Error('Unexpected list response.');
    items.push(...output[field]);
    token = output.nextToken;
    if (!token) return items;
    if (seen.has(token)) throw Error('The list repeated a nextToken.');
    seen.add(token);
  }
  throw Error('The list did not finish within ' + maxPages + ' pages.');
}

export function runtimeInput(form) {
  const input = {
    agentRuntimeArtifact: {containerConfiguration: {containerUri: form.containerUri.trim()}},
    roleArn: form.roleArn.trim(),
    networkConfiguration: {networkMode: 'PUBLIC'},
  };
  if (form.description?.trim()) input.description = form.description.trim();
  return input;
}

// updateInput copies the stored configuration of the latest version into an
// UpdateAgentRuntime request, so a new version changes only its description.
const configMembers = ['agentRuntimeArtifact', 'roleArn', 'networkConfiguration', 'authorizerConfiguration', 'requestHeaderConfiguration',
  'protocolConfiguration', 'lifecycleConfiguration', 'environmentVariables'];
export function updateInput(current, description) {
  const input = {};
  for (const member of configMembers) if (current?.[member] !== undefined) input[member] = current[member];
  const text = String(description ?? '').trim();
  if (text) input.description = text;
  else if (current?.description !== undefined) input.description = current.description;
  return input;
}

// latestOnly gates results so an older load that resolves last is dropped.
export function latestOnly() {
  let current = 0;
  return {begin() { const ticket = ++current; return () => ticket === current; }};
}
