// Requests and pure helpers of the Amazon EMR panel. The panel sends the same
// JSON 1.1 operations an SDK sends. Nothing here starts an instance: a step
// copies S3 objects between two prefixes and nothing else.

export const emrOperations = ['RunJobFlow', 'ListClusters', 'DescribeCluster', 'AddJobFlowSteps', 'ListSteps', 'DescribeStep', 'CancelSteps', 'TerminateJobFlows'];
export const emrStates = ['STARTING', 'RUNNING', 'WAITING', 'TERMINATING', 'TERMINATED', 'TERMINATED_WITH_ERRORS'];
export const emrPanelOperations = ['ListClusters', 'DescribeCluster', 'AddJobFlowSteps', 'ListSteps', 'CancelSteps', 'TerminateJobFlows'];

export function emrRequest(operation, region, input) {
  if (!emrPanelOperations.includes(operation)) throw Error('Unknown EMR panel operation.');
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Simulator-Region': region, 'X-Amz-Target': 'ElasticMapReduce.' + operation}, body: JSON.stringify(input ?? {})}};
}

// emrCall returns the parsed body. An empty body (TerminateJobFlows answers 200
// with {} or nothing) is an empty object; a failure carries the service message.
export async function emrCall(request, region, operation, input, signal) {
  const {path, options} = emrRequest(operation, region, input);
  const response = await request(path, {...options, signal, redirect: 'error'});
  const text = await response.text();
  const body = text ? JSON.parse(text) : {};
  if (response.ok === false) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// Page bookkeeping: the first page is tokenless and the Marker a page returns
// is stored at the next page's index, so Previous reuses the stored token.
export function firstPager() { return {index: 0, tokens: [undefined]}; }

export function nextPager(pager, marker) {
  if (!marker) return pager;
  const tokens = pager.tokens.slice(0, pager.index + 1);
  tokens[pager.index + 1] = marker;
  return {index: pager.index + 1, tokens};
}

export function previousPager(pager) { return pager.index === 0 ? pager : {...pager, index: pager.index - 1}; }
export function currentToken(pager) { return pager.tokens[pager.index]; }

// Epoch seconds on the wire to an ISO string; anything else is not a time.
export function emrTime(value) {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) return '';
  return new Date(Math.round(value * 1000)).toISOString();
}

export function clusterRow(cluster) {
  const status = cluster.Status ?? {};
  return {id: cluster.Id, name: cluster.Name ?? '', arn: cluster.ClusterArn ?? '', state: status.State ?? '',
    reason: status.StateChangeReason?.Message ?? '', created: emrTime(status.Timeline?.CreationDateTime), ended: emrTime(status.Timeline?.EndDateTime)};
}

export function stepRow(step) {
  const status = step.Status ?? {};
  const args = step.Config?.Args ?? [];
  return {id: step.Id, name: step.Name ?? '', state: status.State ?? '', src: (args[1] ?? '').replace(/^--src=/, ''), dest: (args[2] ?? '').replace(/^--dest=/, ''),
    failure: status.FailureDetails ? [status.FailureDetails.Reason, status.FailureDetails.Message].filter(Boolean).join(': ') : (status.StateChangeReason?.Message ?? ''),
    created: emrTime(status.Timeline?.CreationDateTime), started: emrTime(status.Timeline?.StartDateTime), ended: emrTime(status.Timeline?.EndDateTime)};
}

// The same rules as the server: a bucket of 3 to 63 characters from [a-z0-9.-]
// starting and ending alphanumeric, a non-empty prefix ending in a slash with
// no empty, '.' or '..' segment and no '*', '?' or backslash.
const bucketPattern = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;

export function parsePrefix(value) {
  const match = /^s3:\/\/([^/]*)\/(.*)$/s.exec(value ?? '');
  if (!match || !bucketPattern.test(match[1])) return null;
  const prefix = match[2];
  if (!prefix || !prefix.endsWith('/') || prefix.length > 1024) return null;
  if (prefix.slice(0, -1).split('/').some(part => part === '' || part === '.' || part === '..')) return null;
  if (/[*?\\\u0000-\u001f\u007f]/.test(prefix)) return null;
  return {bucket: match[1], prefix};
}

// stepPayload checks both prefixes (and that one bucket's prefixes do not
// overlap) and returns the AddJobFlowSteps input, or {error}.
export function stepPayload(clusterId, name, src, dest) {
  const from = parsePrefix(src), to = parsePrefix(dest);
  if (!name?.trim()) return {error: 'name'};
  if (!from) return {error: 'src'};
  if (!to) return {error: 'dest'};
  if (from.bucket === to.bucket && (from.prefix.startsWith(to.prefix) || to.prefix.startsWith(from.prefix))) return {error: 'overlap'};
  return {input: {JobFlowId: clusterId, Steps: [{Name: name.trim(), ActionOnFailure: 'CONTINUE',
    HadoopJarStep: {Jar: 'command-runner.jar', Args: ['s3-dist-cp', '--src=' + src, '--dest=' + dest]}}]}};
}

export function cancelRows(output) {
  if (!Array.isArray(output?.CancelStepsInfoList)) throw Error('Invalid EMR cancel response.');
  return output.CancelStepsInfoList.map(item => ({id: item.StepId, status: item.Status, reason: item.Reason ?? ''}));
}

export function listPage(output, member) {
  if (!Array.isArray(output?.[member])) throw Error('Invalid EMR list response.');
  return {items: output[member], marker: typeof output.Marker === 'string' && output.Marker ? output.Marker : undefined};
}
