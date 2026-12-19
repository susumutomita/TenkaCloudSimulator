import assert from 'node:assert/strict';
import test from 'node:test';
import {ecsCall, ecsDescribe, ecsLoadCluster, ecsPages, ecsRequest, ecsRunInput, ecsServiceInput, ecsServiceRows, ecsTaskRows, ecsTime, latest} from '../src/ecs-workloads.mjs';

const task = n => 'arn:aws:ecs:us-east-1:000000000000:task/c1/' + String(n).repeat(32).slice(0, 32);
const service = n => 'arn:aws:ecs:us-east-1:000000000000:service/c1/svc-' + n;
const fake = answer => {
  const calls = [];
  const request = async (path, options) => {
    const body = JSON.parse(options.body); const target = options.headers['X-Amz-Target'].split('.')[1];
    calls.push({target, body});
    const page = answer(target, body, calls.length);
    return {ok: page.ok !== false, status: page.status || 200, text: async () => page.text ?? JSON.stringify(page.body)};
  };
  return {request, calls};
};

test('requests use the ECS JSON 1.1 target and refuse unknown operations', () => {
  const {path, options} = ecsRequest('us-east-1', 'RunTask', {});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AmazonEC2ContainerServiceV20141113.RunTask');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Region'], 'us-east-1');
  assert.throws(() => ecsRequest('us-east-1', 'StartTask', {}), /Unknown/);
});

test('an empty 204 body is an empty answer and an error body is reported', async () => {
  const empty = fake(() => ({status: 204, text: ''}));
  assert.deepEqual(await ecsCall(empty.request, 'us-east-1', 'StopTask', {}), {});
  const failing = fake(() => ({ok: false, status: 400, body: {__type: 'ClusterNotFoundException', message: 'The referenced cluster was not found.'}}));
  await assert.rejects(ecsCall(failing.request, 'us-east-1', 'ListTasks', {}), /referenced cluster/);
});

test('lists follow nextToken from a tokenless first page, twice, and detect repeats and truncation', async () => {
  const pages = [{taskArns: [task(1)], nextToken: 'a'}, {taskArns: [task(2)], nextToken: 'b'}, {taskArns: [task(3)]}];
  const {request, calls} = fake((_, __, n) => ({body: pages[n - 1]}));
  const result = await ecsPages(request, 'us-east-1', 'ListTasks', {cluster: 'c1'}, 'taskArns');
  assert.deepEqual(result, {items: [task(1), task(2), task(3)], truncated: false});
  assert.deepEqual(calls.map(c => c.body.nextToken), [undefined, 'a', 'b']);
  const loop = fake(() => ({body: {taskArns: [], nextToken: 'same'}}));
  await assert.rejects(ecsPages(loop.request, 'us-east-1', 'ListTasks', {}, 'taskArns'), /Repeated/);
  let i = 0;
  const endless = fake(() => ({body: {taskArns: [], nextToken: 't' + i++}}));
  assert.equal((await ecsPages(endless.request, 'us-east-1', 'ListTasks', {}, 'taskArns', undefined, 3)).truncated, true);
  const bad = fake(() => ({body: {}}));
  await assert.rejects(ecsPages(bad.request, 'us-east-1', 'ListServices', {}, 'serviceArns'), /Invalid serviceArns/);
});

test('descriptions are requested in batches of the documented size', async () => {
  const {request, calls} = fake((_, body) => ({body: {services: body.services.map(arn => ({serviceArn: arn}))}}));
  const arns = Array.from({length: 23}, (_, n) => service(n));
  const out = await ecsDescribe(request, 'us-east-1', 'DescribeServices', 'c1', 'services', arns, 10);
  assert.equal(out.length, 23);
  assert.deepEqual(calls.map(c => c.body.services.length), [10, 10, 3]);
});

test('rows validate ARNs and convert epoch seconds', () => {
  assert.equal(ecsTime(1793966400.5), '2026-11-06T12:00:00.500Z');
  assert.equal(ecsTime('x'), '');
  const [row] = ecsTaskRows([{taskArn: task(1), taskDefinitionArn: 'arn:aws:ecs:us-east-1:000000000000:task-definition/web:1', lastStatus: 'STOPPED',
    desiredStatus: 'STOPPED', stopCode: 'TaskFailedToStart', createdAt: 1793966400, stoppedAt: 1793966402}]);
  assert.deepEqual(row, {arn: task(1), id: '1'.repeat(32), definition: 'web:1', last: 'STOPPED', desired: 'STOPPED', stopCode: 'TaskFailedToStart', reason: '',
    created: '2026-11-06T12:00:00.000Z', stopped: '2026-11-06T12:00:02.000Z'});
  assert.throws(() => ecsTaskRows([{taskArn: 'arn:aws:ecs:us-east-1:000000000000:task/c1/short'}]), /Invalid task/);
  const [svc] = ecsServiceRows([{serviceArn: service(1), serviceName: 'svc-1', status: 'ACTIVE', desiredCount: 0, taskDefinition: 'arn:aws:ecs:us-east-1:000000000000:task-definition/web:2',
    deployments: [{status: 'PRIMARY', rolloutState: 'COMPLETED'}]}]);
  assert.equal(svc.rollout, 'COMPLETED');
  assert.equal(svc.definition, 'web:2');
  assert.throws(() => ecsServiceRows([{serviceArn: 'x'}]), /Invalid service/);
});

test('run and service inputs are Fargate requests with bounded counts and subnets', () => {
  assert.deepEqual(ecsRunInput('c1', {family: ' web ', subnet: 'subnet-a, subnet-b', count: '2'}),
    {cluster: 'c1', taskDefinition: 'web', count: 2, launchType: 'FARGATE', networkConfiguration: {awsvpcConfiguration: {subnets: ['subnet-a', 'subnet-b']}}});
  assert.throws(() => ecsRunInput('c1', {family: 'web', subnet: 'a', count: '11'}), /Count/);
  assert.throws(() => ecsRunInput('c1', {family: 'web', subnet: 'a', count: '0'}), /Count/);
  assert.throws(() => ecsRunInput('c1', {family: 'web', subnet: ' , '}), /subnet/);
  assert.throws(() => ecsRunInput('c1', {family: ' ', subnet: 'a'}), /task definition/);
  assert.equal(ecsServiceInput('c1', {service: 'api', family: 'web', subnet: 'a'}).desiredCount, 0);
  assert.throws(() => ecsServiceInput('c1', {service: 'bad name', family: 'web', subnet: 'a'}), /Service names/);
});

test('only the newest cluster load applies when an older one resolves last', async () => {
  const gate = latest();
  let releaseFirst;
  const slow = new Promise(resolve => {releaseFirst = resolve;});
  const shown = [];
  const loadInto = async (ticket, result) => {const value = await result; if (gate.current(ticket)) shown.push(value);};
  const first = loadInto(gate.begin(), slow);
  const second = loadInto(gate.begin(), Promise.resolve('c2'));
  await second;
  releaseFirst('c1');
  await first;
  assert.deepEqual(shown, ['c2']);
});

test('a cluster load reads running and stopped tasks and the services of that cluster', async () => {
  const {request, calls} = fake((target, body) => {
    if (target === 'ListTasks') return {body: {taskArns: body.desiredStatus === 'STOPPED' ? [task(2)] : [task(1)]}};
    if (target === 'DescribeTasks') return {body: {tasks: body.tasks.map((arn, i) => ({taskArn: arn, createdAt: 1793966400 + i}))}};
    if (target === 'ListServices') return {body: {serviceArns: [service(1)]}};
    return {body: {services: body.services.map(arn => ({serviceArn: arn, serviceName: 'svc-1', status: 'ACTIVE'}))}};
  });
  const view = await ecsLoadCluster(request, 'us-east-1', 'c1');
  assert.deepEqual(view.tasks.map(t => t.arn), [task(2), task(1)]);
  assert.equal(view.services[0].name, 'svc-1');
  assert.ok(calls.every(c => c.body.cluster === 'c1'));
  const none = fake((target) => ({body: target === 'ListTasks' ? {taskArns: []} : target === 'ListServices' ? {serviceArns: []} : {tasks: [], services: []}}));
  const emptyView = await ecsLoadCluster(none.request, 'us-east-1', 'c1');
  assert.deepEqual([emptyView.tasks, emptyView.services], [[], []]);
  assert.ok(!none.calls.some(c => c.target.startsWith('Describe')));
});
