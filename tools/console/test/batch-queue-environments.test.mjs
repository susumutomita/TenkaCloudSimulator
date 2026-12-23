import test from 'node:test';
import assert from 'node:assert/strict';
import {batchQueuePanel, choices, entry, moved, readQueues, sameOrder, savedOrder, saveOrder} from '../src/batch-queue-environments.mjs';

const environment = (name, more = {}) => ({computeEnvironmentName: name, computeEnvironmentArn: 'arn:ce/' + name, state: 'ENABLED', status: 'VALID', ...more});
const environments = [environment('a'), environment('b'), environment('off', {state: 'DISABLED'}), environment('ec2', {status: 'CREATING', statusReason: 'no instances'})];
const queue = {jobQueueName: 'q', jobQueueArn: 'arn:q', computeEnvironmentOrder: [{order: 5, computeEnvironment: 'b'}, {order: 2, computeEnvironment: 'arn:ce/ec2'}, {order: 9, computeEnvironment: 'gone'}]};

test('the saved order resolves names and ARNs and keeps what is not usable', () => {
  const order = savedOrder(queue, environments);
  assert.deepEqual(order.map(item => [item.arn, item.name, item.usable]), [['arn:ce/ec2', 'ec2', false], ['arn:ce/b', 'b', true], ['gone', 'gone', false]]);
  assert.deepEqual(choices(environments, order).map(item => item.computeEnvironmentName), ['a']);
  assert.deepEqual(savedOrder(null, environments), []);
});

test('an environment moves by one place and stays at the ends', () => {
  const order = ['a', 'b'].map(name => entry(environment(name)));
  assert.deepEqual(moved(order, 'arn:ce/b', -1).map(item => item.name), ['b', 'a']);
  assert.equal(moved(order, 'arn:ce/a', -1), order);
  assert.equal(moved(order, 'arn:ce/b', 1), order);
  assert.equal(sameOrder(order, moved(order, 'arn:ce/a', 1)), false);
});

test('both lists are read to the end and the order is saved from 1', async () => {
  const calls = [];
  const request = async (path, options) => {
    const input = JSON.parse(options.body);
    calls.push([path, input]);
    const body = path === '/v1/describejobqueues' ? {jobQueues: [queue, {jobQueueArn: 'arn:s', jobQueueType: 'SAGEMAKER_TRAINING'}]} :
      path === '/v1/describecomputeenvironments' ? (input.nextToken ? {computeEnvironments: environments.slice(1)} : {computeEnvironments: environments.slice(0, 1), nextToken: 'n'}) : {};
    return {text: async () => JSON.stringify(body)};
  };
  const found = await readQueues(request, 'us-east-1');
  assert.deepEqual(found, {queues: [queue], environments});
  await saveOrder(request, 'us-east-1', queue, moved(savedOrder(queue, environments), 'arn:ce/b', -1).slice(0, 2));
  assert.deepEqual(calls.at(-1), ['/v1/updatejobqueue', {jobQueue: 'arn:q', computeEnvironmentOrder: [{order: 1, computeEnvironment: 'arn:ce/b'}, {order: 2, computeEnvironment: 'arn:ce/ec2'}]}]);
});

test('the panel belongs to job queues with all three operations', () => {
  const service = {model: 'batch', operations: ['DescribeJobQueues', 'DescribeComputeEnvironments', 'UpdateJobQueue']};
  assert.equal(batchQueuePanel(service, {kind: 'jobQueue'}), true);
  assert.equal(batchQueuePanel(service, {kind: 'job'}), false);
  assert.equal(batchQueuePanel({...service, operations: ['DescribeJobQueues']}, {kind: 'jobQueue'}), false);
});
