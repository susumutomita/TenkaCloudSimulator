import test from 'node:test';
import assert from 'node:assert/strict';
import {agentCoreCall, agentCoreOperations, agentCorePanel, latestOnly, listAll, runtimeInput, runtimePath, updateInput,
  validContainerUri, validRole, validRuntimeName} from '../src/agentcore-runtimes.mjs';

function scripted(answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const [status, text] = answers.shift();
    return {ok: status >= 200 && status < 300, status, text: async () => text};
  };
  return {request, calls};
}

test('a call routes to AgentCore in the Region and sends JSON only with a body', async () => {
  const {request, calls} = scripted([[202, '{"agentRuntimeId":"a-0123456789"}'], [202, '']]);
  assert.deepEqual(await agentCoreCall(request, 'ap-northeast-1', 'PUT', '/runtimes/', {agentRuntimeName: 'a'}), {agentRuntimeId: 'a-0123456789'});
  assert.deepEqual(calls[0].options.headers, {'X-Simulator-Service': 'bedrock-agentcore', 'X-Simulator-Region': 'ap-northeast-1', 'Content-Type': 'application/json'});
  assert.deepEqual(JSON.parse(calls[0].options.body), {agentRuntimeName: 'a'});
  assert.deepEqual(await agentCoreCall(request, 'us-east-1', 'DELETE', '/runtimes/a-0123456789/'), {});
  assert.equal(calls[1].options.body, undefined);
  assert.equal(calls[1].options.headers['Content-Type'], undefined);
});

test('errors carry the service message, the status, or say the body is unreadable', async () => {
  await assert.rejects(agentCoreCall(scripted([[409, '{"message":"already exists"}']]).request, 'us-east-1', 'PUT', '/runtimes/', {}), /already exists/);
  await assert.rejects(agentCoreCall(scripted([[403, '']]).request, 'us-east-1', 'GET', '/runtimes/x/'), /HTTP 403/);
  await assert.rejects(agentCoreCall(scripted([[200, '<html>']]).request, 'us-east-1', 'GET', '/runtimes/x/'), /unreadable/);
});

test('lists follow nextToken from a tokenless first page and refuse a repeated token', async () => {
  const {request, calls} = scripted([[200, '{"agentRuntimes":[{"agentRuntimeId":"a"}],"nextToken":"1"}'], [200, '{"agentRuntimes":[{"agentRuntimeId":"b"}],"nextToken":"2"}'], [200, '{"agentRuntimes":[{"agentRuntimeId":"c"}]}']]);
  const items = await listAll(request, 'us-east-1', '/runtimes/', 'agentRuntimes');
  assert.deepEqual(items.map(i => i.agentRuntimeId), ['a', 'b', 'c']);
  assert.deepEqual(calls.map(c => c.path), ['/runtimes/', '/runtimes/?nextToken=1', '/runtimes/?nextToken=2']);
  await assert.rejects(listAll(scripted([[200, '{"agentRuntimes":[],"nextToken":"x"}'], [200, '{"agentRuntimes":[],"nextToken":"x"}']]).request, 'us-east-1', '/runtimes/', 'agentRuntimes'), /repeated/);
  await assert.rejects(listAll(scripted([[200, '{}']]).request, 'us-east-1', '/runtimes/', 'agentRuntimes'), /Unexpected/);
});

test('inputs follow the pinned model patterns', () => {
  assert.ok(validRuntimeName('support_agent'));
  assert.ok(!validRuntimeName('has-dash'));
  assert.ok(!validRuntimeName('1start'));
  assert.ok(validContainerUri('000000000000.dkr.ecr.us-east-1.amazonaws.com/agents/support:v1'));
  assert.ok(!validContainerUri('docker.io/library/python:3'));
  assert.ok(validRole('arn:aws:iam::000000000000:role/agent'));
  assert.ok(!validRole('arn:aws:iam::000000000000:user/agent'));
  assert.deepEqual(runtimeInput({containerUri: ' u ', roleArn: ' r ', description: ''}),
    {agentRuntimeArtifact: {containerConfiguration: {containerUri: 'u'}}, roleArn: 'r', networkConfiguration: {networkMode: 'PUBLIC'}});
  assert.equal(runtimePath('a b', 'versions/'), '/runtimes/a%20b/versions/');
});

test('a new version keeps the stored configuration and changes only the description', () => {
  const current = {agentRuntimeArtifact: {containerConfiguration: {containerUri: 'u'}}, roleArn: 'r', networkConfiguration: {networkMode: 'PUBLIC'},
    lifecycleConfiguration: {idleRuntimeSessionTimeout: 300, maxLifetime: 28800}, environmentVariables: {A: '1'}, description: 'old', status: 'READY', agentRuntimeId: 'x'};
  assert.deepEqual(updateInput(current, 'new'), {agentRuntimeArtifact: current.agentRuntimeArtifact, roleArn: 'r', networkConfiguration: current.networkConfiguration,
    lifecycleConfiguration: current.lifecycleConfiguration, environmentVariables: {A: '1'}, description: 'new'});
  assert.equal(updateInput(current, '  ').description, 'old');
});

test('the panel needs every runtime operation, and an older load cannot replace a newer one', async () => {
  assert.ok(agentCorePanel({model: 'bedrock-agentcore-control', operations: agentCoreOperations}));
  assert.ok(!agentCorePanel({model: 'bedrock-agentcore-control', operations: agentCoreOperations.slice(1)}));
  const gate = latestOnly();
  const shown = [];
  let releaseOld;
  const first = gate.begin();
  const pending = new Promise(r => { releaseOld = r; }).then(v => { if (first()) shown.push(v); });
  const second = gate.begin();
  await Promise.resolve('new').then(v => { if (second()) shown.push(v); });
  releaseOld('old');
  await pending;
  assert.deepEqual(shown, ['new']);
});
