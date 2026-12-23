// Pure helpers for the ECS tasks and services panel. The simulator serves the
// ECS JSON 1.1 API; it runs tasks of one Python container, any other task stops
// with TaskFailedToStart, and services keep desiredCount 0.
export const ecsOperations = ['ListClusters', 'RunTask', 'StopTask', 'DescribeTasks', 'ListTasks', 'CreateService', 'DescribeServices', 'ListServices', 'DeleteService'];
const taskArn = /^arn:aws:ecs:[a-z0-9-]+:[0-9]{12}:task\/[A-Za-z0-9_-]{1,255}\/[0-9a-f]{32}$/;
const serviceArn = /^arn:aws:ecs:[a-z0-9-]+:[0-9]{12}:service\/[A-Za-z0-9_-]{1,255}\/[A-Za-z0-9_-]{1,255}$/;
const name = /^[A-Za-z0-9_-]{1,255}$/;

export function ecsRequest(region, operation, input) {
  if (!ecsOperations.includes(operation)) throw Error('Unknown ECS operation.');
  return {path: '/', options: {method: 'POST', redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': 'AmazonEC2ContainerServiceV20141113.' + operation, 'X-Simulator-Region': region},
    body: JSON.stringify(input)}};
}

// An empty body (for example a 204) is an empty answer, never a parse error.
export async function ecsCall(request, region, operation, input, signal) {
  const {path, options} = ecsRequest(region, operation, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// Follows nextToken to the end, up to maxPages; the first page has no token,
// a repeated token is an error and a list still continuing is truncated.
export async function ecsPages(request, region, operation, input, member, signal, maxPages = 20) {
  const all = [], seen = new Set();
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await ecsCall(request, region, operation, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Invalid ' + member + ' list.');
    all.push(...output[member]);
    token = output.nextToken;
    if (!token) return {items: all, truncated: false};
    if (seen.has(token)) throw Error('Repeated page token.');
    seen.add(token);
  }
  return {items: all, truncated: true};
}

// Describes ARNs in batches of size (100 for tasks, 10 for services).
export async function ecsDescribe(request, region, operation, cluster, member, arns, size, signal) {
  const out = [];
  for (let i = 0; i < arns.length; i += size) {
    const output = await ecsCall(request, region, operation, {cluster, [member]: arns.slice(i, i + size)}, signal);
    if (!Array.isArray(output[member])) throw Error('Invalid ' + member + ' description.');
    out.push(...output[member]);
  }
  return out;
}

// Timestamps arrive as epoch seconds.
export function ecsTime(value) {
  return typeof value === 'number' && Number.isFinite(value) ? new Date(Math.round(value * 1000)).toISOString() : '';
}

export function ecsTaskRows(tasks) {
  return tasks.map(task => {
    if (!taskArn.test(task?.taskArn)) throw Error('Invalid task entry.');
    return {arn: task.taskArn, id: task.taskArn.split('/').pop(), definition: String(task.taskDefinitionArn || '').split('/').pop(),
      last: task.lastStatus || '', desired: task.desiredStatus || '', stopCode: task.stopCode || '', reason: task.stoppedReason || '',
      created: ecsTime(task.createdAt), stopped: ecsTime(task.stoppedAt)};
  }).sort((a, b) => b.created.localeCompare(a.created) || a.arn.localeCompare(b.arn));
}

export function ecsServiceRows(services) {
  return services.map(service => {
    if (!serviceArn.test(service?.serviceArn)) throw Error('Invalid service entry.');
    const primary = (service.deployments || []).find(d => d.status === 'PRIMARY') || {};
    return {arn: service.serviceArn, name: service.serviceName || '', status: service.status || '', desired: service.desiredCount ?? 0,
      definition: String(service.taskDefinition || '').split('/').pop(), rollout: primary.rolloutState || '', created: ecsTime(service.createdAt)};
  });
}

function subnets(text) {
  const list = String(text || '').split(',').map(s => s.trim()).filter(Boolean);
  if (!list.length || list.length > 16) throw Error('Enter 1 to 16 subnet IDs separated by commas.');
  return list;
}

export function ecsRunInput(cluster, {family, subnet, count}) {
  if (!String(family || '').trim()) throw Error('A task definition is required.');
  const n = Number(count || 1);
  if (!Number.isInteger(n) || n < 1 || n > 10) throw Error('Count must be from 1 to 10.');
  return {cluster, taskDefinition: family.trim(), count: n, launchType: 'FARGATE',
    networkConfiguration: {awsvpcConfiguration: {subnets: subnets(subnet)}}};
}

export function ecsServiceInput(cluster, {service, family, subnet}) {
  if (!name.test(String(service || '').trim())) throw Error('Service names contain up to 255 letters, numbers, underscores and hyphens.');
  if (!String(family || '').trim()) throw Error('A task definition is required.');
  return {cluster, serviceName: service.trim(), taskDefinition: family.trim(), desiredCount: 0, launchType: 'FARGATE',
    networkConfiguration: {awsvpcConfiguration: {subnets: subnets(subnet)}}};
}

// latest() hands out a ticket per load; only the newest ticket may apply its
// result, so a slow answer for an earlier cluster never shows under a later one.
export function latest() {
  let current = 0;
  return {begin: () => ++current, current: ticket => ticket === current};
}

// Loads the tasks (RUNNING and STOPPED) and the services of one cluster.
export async function ecsLoadCluster(request, region, cluster, signal) {
  const running = await ecsPages(request, region, 'ListTasks', {cluster}, 'taskArns', signal);
  const stopped = await ecsPages(request, region, 'ListTasks', {cluster, desiredStatus: 'STOPPED'}, 'taskArns', signal);
  const tasks = await ecsDescribe(request, region, 'DescribeTasks', cluster, 'tasks', [...running.items, ...stopped.items], 100, signal);
  const listed = await ecsPages(request, region, 'ListServices', {cluster}, 'serviceArns', signal);
  const services = await ecsDescribe(request, region, 'DescribeServices', cluster, 'services', listed.items, 10, signal);
  return {tasks: ecsTaskRows(tasks), services: ecsServiceRows(services), truncated: running.truncated || stopped.truncated || listed.truncated};
}
