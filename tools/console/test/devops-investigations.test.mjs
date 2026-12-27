import assert from 'node:assert/strict';
import test from 'node:test';
import {investigationClient, validAlarm, validId} from '../src/devops-investigations.mjs';

const region = 'us-east-1';
const agentSpaceId = 'aaaaaaaa-1111-2222-4444-555555555555';
const taskId = 'bbbbbbbb-1111-2222-4444-555555555555';
const executionId = 'cccccccc-1111-2222-4444-555555555555';
const alarm = 'shipping queue';
const alarmArn = 'arn:aws:cloudwatch:us-east-1:000000000000:alarm:' + alarm;
const description = 'Investigate ' + alarmArn;
const task = {agentSpaceId, taskId, executionId, status:'COMPLETED', taskType:'INVESTIGATION', description};
const execution = {agentSpaceId, executionId, agentSubTask:'CloudWatchAlarm', executionStatus:'STOPPED'};
const evidence = {agentSpaceId, executionId, recordType:'EVIDENCE', recordId:'observation', content:{
  alarmArn, namespace:'Dispatch', metricName:'Depth', statistic:'Maximum', unit:'Count',
  start:'2026-12-27T06:59:00Z', end:'2026-12-27T07:00:00Z', sampleCount:4, value:12,
}};
const finding = {agentSpaceId, executionId, recordType:'FINDING', recordId:'result',
  content:{state:'ALARM', comparisonOperator:'GreaterThanThreshold', threshold:10}};
const signal = new AbortController().signal;

test('native investigation follows the selected task, its single execution and the ordered journal', async () => {
  const calls = [];
  const client = investigationClient(async (path, options) => {
    assert.equal(options.headers['X-Simulator-Service'], 'aidevops');
    assert.equal(options.headers['X-Simulator-Region'], region);
    assert.equal(options.redirect, 'error');
    assert.equal(options.signal, signal);
    calls.push([options.method, path, options.body && JSON.parse(options.body)]);
    return Response.json([{task},{executions:[execution]},{records:[evidence,finding]}][calls.length - 1]);
  }, region);
  const selected = await client.task(signal, agentSpaceId, {taskId});
  assert.deepEqual(await client.results(signal, selected), {task, evidence:evidence.content, finding:finding.content});
  assert.deepEqual(calls, [
    ['GET', '/backlog/agent-space/' + agentSpaceId + '/tasks/' + taskId, undefined],
    ['POST', '/journal/agent-space/' + agentSpaceId + '/executions', {taskId}],
    ['POST', '/journal/agent-space/' + agentSpaceId + '/journalRecords', {executionId, order:'ASC'}],
  ]);
});

test('an uncertain create retries with the same token until confirmed', async () => {
  const attempts = [];
  const client = investigationClient(async (path, options) => {
    assert.equal(path, '/backlog/agent-space/' + agentSpaceId + '/tasks');
    assert.equal(options.headers['Content-Type'], 'application/json');
    assert.equal(options.method, 'POST');
    attempts.push(JSON.parse(options.body));
    if (attempts.length === 1) throw Error('No response');
    return Response.json({task}, {status:201});
  }, region);
  const create = () => client.task(signal, agentSpaceId, {alarm});
  await assert.rejects(create(), /No response/);
  assert.deepEqual(await create(), task);
  assert.deepEqual(attempts[0], attempts[1]);
  assert.equal(attempts[1].description, description);
  assert.equal(attempts[1].taskType, 'INVESTIGATION');
  assert.ok(validId(attempts[1].clientToken));
  await create();
  assert.notEqual(attempts[1].clientToken, attempts[2].clientToken);
});

test('empty samples remain distinguishable from zero and mismatched or incomplete responses fail closed', async () => {
  const results = (log, runs = {executions:[execution]}) =>
    investigationClient(async path => Response.json(path.endsWith('executions') ? runs : log), region).results(signal, task);
  const empty = {...evidence, content:{...evidence.content, sampleCount:0, value:null}};
  const unknown = {...finding, content:{...finding.content, state:'INSUFFICIENT_DATA'}};
  assert.equal((await results({records:[empty, unknown]})).evidence.value, null);
  await assert.rejects(results({records:[empty, finding]}));
  await assert.rejects(results({records:[evidence, finding], nextToken:'more'}));
  await assert.rejects(results({records:[evidence, {...finding, executionId:taskId}]}));
  await assert.rejects(results({records:[{...evidence, agentSpaceId:taskId}, finding]}));
  await assert.rejects(results({records:[evidence, finding]}, {executions:[{...execution, executionId:taskId}]}));
  await assert.rejects(results({records:[{...evidence, content:{...evidence.content, alarmArn:alarmArn + '2'}}, finding]}));
});

test('invalid IDs never become paths and an aborted execution read never starts a journal read', async () => {
  const controller = new AbortController();
  let calls = 0;
  const client = investigationClient(async () => {
    calls++;
    return {status:200, ok:true, json:async () => {
      controller.abort();
      return {executions:[execution]};
    }};
  }, region);
  assert.ok(!validAlarm(' ') && !validAlarm('a'.repeat(256)));
  await assert.rejects(client.task(signal, '..', {alarm}));
  await assert.rejects(client.task(signal, agentSpaceId, {taskId:'../other'}));
  const regular = {...task, executionId:undefined, status:'PENDING_START'};
  assert.deepEqual(await client.results(signal, regular), {task:regular});
  assert.equal(calls, 0);
  await assert.rejects(client.results(controller.signal, task), {name:'AbortError'});
  assert.equal(calls, 1);
});
