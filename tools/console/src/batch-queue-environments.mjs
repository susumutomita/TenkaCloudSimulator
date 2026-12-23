// The compute environments of an AWS Batch job queue (rest-json). The catalog
// page lists the queues; the environments come from DescribeComputeEnvironments.
// An order is a list of environment ARNs, first choice first.
import {namePattern, quantity} from './batch-job-definitions.mjs';

export const batchQueueOperations = ['CreateJobQueue', 'DescribeJobQueues', 'DescribeComputeEnvironments', 'UpdateJobQueue'];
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

export async function readEnvironments(request, region, signal) {
  const items = [];
  let nextToken;
  for (let page = 0; page < maxPages; page++) {
    const output = await batchCall(request, region, 'DescribeComputeEnvironments', nextToken ? {nextToken} : {}, signal);
    if (!Array.isArray(output.computeEnvironments)) throw Error('Unexpected DescribeComputeEnvironments response.');
    items.push(...output.computeEnvironments);
    nextToken = output.nextToken;
    if (!nextToken) return items;
  }
  throw Error('DescribeComputeEnvironments did not finish within ' + maxPages + ' pages.');
}

// A queue of service environments takes no compute environments.
export const computeQueues = queues => queues.filter(queue => queue.jobQueueType !== 'SAGEMAKER_TRAINING' && !queue.serviceEnvironmentOrder?.length);

// Jobs are placed only in an environment that is ENABLED and VALID.
export const usable = environment => environment.state === 'ENABLED' && environment.status === 'VALID';

// The saved order of a queue, which names an environment by name or ARN. A
// reference that resolves to none stays, so that it can be seen and removed.
export function savedOrder(queue, environments) {
  return [...(queue?.computeEnvironmentOrder ?? [])].sort((a, b) => a.order - b.order).map(({computeEnvironment: reference}) =>
    environments.find(item => item.computeEnvironmentName === reference)?.computeEnvironmentArn ?? reference);
}

export function inOrder(order, environments) {
  return order.map(arn => environments.find(item => item.computeEnvironmentArn === arn) ?? {computeEnvironmentArn: arn, computeEnvironmentName: arn});
}

// The environments that are not in the order, those that can be added first.
export function others(environments, order) {
  const rest = environments.filter(item => !order.includes(item.computeEnvironmentArn));
  return [...rest.filter(usable), ...rest.filter(item => !usable(item))];
}

// Moves one environment by one place; at the end of the list it stays.
export function moved(order, arn, by) {
  const from = order.indexOf(arn), to = from + by;
  if (from < 0 || to < 0 || to >= order.length) return order;
  const next = [...order];
  [next[from], next[to]] = [next[to], next[from]];
  return next;
}

export const sameOrder = (a, b) => a.length === b.length && a.every((arn, i) => arn === b[i]);

const orderInput = order => order.map((computeEnvironment, i) => ({order: i + 1, computeEnvironment}));

export function saveOrder(request, region, queue, order) {
  return batchCall(request, region, 'UpdateJobQueue', {jobQueue: queue.jobQueueArn, computeEnvironmentOrder: orderInput(order)});
}

// The CreateJobQueue input, or the fields that need a change.
export function newQueueInput({jobQueueName, priority}, order) {
  const name = jobQueueName.trim(), rank = priority.trim(), invalid = [];
  if (!namePattern.test(name)) invalid.push('jobQueueName');
  if (rank !== '0' && !quantity(rank, 1)) invalid.push('priority');
  if (!order.length || order.length > maxEnvironments) invalid.push('computeEnvironmentOrder');
  return {invalid, input: invalid.length ? null : {jobQueueName: name, priority: Number(rank), computeEnvironmentOrder: orderInput(order)}};
}
