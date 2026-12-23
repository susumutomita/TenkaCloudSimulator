import test from 'node:test';
import assert from 'node:assert/strict';
import {batchQueuePanel, computeQueues, inOrder, moved, newQueueInput, others, readEnvironments, sameOrder, savedOrder, saveOrder} from '../src/batch-queue-environments.mjs';

const environment = (name, more = {}) => ({computeEnvironmentName: name, computeEnvironmentArn: 'arn:ce/' + name, state: 'ENABLED', status: 'VALID', ...more});
const environments = [environment('off', {state: 'DISABLED'}), environment('a'), environment('b'), environment('ec2', {status: 'CREATING', statusReason: 'no instances'})];
const queue = {jobQueueName: 'q', jobQueueArn: 'arn:q', computeEnvironmentOrder: [{order: 5, computeEnvironment: 'b'}, {order: 2, computeEnvironment: 'arn:ce/ec2'}, {order: 9, computeEnvironment: 'gone'}]};
const names = list => list.map(item => item.computeEnvironmentName);

test('the saved order resolves names and ARNs and keeps what does not exist', () => {
  const order = savedOrder(queue, environments);
  assert.deepEqual(order, ['arn:ce/ec2', 'arn:ce/b', 'gone']);
  assert.deepEqual(names(inOrder(order, environments)), ['ec2', 'b', 'gone']);
  assert.deepEqual(names(others(environments, order)), ['a', 'off']);
  assert.deepEqual(savedOrder(undefined, environments), []);
  assert.deepEqual(computeQueues([queue, {jobQueueType: 'SAGEMAKER_TRAINING'}, {serviceEnvironmentOrder: [{}]}]), [queue]);
});

test('an environment moves by one place and stays at the ends', () => {
  const order = ['a', 'b'];
  assert.deepEqual(moved(order, 'b', -1), ['b', 'a']);
  assert.equal(moved(order, 'a', -1), order);
  assert.equal(moved(order, 'b', 1), order);
  assert.equal(sameOrder(order, moved(order, 'a', 1)), false);
});

test('all environments are read and the order is saved from 1', async () => {
  const calls = [];
  const request = async (path, options) => {
    const input = JSON.parse(options.body);
    calls.push([path, input]);
    const body = path !== '/v1/describecomputeenvironments' ? {} : input.nextToken ? {computeEnvironments: environments.slice(1)} : {computeEnvironments: environments.slice(0, 1), nextToken: 'n'};
    return {text: async () => JSON.stringify(body)};
  };
  assert.deepEqual(await readEnvironments(request, 'us-east-1'), environments);
  await saveOrder(request, 'us-east-1', queue, ['arn:ce/b', 'arn:ce/ec2']);
  assert.deepEqual(calls.at(-1), ['/v1/updatejobqueue', {jobQueue: 'arn:q', computeEnvironmentOrder: [{order: 1, computeEnvironment: 'arn:ce/b'}, {order: 2, computeEnvironment: 'arn:ce/ec2'}]}]);
});

test('a new queue needs a name, a priority and one to three environments', () => {
  assert.deepEqual(newQueueInput({jobQueueName: ' high ', priority: '0'}, ['arn:ce/b', 'arn:ce/a']), {invalid: [], input: {jobQueueName: 'high', priority: 0,
    computeEnvironmentOrder: [{order: 1, computeEnvironment: 'arn:ce/b'}, {order: 2, computeEnvironment: 'arn:ce/a'}]}});
  assert.deepEqual(newQueueInput({jobQueueName: 'a b', priority: '1.5'}, []), {invalid: ['jobQueueName', 'priority', 'computeEnvironmentOrder'], input: null});
  assert.deepEqual(newQueueInput({jobQueueName: 'q', priority: '1'}, ['1', '2', '3', '4']).invalid, ['computeEnvironmentOrder']);
});

test('the panel belongs to job queues with all of its operations', () => {
  const service = {model: 'batch', operations: ['CreateJobQueue', 'DescribeJobQueues', 'DescribeComputeEnvironments', 'UpdateJobQueue']};
  assert.equal(batchQueuePanel(service, {kind: 'jobQueue'}), true);
  assert.equal(batchQueuePanel(service, {kind: 'job'}), false);
  assert.equal(batchQueuePanel({...service, operations: ['DescribeJobQueues']}, {kind: 'jobQueue'}), false);
});
