// Requests and response checks of the AWS Parallel Computing Service cluster
// panel. The panel sends the same JSON 1.0 operations an SDK sends and shows
// what they return. Nothing here is a node count or a job: those are in the
// Slurm REST API of the cluster, and no instance starts.

export const pcsPanelOperations = ['GetCluster', 'UpdateCluster', 'ListComputeNodeGroups', 'ListQueues', 'GetComputeNodeGroup'];

// The cluster sizes documented for Cluster.size (botocore 1.41.6). They are
// configuration limits, not allocated nodes or job throughput.
export const pcsSizeLimits = {
  SMALL: {nodes: 32, jobs: 256}, MEDIUM: {nodes: 512, jobs: 8192}, LARGE: {nodes: 2048, jobs: 16384},
};

const identifierPattern = /^pcs_[a-zA-Z0-9]+$/;
export const pcsMaxPages = 5;

export function pcsPanelRequest(operation, region, input) {
  if (!pcsPanelOperations.includes(operation)) throw Error('Unknown PCS panel operation.');
  if (!identifierPattern.test(input?.clusterIdentifier ?? '')) throw Error('Invalid PCS cluster identifier.');
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.0',
    'X-Simulator-Region': region, 'X-Amz-Target': 'AWSParallelComputingService.' + operation}, body: JSON.stringify(input)}};
}

async function pcsCall(request, region, operation, input, signal) {
  const {path, options} = pcsPanelRequest(operation, region, input);
  const response = await request(path, {...options, signal, redirect: 'error'});
  const text = await response.text();
  return text ? JSON.parse(text) : {};
}

// clusterFacts checks that a GetCluster or UpdateCluster output describes the
// requested cluster and projects what the panel shows. A cluster that reports
// an auth key is refused: the simulator has none to report.
export function clusterFacts(output, identifier) {
  const cluster = output?.cluster;
  if (cluster?.id !== identifier || typeof cluster.arn !== 'string' || !cluster.arn || typeof cluster.status !== 'string' || !cluster.status ||
      !pcsSizeLimits[cluster.size] || cluster.scheduler?.type !== 'SLURM' || typeof cluster.scheduler.version !== 'string' ||
      cluster.slurmConfiguration?.authKey)
    throw Error('Invalid PCS cluster response.');
  const slurm = cluster.slurmConfiguration ?? {};
  return {
    name: cluster.name, arn: cluster.arn, status: cluster.status, size: cluster.size, limits: pcsSizeLimits[cluster.size],
    scheduler: cluster.scheduler.type + ' ' + cluster.scheduler.version,
    scaleDown: slurm.scaleDownIdleTimeInSeconds ?? null,
    accounting: slurm.accounting?.mode ?? '', slurmRest: slurm.slurmRest?.mode ?? '',
    endpoints: (cluster.endpoints ?? []).map(e => `${e.type} ${e.ipv6Address ? `[${e.ipv6Address}]` : e.privateIpAddress}:${e.port}`),
    settings: Array.isArray(slurm.slurmCustomSettings) ? slurm.slurmCustomSettings : [],
    subnets: cluster.networking?.subnetIds ?? [], securityGroups: cluster.networking?.securityGroupIds ?? [],
  };
}

// listAll follows nextToken for at most pcsMaxPages pages. When a token is
// still returned after that, the result says it is truncated; the panel then
// says so instead of presenting the page as the whole list.
export async function listAll(request, region, operation, member, clusterIdentifier, signal) {
  const items = [];
  let token;
  for (let page = 0; page < pcsMaxPages; page++) {
    const output = await pcsCall(request, region, operation, token ? {clusterIdentifier, nextToken: token, maxResults: 100} : {clusterIdentifier, maxResults: 100}, signal);
    if (!Array.isArray(output[member])) throw Error('Invalid PCS list response.');
    items.push(...output[member]);
    token = output.nextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// scalingTotal reads each compute node group and adds up its maximum instance
// count, the sum the service holds to the node count of the cluster size.
export async function scalingTotal(request, region, clusterIdentifier, groups, signal) {
  let total = 0;
  for (const group of groups) {
    const output = await pcsCall(request, region, 'GetComputeNodeGroup', {clusterIdentifier, computeNodeGroupIdentifier: group.id}, signal);
    const max = output.computeNodeGroup?.scalingConfiguration?.maxInstanceCount;
    if (output.computeNodeGroup?.id !== group.id || !Number.isInteger(max) || max < 0) throw Error('Invalid PCS compute node group response.');
    total += max;
  }
  return total;
}

export async function loadCluster(request, region, identifier, signal) {
  const facts = clusterFacts(await pcsCall(request, region, 'GetCluster', {clusterIdentifier: identifier}, signal), identifier);
  const groups = await listAll(request, region, 'ListComputeNodeGroups', 'computeNodeGroups', identifier, signal);
  const queues = await listAll(request, region, 'ListQueues', 'queues', identifier, signal);
  const total = groups.truncated ? null : await scalingTotal(request, region, identifier, groups.items, signal);
  return {facts, groups, queues, total};
}

// saveScaleDown sends only the member being changed; the service merges it into
// the stored Slurm configuration.
export async function saveScaleDown(request, region, identifier, seconds, signal) {
  if (!Number.isInteger(seconds) || seconds < 1 || seconds > 10000000) throw Error('Enter a whole number of seconds from 1 to 10000000.');
  const facts = clusterFacts(await pcsCall(request, region, 'UpdateCluster',
    {clusterIdentifier: identifier, slurmConfiguration: {scaleDownIdleTimeInSeconds: seconds}}, signal), identifier);
  if (facts.scaleDown !== seconds) throw Error('PCS returned a different scale-down time.');
  return facts;
}
