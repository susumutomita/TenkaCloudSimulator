import assert from 'node:assert/strict';
import test from 'node:test';
import {collectPages, createInput, createProblem, errorText, executionRows, executionsPath, jobRows, jobsPath, latestOnly, loadJob, PAGE_LIMIT, parseBody, targetARNs, withQuery} from '../src/iot-jobs.mjs';

const form = {jobId: 'fw-1', targets: 'pump-1\ngroup:line-a\n', document: '{"a":1}', description: ''};

test('an empty or 204 body is an empty object and other bodies must be JSON objects', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  '), {});
  assert.deepEqual(parseBody('{"jobId":"x"}'), {jobId: 'x'});
  assert.throws(() => parseBody('[]'));
  assert.equal(errorText(404, {message: 'Job x does not exist.'}), 'Job x does not exist.');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('the job list follows nextToken from a tokenless first page through two further pages', async () => {
  const paths = [];
  const pages = {'': {jobs: [{jobId: 'a'}], nextToken: 't1'}, t1: {jobs: [{jobId: 'b'}], nextToken: 't2'}, t2: {jobs: [{jobId: 'c'}]}};
  const result = await collectPages(async token => { paths.push(jobsPath(token)); return pages[token || '']; }, r => r.jobs);
  assert.deepEqual(result.items.map(j => j.jobId), ['a', 'b', 'c']);
  assert.equal(result.truncated, false);
  assert.deepEqual(paths, ['/jobs?maxResults=100', '/jobs?maxResults=100&nextToken=t1', '/jobs?maxResults=100&nextToken=t2']);
});

test('a list says it is truncated instead of looking complete', async () => {
  let calls = 0;
  const result = await collectPages(async () => { calls++; return {jobs: [{jobId: String(calls)}], nextToken: 'more'}; }, r => r.jobs);
  assert.equal(calls, PAGE_LIMIT);
  assert.equal(result.truncated, true);
});

test('query strings escape values and leave out absent ones', () => {
  assert.equal(withQuery('/jobs', {force: true, namespaceId: undefined, nextToken: 'a+b/c'}), '/jobs?force=true&nextToken=a%2Bb%2Fc');
  assert.equal(withQuery('/jobs', {force: false}), '/jobs');
  assert.equal(executionsPath('job 1', 'tok'), '/jobs/job%201/things?maxResults=100&nextToken=tok');
});

test('rows keep the listed members and the thing name of each execution', () => {
  assert.deepEqual(jobRows([{jobId: 'a', status: 'COMPLETED', createdAt: 1.5, completedAt: 2}, {jobId: 'b'}]),
    [{id: 'a', status: 'COMPLETED', created: 1.5, completed: 2}, {id: 'b', status: '', created: 0, completed: 0}]);
  assert.deepEqual(executionRows([{thingArn: 'arn:aws:iot:us-east-1:000000000000:thing/pump:1', jobExecutionSummary: {status: 'QUEUED', queuedAt: 1, lastUpdatedAt: 1}}]),
    [{thing: 'pump:1', status: 'QUEUED', queued: 1, started: 0, updated: 1}]);
});

test('the create form refuses what CreateJob would refuse and builds target ARNs', () => {
  assert.equal(createProblem(form), '');
  assert.deepEqual(targetARNs(form, 'us-east-1', '000000000000'), ['arn:aws:iot:us-east-1:000000000000:thing/pump-1', 'arn:aws:iot:us-east-1:000000000000:thinggroup/line-a']);
  assert.deepEqual(createInput(form, 'us-east-1', '000000000000'), {targets: targetARNs(form, 'us-east-1', '000000000000'), document: '{"a":1}'});
  assert.equal(createInput({...form, description: 'd'}, 'us-east-1', '000000000000').description, 'd');
  const hundred = Array.from({length: 100}, (_, i) => 't' + i).join('\n');
  assert.equal(createProblem({...form, targets: hundred}), '');
  for (const [key, value, want] of [['jobId', '', 'jobId'], ['jobId', 'a b', 'jobId'], ['jobId', 'a'.repeat(65), 'jobId'], ['jobId', 'a:b', 'jobId'],
    ['targets', '', 'targets'], ['targets', 'a b', 'targets'], ['targets', 'group:', 'targets'], ['targets', 'x'.repeat(129), 'targets'], ['targets', hundred + '\nt100', 'targets'],
    ['document', 'a\u0000', 'document'], ['document', 'x'.repeat(32769), 'document'], ['description', 'a\u0007', 'description'], ['description', 'd'.repeat(2029), 'description']]) {
    assert.equal(createProblem({...form, [key]: value}), want, `${key}=${JSON.stringify(value).slice(0, 20)}`);
  }
  assert.equal(createProblem({...form, document: '{\n\t"a": 1\r\n}', jobId: 'A_b-1'}), '');
});

test('a job loads its description and every page of its executions', async () => {
  const calls = [];
  const pages = {
    '/jobs/fw-1': {job: {jobId: 'fw-1', status: 'IN_PROGRESS'}},
    '/jobs/fw-1/things?maxResults=100': {executionSummaries: [{thingArn: 'arn:aws:iot:r:a:thing/a', jobExecutionSummary: {status: 'QUEUED'}}], nextToken: 'n'},
    '/jobs/fw-1/things?maxResults=100&nextToken=n': {executionSummaries: [{thingArn: 'arn:aws:iot:r:a:thing/b', jobExecutionSummary: {status: 'SUCCEEDED'}}]},
  };
  const loaded = await loadJob(async (method, path, body, signal) => { calls.push([method, path, signal]); return pages[path]; }, 'fw-1', 'signal');
  assert.equal(loaded.job.status, 'IN_PROGRESS');
  assert.deepEqual(loaded.executions.map(x => x.thing + ':' + x.status), ['a:QUEUED', 'b:SUCCEEDED']);
  assert.ok(calls.every(([method, , signal]) => method === 'GET' && signal === 'signal'));
});

test('an answer for a job that is no longer selected is dropped even when it resolves last', async () => {
  const tickets = latestOnly();
  let release;
  const slow = new Promise(resolve => { release = resolve; });
  const shown = [];
  const load = async (id, answer) => {
    const ticket = tickets.begin();
    const value = await answer;
    if (tickets.current(ticket)) shown.push(id + ':' + value);
  };
  const first = load('old', slow);
  await load('new', Promise.resolve('B'));
  release('A');
  await first;
  assert.deepEqual(shown, ['new:B']);
  const ticket = tickets.begin();
  tickets.cancel();
  assert.equal(tickets.current(ticket), false);
});
