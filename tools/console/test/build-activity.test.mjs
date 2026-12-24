import assert from 'node:assert/strict';
import test from 'node:test';
import {buildKind, buildLog, elapsed, phaseReason, recentBuilds} from '../src/build-activity.mjs';

const targets = calls => calls.map(([, init]) => init.headers['X-Amz-Target'].split('.')[1]);

test('the builds of every project are read, the newest first', async () => {
  const calls = [], ids = Array.from({length: 101}, (_, index) => 'weather:' + index);
  const request = async (...call) => {
    calls.push(call);
    const input = JSON.parse(call[1].body);
    const answer = input.ids ? {builds: input.ids.map(id => ({id, startTime: Number(id.split(':')[1])}))} : input.nextToken ? {ids: ids.slice(100)} : {ids: ids.slice(0, 100), nextToken: 'more'};
    return {ok: true, status: 200, text: async () => JSON.stringify(answer)};
  };
  const builds = await recentBuilds(request, 'eu-west-1', new AbortController().signal);
  assert.deepEqual(builds.map(it => it.id), ids.toReversed());
  assert.deepEqual(targets(calls), ['ListBuilds', 'ListBuilds', 'BatchGetBuilds', 'BatchGetBuilds']);
});

test('a log is read from its owner, and a missing one is no failure', async () => {
  const calls = [], logs = {groupName: '/builds/weather', streamName: 'run & 1'};
  let answer = {Items: [{message: 'sun\n'}], Truncated: true};
  const request = async (...call) => {
    calls.push(call);
    if (answer instanceof Error) throw answer;
    return {json: async () => answer};
  };
  assert.deepEqual(await buildLog(request, 'eu-west-1', logs, true), {lines: ['sun\n'], truncated: true});
  assert.equal(calls[0][0], '/_simulator/v1/emulator-resources/log-events?region=eu-west-1&group=%2Fbuilds%2Fweather&stream=run+%26+1');
  answer = {events: [{message: 'rain'}]};
  assert.deepEqual(await buildLog(request, 'eu-west-1', logs, false), {lines: ['rain'], truncated: false});
  assert.deepEqual([targets(calls.slice(1)), JSON.parse(calls[1][1].body)], [['GetLogEvents'], {logGroupName: logs.groupName, logStreamName: logs.streamName, startFromHead: false, limit: 1000}]);
  assert.equal(calls[1][1].headers['X-Simulator-Region'], 'eu-west-1');
  for (const [failure, own] of [[Object.assign(Error('none'), {status: 404}), true], [Object.assign(Error('none'), {code: 'ResourceNotFoundException', status: 400}), false]]) {
    answer = failure;
    assert.equal(await buildLog(request, 'eu-west-1', logs, own), null);
  }
  answer = Object.assign(Error('The AWS Emulator did not answer.'), {status: 502});
  await assert.rejects(buildLog(request, 'eu-west-1', logs, true), /did not answer/);
  calls.length = 0;
  assert.equal(await buildLog(request, 'eu-west-1', {}, true), null);
  assert.equal(await buildLog(request, 'eu-west-1', undefined, true), null);
  assert.equal(calls.length, 0);
});

test('a build and its phases read as an operator expects them', () => {
  assert.deepEqual(['IN_PROGRESS', 'SUCCEEDED', 'STOPPED', 'FAILED', 'TIMED_OUT'].map(buildStatus => buildKind({buildStatus})), ['in-progress', 'success', 'stopped', 'error', 'error']);
  assert.deepEqual([elapsed({}, 0), elapsed({startTime: 10, endTime: 75}, 0), elapsed({startTime: 10}, 130_400), elapsed({startTime: 10}, 0)], ['—', '1:05', '2:00', '0:00']);
  assert.equal(phaseReason({contexts: [{statusCode: 'x'}, {message: 'exit status 3'}]}), 'exit status 3');
  assert.equal(phaseReason({}), '');
});
