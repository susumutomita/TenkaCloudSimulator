// Requests and pure helpers of the Amazon Augmented AI panel. Flow
// definitions come from the SageMaker JSON API; human loops from the
// Augmented AI Runtime REST API. Both are the requests an SDK sends. No
// worker portal exists: a loop is completed only by the team operator.

export const a2iOperations = ['StartHumanLoop', 'DescribeHumanLoop', 'ListHumanLoops', 'StopHumanLoop', 'DeleteHumanLoop'];
const loopName = /^[a-z0-9](-*[a-z0-9])*$/;

// parseBody accepts an empty body (HTTP 204 or a bare 200) as an empty object.
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const body = JSON.parse(text);
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Invalid response.');
  return body;
}

async function send(request, path, options, signal) {
  const response = await request(path, {...options, signal, redirect: 'error'});
  const body = parseBody(await response.text());
  if (response.ok === false) {
    const failure = Error(body.message || body.Message || 'HTTP ' + response.status);
    failure.code = String(body.__type ?? '').split('#').pop() || response.headers?.get?.('x-amzn-errortype') || '';
    throw failure;
  }
  return body;
}

export function flowRequest(region, nextToken) {
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Region': region,
    'X-Amz-Target': 'SageMaker.ListFlowDefinitions'}, body: JSON.stringify(nextToken ? {NextToken: nextToken} : {})}};
}

export function loopRequest(operation, region, input) {
  const headers = {'X-Simulator-Service': 'sagemaker', 'X-Simulator-Region': region};
  switch (operation) {
    case 'ListHumanLoops': {
      const query = new URLSearchParams({FlowDefinitionArn: input.FlowDefinitionArn, MaxResults: String(input.MaxResults ?? 20)});
      if (input.NextToken) query.set('NextToken', input.NextToken);
      return {path: '/human-loops?' + query.toString(), options: {method: 'GET', headers}};
    }
    case 'DescribeHumanLoop':
      return {path: '/human-loops/' + encodeURIComponent(input.HumanLoopName), options: {method: 'GET', headers}};
    case 'DeleteHumanLoop':
      return {path: '/human-loops/' + encodeURIComponent(input.HumanLoopName), options: {method: 'DELETE', headers}};
    case 'StopHumanLoop':
      return {path: '/human-loops/stop', options: {method: 'POST', headers: {...headers, 'Content-Type': 'application/json'}, body: JSON.stringify({HumanLoopName: input.HumanLoopName})}};
    case 'StartHumanLoop':
      return {path: '/human-loops', options: {method: 'POST', headers: {...headers, 'Content-Type': 'application/json'}, body: JSON.stringify(input)}};
  }
  throw Error('Unknown Augmented AI panel operation.');
}

export function loopCall(request, region, operation, input, signal) {
  const {path, options} = loopRequest(operation, region, input);
  return send(request, path, options, signal);
}

// listFlows follows NextToken from a tokenless first request, at most limit pages.
export async function listFlows(request, region, signal, limit = 20) {
  const flows = [];
  let token;
  for (let page = 0; page < limit; page++) {
    const {path, options} = flowRequest(region, token);
    const body = await send(request, path, options, signal);
    if (!Array.isArray(body.FlowDefinitionSummaries)) throw Error('Invalid flow definition list.');
    flows.push(...body.FlowDefinitionSummaries.map(f => ({arn: f.FlowDefinitionArn, name: f.FlowDefinitionName ?? '', status: f.FlowDefinitionStatus ?? ''})));
    token = typeof body.NextToken === 'string' && body.NextToken ? body.NextToken : undefined;
    if (!token) return {flows, truncated: false};
  }
  return {flows, truncated: true};
}

export function loopPage(body) {
  if (!Array.isArray(body?.HumanLoopSummaries)) throw Error('Invalid human loop list.');
  return {items: body.HumanLoopSummaries.map(l => ({name: l.HumanLoopName, status: l.HumanLoopStatus ?? '', created: a2iTime(l.CreationTime)})),
    next: typeof body.NextToken === 'string' && body.NextToken ? body.NextToken : undefined};
}

// The model gives these timestamps the ISO 8601 format; epoch seconds are
// accepted too.
export function a2iTime(value) {
  if (typeof value === 'number' && Number.isFinite(value) && value >= 0) return new Date(Math.round(value * 1000)).toISOString();
  if (typeof value === 'string' && !Number.isNaN(Date.parse(value))) return new Date(value).toISOString();
  return '';
}

export function loopDetail(body) {
  return {name: body.HumanLoopName ?? '', arn: body.HumanLoopArn ?? '', status: body.HumanLoopStatus ?? '', flow: body.FlowDefinitionArn ?? '',
    created: a2iTime(body.CreationTime), output: body.HumanLoopOutput?.OutputS3Uri ?? ''};
}

// startInput checks a loop name and that the input is one JSON value, as the
// service requires, and returns the StartHumanLoop input or {error}.
export function startInput(flowArn, name, content) {
  const trimmed = (name ?? '').trim();
  if (trimmed.length < 1 || trimmed.length > 63 || !loopName.test(trimmed)) return {error: 'name'};
  try { JSON.parse(content); } catch { return {error: 'input'}; }
  return {input: {HumanLoopName: trimmed, FlowDefinitionArn: flowArn, HumanLoopInput: {InputContent: content}}};
}

export function firstPager() { return {index: 0, tokens: [undefined]}; }
export function nextPager(pager, token) {
  if (!token) return pager;
  const tokens = pager.tokens.slice(0, pager.index + 1);
  tokens[pager.index + 1] = token;
  return {index: pager.index + 1, tokens};
}
export function previousPager(pager) { return pager.index === 0 ? pager : {...pager, index: pager.index - 1}; }
export function currentToken(pager) { return pager.tokens[pager.index]; }
