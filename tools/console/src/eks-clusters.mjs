// Requests and response checks of the Amazon EKS panel. The panel calls the
// same rest-json operations an SDK calls and shows only what they return.

export const eksPanelOperations = ['ListClusters', 'DescribeCluster', 'ListNodegroups', 'DescribeNodegroup',
  'ListAccessEntries', 'DescribeAccessEntry', 'ListAssociatedAccessPolicies'];

const clusterName = /^[0-9A-Za-z][A-Za-z0-9_-]{0,99}$/;

function segment(value, what) {
  if (typeof value !== 'string' || !value) throw Error('Enter the ' + what + '.');
  return encodeURIComponent(value);
}

// eksPanelRequest builds one GET request. Names and principal ARNs are
// escaped as single path segments; a page token is sent only when given.
export function eksPanelRequest(operation, region, input = {}) {
  const headers = {'X-Simulator-Service': 'eks', 'X-Simulator-Region': region};
  const query = new URLSearchParams();
  if (input.nextToken) query.set('nextToken', input.nextToken);
  if (input.maxResults) query.set('maxResults', String(input.maxResults));
  const suffix = query.size ? '?' + query.toString() : '';
  if (operation !== 'ListClusters' && !clusterName.test(input.cluster ?? '')) throw Error('Invalid Amazon EKS cluster name.');
  const cluster = '/clusters/' + encodeURIComponent(input.cluster ?? '');
  const path = {
    ListClusters: () => '/clusters' + suffix,
    DescribeCluster: () => cluster,
    ListNodegroups: () => cluster + '/node-groups' + suffix,
    DescribeNodegroup: () => cluster + '/node-groups/' + segment(input.nodegroup, 'node group name'),
    ListAccessEntries: () => cluster + '/access-entries' + suffix,
    DescribeAccessEntry: () => cluster + '/access-entries/' + segment(input.principal, 'principal ARN'),
    ListAssociatedAccessPolicies: () => cluster + '/access-entries/' + segment(input.principal, 'principal ARN') + '/access-policies' + suffix,
  }[operation];
  if (!path) throw Error('Unknown Amazon EKS panel operation.');
  return {path: path(), options: {method: 'GET', headers}};
}

const lists = {ListClusters: 'clusters', ListNodegroups: 'nodegroups', ListAccessEntries: 'accessEntries',
  ListAssociatedAccessPolicies: 'associatedAccessPolicies'};
const records = {DescribeCluster: 'cluster', DescribeNodegroup: 'nodegroup', DescribeAccessEntry: 'accessEntry'};

// eksPanelCall sends one operation and checks its output: a list operation
// returns {items, nextToken}, a describe operation the described object. An
// empty body is an empty output.
export async function eksPanelCall(request, region, operation, input, signal) {
  const {path, options} = eksPanelRequest(operation, region, input);
  const response = await request(path, {...options, signal, redirect: 'error'});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (lists[operation]) {
    const items = output[lists[operation]] ?? [];
    if (!Array.isArray(items) || output.nextToken !== undefined && (typeof output.nextToken !== 'string' || !output.nextToken))
      throw Error('Invalid Amazon EKS list response.');
    return {items, nextToken: output.nextToken ?? ''};
  }
  const record = output[records[operation]];
  if (!record || typeof record !== 'object') throw Error('Invalid Amazon EKS ' + operation + ' response.');
  return record;
}

// Pages keeps the token of every page: page 0 has none, and the token a page
// returns is stored for the next index. Moving back reuses stored tokens.
export function pageTokens(tokens, index, nextToken) {
  const kept = tokens.slice(0, index + 1);
  if (nextToken) kept[index + 1] = nextToken;
  return kept;
}

// latest runs one load at a time for a changing selection. Starting a load
// aborts the previous one, and a result arrives only if its selection is still
// the current one, so a slow answer for an old selection is never shown.
export function latest() {
  let current = null;
  return {
    start(key, load, apply, fail) {
      current?.controller.abort();
      const run = {key, controller: new AbortController()};
      current = run;
      return Promise.resolve().then(() => load(run.controller.signal)).then(value => {
        if (current === run && !run.controller.signal.aborted) apply(value);
      }, error => {
        if (current === run && !run.controller.signal.aborted) fail(error);
      });
    },
    stop() {
      current?.controller.abort();
      current = null;
    },
    get key() {
      return current?.key;
    },
  };
}

// clusterFacts projects a DescribeCluster output into the values the panel shows.
export function clusterFacts(cluster) {
  const access = cluster.accessConfig ?? {}, vpc = cluster.resourcesVpcConfig ?? {};
  return {
    name: cluster.name, arn: cluster.arn, status: cluster.status, version: cluster.version,
    mode: access.authenticationMode ?? '', roleArn: cluster.roleArn ?? '',
    endpoint: [vpc.endpointPublicAccess ? 'public' : '', vpc.endpointPrivateAccess ? 'private' : ''].filter(Boolean).join(', '),
    apiServer: cluster.endpoint ?? '', subnets: vpc.subnetIds ?? [], createdAt: typeof cluster.createdAt === 'number' ? new Date(cluster.createdAt * 1000).toISOString() : '',
  };
}

// scopeText renders an access scope.
export function scopeText(scope) {
  if (scope?.type === 'namespace') return 'namespace: ' + (scope.namespaces ?? []).join(', ');
  return scope?.type ?? '';
}
