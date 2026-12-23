// The compute environments of an AWS Batch job queue (rest-json). Both lists
// come from the Describe operations, and UpdateJobQueue saves the order.
export const batchQueueOperations = ['DescribeJobQueues', 'DescribeComputeEnvironments', 'UpdateJobQueue'];
export const maxEnvironments = 3; // documented for a job queue
const maxPages = 200;

export function batchQueuePanel(service, resource) {
  return service?.model === 'batch' && resource?.kind === 'jobQueue' && batchQueueOperations.every(operation => service.operations?.includes(operation));
}

export async function batchCall(request, region, operation, input, signal) {
  const response = await request('/v1/' + operation.toLowerCase(), {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input),
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'batch', 'X-Simulator-Region': region}});
  const text = await response.text();
  return text.trim() ? JSON.parse(text) : {};
}

async function describeAll(request, region, operation, member, signal) {
  const items = [];
  let nextToken;
  for (let page = 0; page < maxPages; page++) {
    const output = await batchCall(request, region, operation, nextToken ? {nextToken} : {}, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output[member]);
    nextToken = output.nextToken;
    if (!nextToken) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

// A queue of service environments takes no compute environments.
export async function readQueues(request, region, signal) {
  const [queues, environments] = await Promise.all([
    describeAll(request, region, 'DescribeJobQueues', 'jobQueues', signal),
    describeAll(request, region, 'DescribeComputeEnvironments', 'computeEnvironments', signal)]);
  return {environments, queues: queues.filter(queue => queue.jobQueueType !== 'SAGEMAKER_TRAINING' && !queue.serviceEnvironmentOrder?.length)};
}

// Jobs are placed only in an environment that is ENABLED and VALID.
export const usable = environment => environment?.state === 'ENABLED' && environment.status === 'VALID';

// The saved order of a queue. A reference by name or ARN that resolves to no
// environment stays visible, so that it can be removed.
export function savedOrder(queue, environments) {
  return [...(queue?.computeEnvironmentOrder ?? [])].sort((a, b) => a.order - b.order).map(({computeEnvironment: reference}) => {
    const environment = environments.find(item => item.computeEnvironmentArn === reference || item.computeEnvironmentName === reference);
    return entry(environment ?? {computeEnvironmentArn: reference, computeEnvironmentName: reference});
  });
}

export function entry(environment) {
  return {arn: environment.computeEnvironmentArn, name: environment.computeEnvironmentName, usable: usable(environment),
    state: environment.state, status: environment.status, reason: environment.statusReason};
}

export function choices(environments, order) {
  return environments.filter(environment => usable(environment) && !order.some(item => item.arn === environment.computeEnvironmentArn));
}

// Moves one environment by one place; at the end of the list it stays.
export function moved(order, arn, by) {
  const from = order.findIndex(item => item.arn === arn), to = from + by;
  if (from < 0 || to < 0 || to >= order.length) return order;
  const next = [...order];
  [next[from], next[to]] = [next[to], next[from]];
  return next;
}

export const sameOrder = (a, b) => a.length === b.length && a.every((item, i) => item.arn === b[i].arn);

export function saveOrder(request, region, queue, order) {
  return batchCall(request, region, 'UpdateJobQueue', {jobQueue: queue.jobQueueArn,
    computeEnvironmentOrder: order.map((item, i) => ({order: i + 1, computeEnvironment: item.arn}))});
}
