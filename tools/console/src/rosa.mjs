// OpenShift Cluster Manager paths stay under the local ROSA provider. The host
// request function supplies the authenticated identity for every operation.
const endpoint = '/_simulator/providers/rosa/api/clusters_mgmt/v1/clusters';
const regions = ['us-east-1', 'us-west-2'];
const account = '000000000000';
const rolePrefix = 'arn:aws:iam::' + account + ':role/';
export const clusterLimit = 25;

export function rosaScope(capabilities) {
  const scope = capabilities?.rosa;
  return !capabilities?.consoleScope && Array.isArray(capabilities?.providers) && capabilities.providers.includes('rosa')
    && scope?.console === true && scope.provisioning === false && scope.endpoint === endpoint
    && Array.isArray(scope.regions) && scope.regions.length === regions.length && regions.every(region => scope.regions.includes(region))
    ? scope : null;
}

const validName = value => typeof value === 'string' && /^[a-z](?:[a-z0-9-]{0,13}[a-z0-9])?$/.test(value);
const validRole = value => typeof value === 'string' && /^[a-zA-Z0-9_-]{1,64}$/.test(value);
const validCount = (count, multi) => Number.isInteger(count) && count >= 2 && count <= 12 && (!multi || count % 3 === 0);
function path(id) {
  check(typeof id === 'string' && /^[0-9a-f]{32}$/.test(id));
  return endpoint + '/' + id;
}

function check(valid) {
  if (!valid) throw new Error('Invalid ROSA configuration');
}

export function draftIssue(draft, cluster) {
  if (!cluster) {
    if (!validName(draft.name)) return 'name';
    if (!validRole(draft.role)) return 'role';
    if (!regions.includes(draft.region) || typeof draft.multi !== 'boolean') return 'region';
  }
  if (typeof draft.workers !== 'string' || !/^[0-9]{1,2}$/.test(draft.workers) || !validCount(Number(draft.workers), cluster?.multi ?? draft.multi)) return 'workers';
  if (Number(draft.workers) === cluster?.workers) return 'unchanged';
  return '';
}

function readCluster(row) {
  const role = row?.aws?.sts?.role_arn;
  check(row?.kind === 'Cluster' && row.product?.id === 'rosa' && row.state === 'pending'
    && validName(row.name) && regions.includes(row.region?.id) && typeof row.multi_az === 'boolean'
    && validCount(row.nodes?.compute, row.multi_az) && row.aws?.account_id === account
    && typeof role === 'string' && role.startsWith(rolePrefix) && validRole(role.slice(rolePrefix.length))
    && typeof row.creation_timestamp === 'string' && Number.isFinite(Date.parse(row.creation_timestamp)));
  path(row.id);
  return {id: row.id, name: row.name, state: row.state, region: row.region.id, multi: row.multi_az,
    workers: row.nodes.compute, role, created: row.creation_timestamp};
}

export function rosaClient(request, signal) {
  async function send(url, method, status, body) {
    const options = {method, signal, redirect: 'error'};
    if (body) {
      options.headers = {'Content-Type': 'application/json'};
      options.body = JSON.stringify(body);
    }
    const response = await request(url, options);
    check(response?.status === status);
    if (status !== 204) return response.json();
  }
  return {
    async list() {
      const page = await send(endpoint, 'GET', 200);
      // The default page holds the entire team quota. Never present an
      // incomplete list as an empty account.
      check(page?.kind === 'ClusterList' && page.page === 1 && Array.isArray(page.items)
        && page.total === page.items.length && page.size === page.total && page.total <= clusterLimit);
      const rows = page.items.map(readCluster);
      check(new Set(rows.map(row => row.id)).size === rows.length);
      return rows;
    },
    async detail(id) {
      const row = readCluster(await send(path(id), 'GET', 200));
      check(row.id === id);
      return row;
    },
    async save(draft, cluster) {
      check(!draftIssue(draft, cluster));
      const nodes = {compute: Number(draft.workers)};
      if (cluster) {
        const row = readCluster(await send(path(cluster.id), 'PATCH', 200, {nodes}));
        check(row.id === cluster.id && row.workers === nodes.compute);
        return row.id;
      }
      const row = readCluster(await send(endpoint, 'POST', 201, {
        name: draft.name, product: {id: 'rosa'}, region: {id: draft.region}, multi_az: draft.multi, nodes,
        aws: {account_id: account, sts: {role_arn: rolePrefix + draft.role}}
      }));
      check(row.name === draft.name && row.workers === nodes.compute && row.region === draft.region
        && row.multi === draft.multi && row.role === rolePrefix + draft.role);
      return row.id;
    },
    async remove(cluster, confirmation) {
      check(validName(cluster.name) && cluster.name === confirmation);
      await send(path(cluster.id), 'DELETE', 204);
      return '';
    }
  };
}
