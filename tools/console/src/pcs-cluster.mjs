// Requests and response checks of the AWS Parallel Computing Service cluster
// panel. The panel sends the same JSON 1.0 operations an SDK sends and shows
// what they return. Nothing here is a node count or a job: those are in the
// Slurm REST API of the cluster, and no instance starts.

export const pcsPanelOperations = ['GetCluster', 'UpdateCluster', 'ListComputeNodeGroups', 'ListQueues', 'GetComputeNodeGroup', 'UpdateComputeNodeGroup'];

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
  signal?.throwIfAborted();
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

function groupFacts(output, clusterIdentifier, id) {
  const group = output?.computeNodeGroup;
  const {minInstanceCount: min, maxInstanceCount: max} = group?.scalingConfiguration ?? {};
  if (!group || group.id !== id || group.clusterId !== clusterIdentifier || !group.name || !group.status ||
      !Number.isSafeInteger(min) || min < 0 || !Number.isSafeInteger(max) || max < min)
    throw Error('Invalid PCS compute node group response.');
  return {id, name: group.name, status: group.status, min, max};
}

async function readGroup(request, region, clusterIdentifier, id, signal) {
  if (!identifierPattern.test(id)) throw Error('Invalid PCS compute node group identifier.');
  const output = await pcsCall(request, region, 'GetComputeNodeGroup',
    {clusterIdentifier, computeNodeGroupIdentifier: id}, signal);
  return groupFacts(output, clusterIdentifier, id);
}

export function groupCapacity(state, group) {
  return state.total == null ? null : state.facts.limits.nodes - state.total + group.max;
}

// UpdateComputeNodeGroup replaces the whole scaling configuration. Check the
// original values first and the persisted values afterwards. PCS has no CAS.
export async function saveGroupMaximum(request, region, clusterIdentifier, group, max, signal, t = en => en) {
  if (group.status !== 'ACTIVE' || group.min !== 0 || !Number.isSafeInteger(max) || max < 0)
    throw Error(t('Invalid scaling configuration.', 'スケーリング設定が無効です。'));
  const read = () => readGroup(request, region, clusterIdentifier, group.id, signal);
  const current = await read();
  if (current.status !== 'ACTIVE' || current.min !== group.min || current.max !== group.max)
    throw Error(t('Group settings changed. Refresh the cluster before editing.', 'グループの設定が変わりました。クラスターを再読み込みしてください。'));
  const output = await pcsCall(request, region, 'UpdateComputeNodeGroup', {
    clusterIdentifier, computeNodeGroupIdentifier: group.id,
    scalingConfiguration: {minInstanceCount: group.min, maxInstanceCount: max},
  }, signal);
  const updated = groupFacts(output, clusterIdentifier, group.id);
  const stored = await read();
  if ([updated, stored].some(value => value.min !== group.min || value.max !== max))
    throw Error(t('Could not confirm the new maximum. Refresh the cluster.', '新しい上限を確認できません。クラスターを再読み込みしてください。'));
}

export async function loadCluster(request, region, identifier, signal) {
  const facts = clusterFacts(await pcsCall(request, region, 'GetCluster', {clusterIdentifier: identifier}, signal), identifier);
  const groups = await listAll(request, region, 'ListComputeNodeGroups', 'computeNodeGroups', identifier, signal);
  const queues = await listAll(request, region, 'ListQueues', 'queues', identifier, signal);
  let total = null;
  if (!groups.truncated) {
    const details = [];
    const seen = new Set();
    for (const {id} of groups.items) {
      if (seen.has(id)) throw Error('Duplicate PCS compute node group.');
      seen.add(id);
      details.push(await readGroup(request, region, identifier, id, signal));
    }
    groups.items = details;
    total = details.reduce((sum, group) => sum + group.max, 0);
  }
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
