// Requests and response checks of the Amazon EKS panel. The panel calls the
// same rest-json operations an SDK calls and the Kubernetes API that kubectl
// calls, and shows only what they return.

export const eksPanelOperations = ['ListClusters', 'DescribeCluster', 'ListNodegroups', 'DescribeNodegroup',
  'ListFargateProfiles', 'DescribeFargateProfile', 'CreateFargateProfile', 'DeleteFargateProfile',
  'ListAccessEntries', 'DescribeAccessEntry', 'ListAssociatedAccessPolicies'];

const clusterName = /^[0-9A-Za-z][A-Za-z0-9_-]{0,99}$/;

function segment(value, what) {
  if (typeof value !== 'string' || !value) throw Error('Enter the ' + what + '.');
  return encodeURIComponent(value);
}

// eksPanelRequest builds one request. Names and principal ARNs are escaped as
// single path segments; a page token is sent only when given.
export function eksPanelRequest(operation, region, input = {}) {
  const headers = {'X-Simulator-Service': 'eks', 'X-Simulator-Region': region};
  const query = new URLSearchParams();
  if (input.nextToken) query.set('nextToken', input.nextToken);
  if (input.maxResults) query.set('maxResults', String(input.maxResults));
  const suffix = query.size ? '?' + query.toString() : '';
  if (operation !== 'ListClusters' && !clusterName.test(input.cluster ?? '')) throw Error('Invalid Amazon EKS cluster name.');
  const cluster = '/clusters/' + encodeURIComponent(input.cluster ?? '');
  const profiles = cluster + '/fargate-profiles', profile = () => profiles + '/' + segment(input.profile, 'Fargate profile name');
  const path = {
    ListClusters: () => '/clusters' + suffix,
    DescribeCluster: () => cluster,
    ListNodegroups: () => cluster + '/node-groups' + suffix,
    DescribeNodegroup: () => cluster + '/node-groups/' + segment(input.nodegroup, 'node group name'),
    ListFargateProfiles: () => profiles + suffix,
    DescribeFargateProfile: profile,
    CreateFargateProfile: () => profiles,
    DeleteFargateProfile: profile,
    ListAccessEntries: () => cluster + '/access-entries' + suffix,
    DescribeAccessEntry: () => cluster + '/access-entries/' + segment(input.principal, 'principal ARN'),
    ListAssociatedAccessPolicies: () => cluster + '/access-entries/' + segment(input.principal, 'principal ARN') + '/access-policies' + suffix,
  }[operation];
  if (!path) throw Error('Unknown Amazon EKS panel operation.');
  if (operation === 'CreateFargateProfile')
    return {path: path(), options: {method: 'POST', headers: {...headers, 'Content-Type': 'application/json'}, body: JSON.stringify(input.create)}};
  return {path: path(), options: {method: operation === 'DeleteFargateProfile' ? 'DELETE' : 'GET', headers}};
}

const lists = {ListClusters: 'clusters', ListNodegroups: 'nodegroups', ListAccessEntries: 'accessEntries',
  ListFargateProfiles: 'fargateProfileNames', ListAssociatedAccessPolicies: 'associatedAccessPolicies'};
const records = {DescribeCluster: 'cluster', DescribeNodegroup: 'nodegroup', DescribeAccessEntry: 'accessEntry',
  DescribeFargateProfile: 'fargateProfile', CreateFargateProfile: 'fargateProfile', DeleteFargateProfile: 'fargateProfile'};

// eksPanelCall sends one operation and checks its output: a list operation
// returns {items, nextToken}, any other operation the object it is about. An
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

const words = text => text.split(/[\s,]+/).filter(Boolean);

// fargateProfileInput makes the CreateFargateProfile input from the form. The
// service checks the values; only what the form cannot express is refused here.
export function fargateProfileInput({name, role, subnets, selectors}) {
  const input = {fargateProfileName: name.trim(), podExecutionRoleArn: role.trim(), selectors: selectors.map(({namespace, labels}) => {
    const pairs = words(labels).map(pair => {
      const at = pair.indexOf('=');
      if (at < 1) throw Error('Write each label as key=value: ' + pair);
      return [pair.slice(0, at), pair.slice(at + 1)];
    });
    const given = Object.fromEntries(pairs);
    if (Object.keys(given).length !== pairs.length) throw Error('A selector can name each label key only once.');
    return pairs.length ? {namespace: namespace.trim(), labels: given} : {namespace: namespace.trim()};
  })};
  if (words(subnets).length) input.subnets = words(subnets);
  return input;
}

// selectorText renders a selector of a Fargate profile.
export function selectorText({namespace, labels}) {
  const pairs = Object.entries(labels ?? {}).map(([key, value]) => key + '=' + value);
  return namespace + (pairs.length ? ' (' + pairs.join(', ') + ')' : '');
}

// kubernetesToken checks the form of a token of aws eks get-token, so that
// another secret pasted by mistake is never sent.
export function kubernetesToken(text) {
  const token = text.trim();
  if (!/^k8s-aws-v1\.[A-Za-z0-9_-]+$/.test(token)) throw Error('Enter the token of aws eks get-token. It starts with k8s-aws-v1.');
  return token;
}

const namespaceName = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/;

// The resources of the Kubernetes API that the panel reads.
export const kubernetesPaths = {
  namespaces: () => 'namespaces',
  pods: namespace => {
    if (!namespaceName.test(namespace)) throw Error('Invalid namespace name.');
    return 'namespaces/' + namespace + '/pods';
  },
  log: (namespace, pod) => kubernetesPaths.pods(namespace) + '/' + segment(pod, 'Pod name') + '/log',
};

// kubernetesRead reads one resource of the Kubernetes API of a cluster. That
// API knows only the token of a role, so the request leaves out the console
// session. The path is the one of the cluster's endpoint on this origin.
export async function kubernetesRead(send, region, cluster, token, path, signal) {
  if (!clusterName.test(cluster)) throw Error('Invalid Amazon EKS cluster name.');
  const response = await send('/_eks/' + encodeURIComponent(region) + '/' + cluster + '/api/v1/' + path,
    {method: 'GET', headers: {Authorization: 'Bearer ' + token}, credentials: 'omit', redirect: 'error', cache: 'no-store', signal});
  const text = await response.text();
  if (response.ok) return text;
  let message;
  try {message = JSON.parse(text).message;} catch {/* Not a Kubernetes Status. */}
  throw Object.assign(Error(message || 'The Kubernetes API answered with HTTP status ' + response.status + '.'), {status: response.status});
}

// kubernetesRows reads the objects of a list, which the simulator always
// returns whole.
export function kubernetesRows(text, row) {
  const {items} = JSON.parse(text);
  if (!Array.isArray(items)) throw Error('Invalid Kubernetes list response.');
  return items.map(row);
}

export const namespaceRow = item => ({name: item.metadata.name, phase: item.status?.phase ?? '', created: item.metadata.creationTimestamp ?? ''});

// podRow says how a Pod is. The reason is that of its container, or that of the
// condition which keeps the Pod from having one. Only an ended container has an
// exit code and a log.
export function podRow(pod) {
  const container = pod.status?.containerStatuses?.[0], state = container?.state ?? {}, ended = state.terminated;
  const why = ended ?? state.waiting ?? state.running ?? pod.status?.conditions?.find(condition => condition.status === 'False') ?? {};
  return {name: pod.metadata.name, uid: pod.metadata.uid, phase: pod.status?.phase ?? '', reason: why.reason ?? '', message: why.message ?? '',
    ended: !!ended, exitCode: ended ? String(ended.exitCode) : '', started: why.startedAt ?? '', finished: why.finishedAt ?? '',
    image: pod.spec?.containers?.[0]?.image ?? '', profile: pod.metadata.labels?.['eks.amazonaws.com/fargate-profile'] ?? '',
    created: pod.metadata.creationTimestamp ?? ''};
}
