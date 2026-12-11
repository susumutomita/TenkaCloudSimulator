import test from 'node:test';
import assert from 'node:assert/strict';
import {canStart, isoTime, jobNames, parseBody, rememberToken, requestFor, runRows} from '../src/glue-job-runs.mjs';

test('requests use the Glue JSON target in the selected Region', () => {
  const {path, options} = requestFor('StartJobRun', {JobName: 'etl'}, 'ap-northeast-1');
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AWSGlue.StartJobRun');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(JSON.parse(options.body), {JobName: 'etl'});
});

test('an empty success body is an empty result and an error body keeps its message', () => {
  assert.deepEqual(parseBody(204, ''), {});
  assert.deepEqual(parseBody(200, '  '), {});
  assert.deepEqual(parseBody(200, '{"JobRunId":"jr_1"}'), {JobRunId: 'jr_1'});
  assert.throws(() => parseBody(400, '{"__type":"EntityNotFoundException","Message":"Job x was not found."}'), /Job x was not found/);
  assert.throws(() => parseBody(500, ''), /HTTP 500/);
  assert.throws(() => parseBody(200, '<html>'), /HTTP 200/);
});

test('epoch seconds become UTC timestamps and missing times stay empty', () => {
  assert.equal(isoTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(isoTime(undefined), '');
  assert.equal(isoTime(null), '');
  assert.equal(isoTime('x'), '');
});

test('run rows keep state, times, execution time and the failure message', () => {
  const rows = runRows([
    {Id: 'jr_a', JobRunState: 'SUCCEEDED', StartedOn: 1793966400, CompletedOn: 1793966400, ExecutionTime: 0},
    {Id: 'jr_b', JobRunState: 'FAILED', StartedOn: 1793966460, CompletedOn: 1793966460, ErrorMessage: 'Column "qty" is not in the CSV header.'}]);
  assert.deepEqual(rows.map(r => [r.id, r.state, r.started, r.seconds, r.error]), [
    ['jr_a', 'SUCCEEDED', '2026-11-06T12:00:00.000Z', 0, ''],
    ['jr_b', 'FAILED', '2026-11-06T12:01:00.000Z', 0, 'Column "qty" is not in the CSV header.']]);
  assert.deepEqual(runRows(undefined), []);
});

test('the first page is tokenless and each token is stored at the next index, so Next works twice', () => {
  let tokens = [undefined];
  tokens = rememberToken(tokens, 0, 'one');
  tokens = rememberToken(tokens, 1, 'two');
  assert.deepEqual(tokens, [undefined, 'one', 'two']);
  tokens = rememberToken(tokens, 1, '');
  assert.deepEqual(tokens, [undefined, 'one']);
  tokens = rememberToken(tokens, 0, 'again');
  assert.deepEqual(tokens, [undefined, 'again']);
});

test('start needs a job name and an idle panel; job names merge pages without repeats', () => {
  assert.equal(canStart('etl', false), true);
  assert.equal(canStart(' ', false), false);
  assert.equal(canStart('etl', true), false);
  assert.equal(canStart(undefined, false), false);
  assert.deepEqual(jobNames([{JobNames: ['b', 'a']}, {JobNames: ['a', 'c']}, {}]), ['a', 'b', 'c']);
});
